package localexec

import (
	"context"
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"HyperBot/service/layout"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func TestLocalExecWorkDirAndOutputDir(t *testing.T) {
	ws := t.TempDir()
	outDir := filepath.Join(t.TempDir(), "custom-output")
	ts := LocalExecWithOptions(ws, outDir).(*LocalExecToolSet)
	t.Cleanup(func() { _ = ts.Close() })

	runTool := ts.Tools(context.Background())[0].(tool.CallableTool)

	proc := "sh"
	cmdArgs := []string{"-c", "pwd"}
	if runtime.GOOS == "windows" {
		proc = "cmd"
		cmdArgs = []string{"/c", "cd"}
	}
	payload, err := json.Marshal(map[string]any{
		"Process": proc,
		"Args":    cmdArgs,
	})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	raw, err := runTool.Call(context.Background(), payload)
	if err != nil {
		t.Fatalf("command_run pwd failed: %v", err)
	}
	res := raw.(map[string]string)
	if got := strings.TrimSpace(res["Output"]); got != ws {
		t.Fatalf("command_run cwd = %q, want %q", got, ws)
	}

	// 验证超限输出落盘至注入的 outputDir/tool-outputs
	big := make([]byte, inlineMaxBytes+10)
	spilledRes := map[string]string{}
	if err := deliverInOutputDir(ts.mgr.outputDir, spilledRes, big, "job-wd"); err != nil {
		t.Fatalf("deliverInOutputDir: %v", err)
	}
	wantPrefix := filepath.Join(outDir, layout.ToolOutputsFolder) + string(filepath.Separator)
	if !strings.HasPrefix(spilledRes["OutputFile"], wantPrefix) {
		t.Fatalf("OutputFile = %q, want prefix %q", spilledRes["OutputFile"], wantPrefix)
	}

	// 验证未注入 outputDir 时回退至 <HYPERBOT_HOME>/cache/tool-outputs
	homeDir := filepath.Join(t.TempDir(), "hb-home")
	t.Setenv(layout.EnvHomeDir, homeDir)
	fallbackDir, err := spillDirInOutputDir("")
	if err != nil {
		t.Fatalf("spillDirInOutputDir fallback: %v", err)
	}
	wantFallback := layout.NewHome(homeDir).ToolOutputsDir()
	if fallbackDir != wantFallback {
		t.Fatalf("fallback spillDir = %q, want %q", fallbackDir, wantFallback)
	}
}
