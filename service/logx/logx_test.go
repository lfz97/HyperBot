package logx

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/layout"
)

func TestRotatingWriterRotatesAndCapsBackups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	w, err := NewRotatingWriter(path, RotateConfig{
		MaxBytes:   1 << 20,
		MaxBackups: 2,
	})
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	defer w.Close()

	// lumberjack 最小轮转单位为 1 MiB：写入 4 批各 ~600 KiB 触发 3 次轮转。
	pad := strings.Repeat("x", 600*1024)
	for i := 1; i <= 4; i++ {
		line := fmt.Sprintf("batch-%02d-%s\n", i, pad)
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatalf("Write(%d): %v", i, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cur, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read active log: %v", err)
	}
	if !strings.Contains(string(cur), "batch-04-") {
		t.Fatalf("active log missing batch-04 (len=%d)", len(cur))
	}

	// lumberjack 清理旧归档在后台 goroutine 中执行，轮询等待其收敛至 MaxBackups=2。
	var backups []string
	for range 50 {
		backups = nil
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "app-") && strings.HasSuffix(e.Name(), ".log") {
				backups = append(backups, e.Name())
			}
		}
		if len(backups) > 0 && len(backups) <= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(backups) == 0 || len(backups) > 2 {
		t.Fatalf("unexpected rotated backup count (%d): %v", len(backups), backups)
	}
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatalf(".3 legacy backup must not exist, stat err=%v", err)
	}
}

func TestRotatingWriterConcurrentSafe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "race.log")
	w, err := NewRotatingWriter(path, RotateConfig{
		MaxBytes:   256,
		MaxBackups: 3,
	})
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	defer w.Close()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				_, _ = fmt.Fprintf(w, "worker=%d seq=%d payload=0123456789\n", id, i)
			}
		}(g)
	}
	wg.Wait()
	if err := w.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
}

