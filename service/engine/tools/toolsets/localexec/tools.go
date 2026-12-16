package localexec

import (
	"context"
	"errors"

	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"HyperBot/service/engine/tools/modeltext"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func deliver(res map[string]string, data []byte, id string) error {
	return deliverInDir("", res, data, id)
}

// deliverInDir 将命令输出写入结果：未超内联预算则原样返回，超限则落盘至 outputDir 并返回头部预览与路径（走正常返回而非 error）。
func deliverInDir(outputDir string, res map[string]string, data []byte, id string) error {
	// 按 JSON 序列化后大小判断（非法 UTF-8/控制字符会放大至 6 倍）
	text := string(data)
	if modeltext.Size(text) <= inlineMaxBytes {
		res["Output"] = text
		return nil
	}
	return deliverSpilledInDir(outputDir, res, data, id)
}

// deliverSpilledInDir 将超限输出落盘并返回预览与磁盘原始字节偏移（供 read_file 直接定位尾部）。
func deliverSpilledInDir(outputDir string, res map[string]string, data []byte, id string) error {
	path, err := spillInDir(outputDir, id, data)
	if err != nil {
		return err
	}
	head := preview(data)
	tailOffset := len(data) - 4096
	if tailOffset < 0 {
		tailOffset = 0
	}
	res["Output"] = string(head)
	res["OutputFile"] = path
	res["TotalBytes"] = strconv.Itoa(len(data))
	res["Note"] = fmt.Sprintf(
		"Output is %d bytes, over the %d-byte inline limit; the full content has been saved to OutputFile. "+
			"The Output above is only a %d-byte head preview and does not represent the whole output. "+
			"Failure reasons, test summaries and stack traces are usually at the end: pass Offset=%d to read_file to read the tail directly, "+
			"or use grep to look for keywords.",
		len(data), inlineMaxBytes, len(head), tailOffset,
	)
	return nil
}

func getTools(m *Manager) []tool.Tool {
	toolSets := []tool.Tool{}

	commandRunTool := function.NewFunctionTool(
		func(ctx context.Context, req struct {
			Process string   `json:"Process" jsonschema:"description=Name of the program to execute."`
			Args    []string `json:"Args" jsonschema:"description=Arguments passed to the program."`
		}) (map[string]string, error) {
			if req.Process == "" {
				return nil, errors.New("`Process` cannot be empty")
			}
			id := m.Submit(SubmitOptions{Command: req.Process, Args: req.Args, WorkDir: m.workDir})
			if err := m.Start(id); err != nil {
				return nil, err
			}
			isFinished := func(st StatusInfo) bool {
				return st.Status == StatusDone || st.Status == StatusFailed || st.Status == StatusKilled
			}
			// 失败时合并 stderr（仅 Windows pipe 模式与 stdout 分离）
			buildResult := func(st StatusInfo, id string) (map[string]string, error) {
				out, err := m.Output(id, OutputOptions{Stream: "stdout"})
				if err != nil {
					return nil, err
				}
				res := map[string]string{
					"Id":       id,
					"Status":   st.Status,
					"ExitCode": strconv.Itoa(st.ExitCode),
				}
				if st.Status == StatusFailed {
					res["Error"] = st.Error
					errOut, err := m.Output(id, OutputOptions{Stream: "stderr"})
					if err != nil {
						return nil, err
					}
					// out 为独立副本可安全追加；合并后统一做单次落盘判定
					out = append(out, errOut...)
				}
				if err := deliverInDir(m.outputDir, res, out, id); err != nil {
					return nil, err
				}
				return res, nil
			}

			// 立即检查一次，避免短命令白等首个轮询 tick
			if st := m.Status(id); isFinished(st) {
				return buildResult(st, id)
			}

			deadline := time.After(20 * time.Second)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-deadline:
					st := m.Status(id)
					return map[string]string{
						"Id":      id,
						"Status":  st.Status,
						"Message": "Command has been running for 20 seconds and has been switched to background execution. Please use `command_status` to check its running status and `command_output` to retrieve its output",
					}, nil
				case <-ticker.C:
					if st := m.Status(id); isFinished(st) {
						return buildResult(st, id)
					}
				}
			}
		},
		function.WithName(commandRunToolName),
		function.WithDescription("Execute a command built from `Process` (program name) and `Args` (argument array). Pick the shell for the operating system: Windows only supports `powershell` or `cmd` (e.g. `Args=[\"-Command\",\"echo hello\"]`), while Unix/Linux/macOS use `bash`/`sh` (e.g. `Args=[\"-c\",\"echo hello\"]`). Blocks for at most 20 seconds: if the command finishes within that window it returns the status (`Status`), exit code (`ExitCode`) and output (`Output`) directly; if it is still running after 20 seconds it is switched to background execution and the command ID is returned, after which `command_status` checks its state, `command_output` fetches its output, `command_intervene` writes stdin or sends signals and `command_kill` terminates it forcefully. Output larger than the inline limit is saved to a file and only a head preview is returned inline; see `OutputFile` and `Note` in the result."),
	)

	commandStatusTool := function.NewFunctionTool(
		func(ctx context.Context, req struct {
			Id          string `json:"Id" jsonschema:"description=Optional: command ID. When omitted the status of every command is returned."`
			WaitSeconds int    `json:"WaitSeconds" jsonschema:"description=Optional: wait up to n seconds for the command to finish before returning its status; polls once per second and returns early as soon as the command completes. Defaults to 0 which returns the current status immediately without waiting."`
		}) (map[string]string, error) {
			if req.WaitSeconds < 0 {
				return nil, errors.New("`WaitSeconds` must be >= 0")
			}
			if req.Id != "" && req.WaitSeconds > 0 {
				deadline := time.After(time.Duration(req.WaitSeconds) * time.Second)
				ticker := time.NewTicker(time.Second)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-deadline:
						st := m.Status(req.Id)
						return map[string]string{
							"Id":       st.ID,
							"Status":   st.Status,
							"Pid":      strconv.Itoa(st.PID),
							"Error":    st.Error,
							"ExitCode": strconv.Itoa(st.ExitCode),
							"Msg":      "wait timed out, command still running",
						}, nil
					case <-ticker.C:
						st := m.Status(req.Id)
						if st.Status == "done" || st.Status == "failed" || st.Status == "killed" {
							return map[string]string{
								"Id":       st.ID,
								"Status":   st.Status,
								"Pid":      strconv.Itoa(st.PID),
								"Error":    st.Error,
								"ExitCode": strconv.Itoa(st.ExitCode),
							}, nil
						}
					}
				}
			}
			if req.Id != "" {
				st := m.Status(req.Id)
				return map[string]string{
					"Id":       st.ID,
					"Status":   st.Status,
					"Pid":      strconv.Itoa(st.PID),
					"Error":    st.Error,
					"ExitCode": strconv.Itoa(st.ExitCode),
				}, nil
			}
			list := m.StatusAll()
			return map[string]string{
				"StatusAll": marshalJson(list),
			}, nil
		},
		function.WithName(commandStatusToolName),
		function.WithDescription("Check command status; returns the status of every command when no ID is given. With WaitSeconds it blocks until the command completes (polling every second and returning as soon as it does), or returns the current status on timeout; suited to long-running async tasks and avoids repeated polling."),
	)

	commandOutputTool := function.NewFunctionTool(
		func(ctx context.Context, req struct {
			Id     string `json:"Id" jsonschema:"description=Command ID."`
			Stream string `json:"Stream" jsonschema:"description=Optional: output stream; stdout or stderr. Defaults to stdout."`
		}) (map[string]string, error) {
			if req.Id == "" {
				return nil, errors.New("`Id` cannot be empty")
			}
			if req.Stream == "" {
				req.Stream = "stdout"
			}
			data, err := m.Output(req.Id, OutputOptions{Stream: req.Stream})
			if err != nil {
				return nil, err
			}
			res := map[string]string{"Id": req.Id}
			if err := deliverInDir(m.outputDir, res, data, req.Id); err != nil {
				return nil, err
			}
			return res, nil
		},
		function.WithName(commandOutputToolName),
		function.WithDescription("Fetch command output; choose stdout or stderr. Output larger than the inline limit is saved to a file and only a head preview is returned inline; see `OutputFile` and `Note` in the result."),
	)

	commandInterveneTool := function.NewFunctionTool(
		func(ctx context.Context, req struct {
			Id     string `json:"Id" jsonschema:"description=Command ID."`
			Input  string `json:"Input" jsonschema:"description=Optional: string written to stdin."`
			Signal string `json:"Signal" jsonschema:"description=Optional: signal type such as SIGINT/SIGTERM/SIGKILL (support varies across platforms)."`
		}) (map[string]string, error) {
			if req.Id == "" {
				return nil, errors.New("`Id` cannot be empty")
			}
			if req.Input != "" {
				if err := m.WriteStdin(req.Id, []byte(req.Input)); err != nil {
					return nil, err
				}
				return map[string]string{"Id": req.Id, "Msg": "input written to stdin"}, nil
			}
			if req.Signal != "" {
				if err := m.Signal(req.Id, req.Signal); err != nil {
					return nil, err
				}
				return map[string]string{"Id": req.Id, "Msg": "signal sent"}, nil
			}
			return map[string]string{"Id": req.Id, "Msg": "no action taken; provide `Input` or `Signal`"}, nil
		},
		function.WithName(commandInterveneToolName),
		function.WithDescription("Write to stdin or send a signal to a running command. Windows only supports stdin and forced termination, so use `command_kill` when you need to terminate a command."),
	)

	commandKillTool := function.NewFunctionTool(
		func(ctx context.Context, req struct {
			Id string `json:"Id" jsonschema:"description=Command ID."`
		}) (map[string]string, error) {
			if req.Id == "" {
				return nil, errors.New("`Id` cannot be empty")
			}
			if err := m.Kill(req.Id); err != nil {
				return nil, err
			}
			st := m.Status(req.Id)
			return map[string]string{"Id": req.Id, "Status": st.Status}, nil
		},
		function.WithName(commandKillToolName),
		function.WithDescription("Forcefully terminate a running command."),
	)

	toolSets = append(toolSets, commandRunTool, commandStatusTool, commandOutputTool, commandInterveneTool, commandKillTool)
	return toolSets
}

func marshalJson(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
