package localexec

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

func isTerminalStatus(status string) bool {
	return status == StatusDone || status == StatusFailed || status == StatusKilled
}

func statusResultMap(st StatusInfo) map[string]string {
	return map[string]string{
		"Id":       st.ID,
		"Status":   st.Status,
		"Pid":      strconv.Itoa(st.PID),
		"Error":    st.Error,
		"ExitCode": strconv.Itoa(st.ExitCode),
	}
}

func getTools(m *Manager) []tool.Tool {
	tools := []tool.Tool{}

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
				if err := deliverInOutputDir(m.outputDir, res, out, id); err != nil {
					return nil, err
				}
				return res, nil
			}

			done := m.WaitChan(id)
			// 立即检查一次，避免短命令并发完成时先命中超时分支
			if st := m.Status(id); isTerminalStatus(st.Status) {
				return buildResult(st, id)
			}

			timer := time.NewTimer(20 * time.Second)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				_ = m.Kill(id)
				return nil, ctx.Err()
			case <-done:
				return buildResult(m.Status(id), id)
			case <-timer.C:
				if st := m.Status(id); isTerminalStatus(st.Status) {
					return buildResult(st, id)
				}
				st := m.Status(id)
				return map[string]string{
					"Id":      id,
					"Status":  st.Status,
					"Message": "Command has been running for 20 seconds and has been switched to background execution. Please use `command_status` to check its running status and `command_output` to retrieve its output",
				}, nil
			}
		},
		function.WithName(CommandRunToolName),
		function.WithDescription("Execute a command built from `Process` (program name) and `Args` (argument array). Pick the shell for the operating system: Windows only supports `powershell` or `cmd` (e.g. `Args=[\"-Command\",\"echo hello\"]`), while Unix/Linux/macOS use `bash`/`sh` (e.g. `Args=[\"-c\",\"echo hello\"]`). Blocks for at most 20 seconds: if the command finishes within that window it returns the status (`Status`), exit code (`ExitCode`) and output (`Output`) directly; if it is still running after 20 seconds it is switched to background execution and the command ID is returned, after which `command_status` checks its state, `command_output` fetches its output, `command_intervene` writes stdin or sends signals and `command_kill` terminates it forcefully. Output larger than the inline limit is saved to a file and only a head preview is returned inline; see `OutputFile` and `Note` in the result."),
	)

	commandStatusTool := function.NewFunctionTool(
		func(ctx context.Context, req struct {
			ID          string `json:"Id" jsonschema:"description=Optional: command ID. When omitted the status of every command is returned."`
			WaitSeconds int    `json:"WaitSeconds" jsonschema:"description=Optional: wait up to n seconds for the command to finish before returning its status; polls once per second and returns early as soon as the command completes. Defaults to 0 which returns the current status immediately without waiting."`
		}) (map[string]string, error) {
			if req.WaitSeconds < 0 {
				return nil, errors.New("`WaitSeconds` must be >= 0")
			}
			if req.ID != "" && req.WaitSeconds > 0 {
				done := m.WaitChan(req.ID)
				timer := time.NewTimer(time.Duration(req.WaitSeconds) * time.Second)
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-done:
					return statusResultMap(m.Status(req.ID)), nil
				case <-timer.C:
					st := m.Status(req.ID)
					res := statusResultMap(st)
					if !isTerminalStatus(st.Status) {
						res["Msg"] = "wait timed out, command still running"
					}
					return res, nil
				}
			}
			if req.ID != "" {
				return statusResultMap(m.Status(req.ID)), nil
			}
			list := m.StatusAll()
			return map[string]string{
				"StatusAll": marshalJSON(list),
			}, nil
		},
		function.WithName(CommandStatusToolName),
		function.WithDescription("Check command status; returns the status of every command when no ID is given. With WaitSeconds it blocks until the command completes (polling every second and returning as soon as it does), or returns the current status on timeout; suited to long-running async tasks and avoids repeated polling."),
	)

	commandOutputTool := function.NewFunctionTool(
		func(ctx context.Context, req struct {
			ID     string `json:"Id" jsonschema:"description=Command ID."`
			Stream string `json:"Stream" jsonschema:"description=Optional: output stream; stdout or stderr. Defaults to stdout."`
		}) (map[string]string, error) {
			if req.ID == "" {
				return nil, errors.New("`Id` cannot be empty")
			}
			if req.Stream == "" {
				req.Stream = "stdout"
			}
			data, err := m.Output(req.ID, OutputOptions{Stream: req.Stream})
			if err != nil {
				return nil, err
			}
			res := map[string]string{"Id": req.ID}
			if err := deliverInOutputDir(m.outputDir, res, data, req.ID); err != nil {
				return nil, err
			}
			return res, nil
		},
		function.WithName(CommandOutputToolName),
		function.WithDescription("Fetch command output; choose stdout or stderr. Output larger than the inline limit is saved to a file and only a head preview is returned inline; see `OutputFile` and `Note` in the result."),
	)

	commandInterveneTool := function.NewFunctionTool(
		func(ctx context.Context, req struct {
			ID     string `json:"Id" jsonschema:"description=Command ID."`
			Input  string `json:"Input" jsonschema:"description=Optional: string written to stdin."`
			Signal string `json:"Signal" jsonschema:"description=Optional: signal type such as SIGINT/SIGTERM/SIGKILL (support varies across platforms)."`
		}) (map[string]string, error) {
			if req.ID == "" {
				return nil, errors.New("`Id` cannot be empty")
			}
			if req.Input != "" {
				if err := m.WriteStdin(req.ID, []byte(req.Input)); err != nil {
					return nil, err
				}
				return map[string]string{"Id": req.ID, "Msg": "input written to stdin"}, nil
			}
			if req.Signal != "" {
				if err := m.Signal(req.ID, req.Signal); err != nil {
					return nil, err
				}
				return map[string]string{"Id": req.ID, "Msg": "signal sent"}, nil
			}
			return map[string]string{"Id": req.ID, "Msg": "no action taken; provide `Input` or `Signal`"}, nil
		},
		function.WithName(CommandInterveneToolName),
		function.WithDescription("Write to stdin or send a signal to a running command. Windows only supports stdin and forced termination, so use `command_kill` when you need to terminate a command."),
	)

	commandKillTool := function.NewFunctionTool(
		func(ctx context.Context, req struct {
			ID string `json:"Id" jsonschema:"description=Command ID."`
		}) (map[string]string, error) {
			if req.ID == "" {
				return nil, errors.New("`Id` cannot be empty")
			}
			if err := m.Kill(req.ID); err != nil {
				return nil, err
			}
			st := m.Status(req.ID)
			return map[string]string{"Id": req.ID, "Status": st.Status}, nil
		},
		function.WithName(CommandKillToolName),
		function.WithDescription("Forcefully terminate a running command."),
	)

	tools = append(tools, commandRunTool, commandStatusTool, commandOutputTool, commandInterveneTool, commandKillTool)
	return tools
}

func marshalJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