func TestSanitizeAgentLogName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"main", "main"},
		{"code-reviewer_v2.1", "code-reviewer_v2.1"},
		{"../etc/passwd", "_etc_passwd"},
		{"..", "unknown"},
		{"   ", "unknown"},
		{"a/b\\c", "a_b_c"},
	}
	for _, tc := range cases {
		if got := SanitizeAgentLogName(tc.in); got != tc.want {
			t.Errorf("SanitizeAgentLogName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestContextAgentID(t *testing.T) {
	if got := AgentIDFromContext(nil); got != "" {
		t.Fatalf("nil ctx agentID = %q, want empty", got)
	}
	ctx := WithAgentID(context.Background(), "  ops  ")
	if got := AgentIDFromContext(ctx); got != "ops" {
		t.Fatalf("AgentIDFromContext = %q, want ops", got)
	}
}

func simulatedFrameworkLogf(mgr *Manager, agentID, msg string) {
	mgr.AgentForFramework(agentID).Infof("%s", msg)
}

func TestManagerDaemonSplitsSubsystemAndAgentLogs(t *testing.T) {
	logsDir := t.TempDir()
	mgr := NewManager(Options{
		LogsDir: logsDir,
		Mode:    ModeDaemon,
		Level:   "debug",
	})
	if mgr.OpenErr() != nil {
		t.Fatalf("OpenErr = %v", mgr.OpenErr())
	}

	// 启动后仅主日志 daemon.log 存在，adapter.log 与 agents/ 均按需惰性创建。
	if _, err := os.Stat(filepath.Join(logsDir, layout.DaemonLogFile)); err != nil {
		t.Fatalf("daemon.log missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(logsDir, layout.AdapterLogFile)); !os.IsNotExist(err) {
		t.Fatalf("adapter.log should be lazy, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(logsDir, layout.LogAgentsDir)); !os.IsNotExist(err) {
		t.Fatalf("agents dir should be lazy, stat err=%v", err)
	}

	mgr.Daemon().Infof("http listening addr=127.0.0.1:18789")
	mgr.Gateway().Infof("gateway ready agents=2")
	mgr.Adapter().Warnf("im inbound rejected channel=qq:1")
	mgr.Agent("main").Infof("turn started session=s1")
	simulatedFrameworkLogf(mgr, "ops", "Pre-LLM context compaction result: outcome=success")
	_, _ = mgr.RecoveryWriter().Write([]byte("panic: boom\n"))

	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	daemonRaw, err := os.ReadFile(filepath.Join(logsDir, layout.DaemonLogFile))
	if err != nil {
		t.Fatalf("read daemon.log: %v", err)
	}
	daemonStr := string(daemonRaw)
	for _, want := range []string{
		"http listening addr=127.0.0.1:18789",
		`"component": "daemon"`,
		"gateway ready agents=2",
		`"component": "gateway"`,
		"panic: boom",
		"logx/logx_test.go:",
	} {
		if !strings.Contains(daemonStr, want) {
			t.Errorf("daemon.log missing %q:\n%s", want, daemonStr)
		}
	}

	adapterRaw, err := os.ReadFile(filepath.Join(logsDir, layout.AdapterLogFile))
	if err != nil {
		t.Fatalf("read adapter.log: %v", err)
	}
	adapterStr := string(adapterRaw)
	if !strings.Contains(adapterStr, "im inbound rejected channel=qq:1") || !strings.Contains(adapterStr, `"component": "adapter"`) {
		t.Errorf("adapter.log unexpected:\n%s", adapterStr)
	}

	mainRaw, err := os.ReadFile(filepath.Join(logsDir, layout.LogAgentsDir, "main.log"))
	if err != nil {
		t.Fatalf("read agents/main.log: %v", err)
	}
	mainStr := string(mainRaw)
	if !strings.Contains(mainStr, "turn started session=s1") || !strings.Contains(mainStr, `"agent": "main"`) {
		t.Errorf("agents/main.log unexpected:\n%s", mainStr)
	}

	opsRaw, err := os.ReadFile(filepath.Join(logsDir, layout.LogAgentsDir, "ops.log"))
	if err != nil {
		t.Fatalf("read agents/ops.log: %v", err)
	}
	opsStr := string(opsRaw)
	if !strings.Contains(opsStr, "Pre-LLM context compaction result") || !strings.Contains(opsStr, `"agent": "ops"`) {
		t.Errorf("agents/ops.log unexpected:\n%s", opsStr)
	}
	// CallerSkip=1 应跳过 simulatedFrameworkLogf，指向当前测试函数行号。
	if !strings.Contains(opsStr, "logx/logx_test.go:") {
		t.Errorf("agents/ops.log expected caller in logx_test.go:\n%s", opsStr)
	}
}

func TestManagerTUIIsolatesToTUILogOnly(t *testing.T) {
	logsDir := t.TempDir()
	mgr := NewManager(Options{
		LogsDir: logsDir,
		Mode:    ModeTUI,
		Level:   "info",
	})
	if mgr.OpenErr() != nil {
		t.Fatalf("OpenErr = %v", mgr.OpenErr())
	}
	mgr.TUI().Infof("client attached user=u1")
	mgr.Daemon().Infof("routed to tui log")
	mgr.Adapter().Infof("also routed to tui log")
	mgr.Agent("main").Infof("also routed to tui log")
	mgr.TUI().Debugf("filtered out at info level")
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, err := os.Stat(filepath.Join(logsDir, layout.DaemonLogFile)); !os.IsNotExist(err) {
		t.Fatalf("TUI mode must not create daemon.log, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(logsDir, layout.AdapterLogFile)); !os.IsNotExist(err) {
		t.Fatalf("TUI mode must not create adapter.log, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(logsDir, layout.LogAgentsDir)); !os.IsNotExist(err) {
		t.Fatalf("TUI mode must not create agents/, stat err=%v", err)
	}

	raw, err := os.ReadFile(filepath.Join(logsDir, layout.TUILogFile))
	if err != nil {
		t.Fatalf("read tui.log: %v", err)
	}
	content := string(raw)
	if !strings.Contains(content, "client attached user=u1") {
		t.Errorf("tui.log missing info entry:\n%s", content)
	}
	if strings.Contains(content, "filtered out at info level") {
		t.Errorf("tui.log should filter debug at info level:\n%s", content)
	}
}

func TestManagerUnwritableDirFallsBackToDiscard(t *testing.T) {
	fileAsDir := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(fileAsDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(Options{
		LogsDir: fileAsDir,
		Mode:    ModeDaemon,
	})
	defer mgr.Close()

	if mgr.OpenErr() == nil {
		t.Fatal("expected non-nil OpenErr when LogsDir is a regular file")
	}
	// 所有 logger 仍必须非 nil 且安全可写。
	mgr.Daemon().Infof("discarded")
	mgr.Gateway().Infof("discarded")
	mgr.Adapter().Infof("discarded")
	mgr.Agent("main").Infof("discarded")
	mgr.TUI().Infof("discarded")
}
