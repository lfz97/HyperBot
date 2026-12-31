package boot

import (
	"context"
	stdlog "log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/api"
	"HyperBot/service/engine/config"
	"HyperBot/service/layout"
	"HyperBot/service/logx"

	"trpc.group/trpc-go/trpc-agent-go/log"
)

func TestResolveHomeDirDefaultAndEnvOverride(t *testing.T) {
	t.Setenv(EnvHomeDir, "")
	gotDefault, err := ResolveHomeDir()
	if err != nil {
		t.Fatalf("ResolveHomeDir() default error = %v", err)
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	wantDefault := filepath.Join(userHome, layout.HomeFolder)
	if gotDefault != wantDefault {
		t.Fatalf("default HomeDir = %q, want %q", gotDefault, wantDefault)
	}

	custom := filepath.Join(t.TempDir(), "custom-home")
	t.Setenv(EnvHomeDir, custom)
	gotCustom, err := ResolveHomeDir()
	if err != nil {
		t.Fatalf("ResolveHomeDir() custom error = %v", err)
	}
	if gotCustom != custom {
		t.Fatalf("custom HomeDir = %q, want %q", gotCustom, custom)
	}

	t.Setenv(EnvHomeDir, "~/hyperbot-alt")
	gotTilde, err := ResolveHomeDir()
	if err != nil {
		t.Fatalf("ResolveHomeDir() tilde error = %v", err)
	}
	wantTilde := filepath.Join(userHome, "hyperbot-alt")
	if gotTilde != wantTilde {
		t.Fatalf("tilde HomeDir = %q, want %q", gotTilde, wantTilde)
	}
}

func TestPrepareProcessEnvDaemonLayoutAndContextLogRouting(t *testing.T) {
	home := layout.DefaultHome(t.TempDir()).Dir()
	t.Setenv(EnvHomeDir, home)
	t.Setenv(EnvLogLevel, "debug")

	env, err := PrepareProcessEnvForMode(logx.ModeDaemon)
	if err != nil {
		t.Fatalf("PrepareProcessEnvForMode(daemon) error = %v", err)
	}

	if _, err := os.Stat(env.GatewayDBPath); !os.IsNotExist(err) {
		t.Fatalf("首启不得提前写出 gateway.db，stat err = %v", err)
	}
	if _, err := os.Stat(env.ObservabilityConfigPath); !os.IsNotExist(err) {
		t.Fatalf("首启不得提前写出 observability.json，stat err = %v", err)
	}
	if env.HomeDir != home {
		t.Fatalf("HomeDir = %q, want %q", env.HomeDir, home)
	}
	if env.WorkDir == "" {
		t.Fatalf("WorkDir must be non-empty")
	}
	if env.Layout.Dir() != home {
		t.Fatalf("Layout.Dir() = %q, want %q", env.Layout.Dir(), home)
	}
	if env.GatewayDir != filepath.Join(home, layout.GatewayFolder) {
		t.Fatalf("GatewayDir = %q", env.GatewayDir)
	}
	if env.GatewayDBPath != filepath.Join(home, layout.GatewayFolder, layout.GatewayDBFile) {
		t.Fatalf("GatewayDBPath = %q", env.GatewayDBPath)
	}
	if env.ObservabilityConfigPath != filepath.Join(home, layout.GatewayFolder, layout.ObservabilityConfigFile) {
		t.Fatalf("ObservabilityConfigPath = %q", env.ObservabilityConfigPath)
	}
	if env.HTTPDir != filepath.Join(home, layout.HTTPFolder) {
		t.Fatalf("HTTPDir = %q", env.HTTPDir)
	}
	if env.HTTPConfigPath != filepath.Join(home, layout.HTTPFolder, layout.HTTPConfigFile) {
		t.Fatalf("HTTPConfigPath = %q", env.HTTPConfigPath)
	}
	if env.IMDBPath != filepath.Join(home, layout.AdaptersFolder, layout.IMAdapterFolder, layout.IMDBFile) {
		t.Fatalf("IMDBPath = %q", env.IMDBPath)
	}
	if env.TUIConfigPath != filepath.Join(home, layout.RunFolder, layout.TUIConfigFile) {
		t.Fatalf("TUIConfigPath = %q", env.TUIConfigPath)
	}
	if env.DaemonInfoPath != filepath.Join(home, layout.RunFolder, layout.DaemonStateFile) {
		t.Fatalf("DaemonInfoPath = %q", env.DaemonInfoPath)
	}
	if env.SchedulesPath != filepath.Join(home, layout.AdaptersFolder, layout.SchedulerAdapterFolder, layout.SchedulerDBFile) {
		t.Fatalf("SchedulesPath = %q", env.SchedulesPath)
	}
	if env.CacheDir != filepath.Join(home, layout.CacheFolder) {
		t.Fatalf("CacheDir = %q", env.CacheDir)
	}
	for _, dir := range []string{env.GatewayDir, env.HTTPDir, env.RunDir, env.AdaptersDir, env.CacheDir, env.LogsDir} {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("expected directory %q to exist (err=%v)", dir, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "state")); !os.IsNotExist(err) {
		t.Fatalf("legacy state dir must not be created, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(home, layout.SkillsFolder)); !os.IsNotExist(err) {
		t.Fatalf("global skills dir must not be created, stat err=%v", err)
	}

	// 验证框架全局日志进 daemon.log，而带 agentID 的上下文日志自动分流进 logs/agents/<id>.log。
	log.Infof("framework-global-line")
	log.InfofContext(logx.WithAgentID(context.Background(), "alpha"), "agent-alpha-compaction-line")
	logx.Adapter().Infof("adapter-im-line")
	env.Close()

	daemonBytes, err := os.ReadFile(filepath.Join(env.LogsDir, layout.DaemonLogFile))
	if err != nil {
		t.Fatalf("read daemon.log: %v", err)
	}
	if !strings.Contains(string(daemonBytes), "framework-global-line") {
		t.Errorf("daemon.log missing framework-global-line:\n%s", string(daemonBytes))
	}
	if strings.Contains(string(daemonBytes), "agent-alpha-compaction-line") {
		t.Errorf("agent-scoped context log must not leak into daemon.log:\n%s", string(daemonBytes))
	}

	alphaBytes, err := os.ReadFile(filepath.Join(env.LogsDir, layout.LogAgentsDir, "alpha.log"))
	if err != nil {
		t.Fatalf("read agents/alpha.log: %v", err)
	}
	if !strings.Contains(string(alphaBytes), "agent-alpha-compaction-line") || !strings.Contains(string(alphaBytes), `"agent": "alpha"`) {
		t.Errorf("agents/alpha.log unexpected:\n%s", string(alphaBytes))
	}

	adapterBytes, err := os.ReadFile(filepath.Join(env.LogsDir, layout.AdapterLogFile))
	if err != nil {
		t.Fatalf("read adapter.log: %v", err)
	}
	if !strings.Contains(string(adapterBytes), "adapter-im-line") {
		t.Errorf("adapter.log missing adapter-im-line:\n%s", string(adapterBytes))
	}
}

func TestPrepareProcessEnvTUIModeIsolatesLogAndSkipsDaemonDirs(t *testing.T) {
	home := layout.DefaultHome(t.TempDir()).Dir()
	t.Setenv(EnvHomeDir, home)

	env, err := PrepareProcessEnvForMode(logx.ModeTUI)
	if err != nil {
		t.Fatalf("PrepareProcessEnvForMode(tui) error = %v", err)
	}
	logx.TUI().Infof("tui-only-line")
	env.Close()

	if _, err := os.Stat(filepath.Join(env.LogsDir, layout.TUILogFile)); err != nil {
		t.Fatalf("tui.log missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.LogsDir, layout.DaemonLogFile)); !os.IsNotExist(err) {
		t.Fatalf("TUI mode must not create daemon.log, stat err=%v", err)
	}
	if _, err := os.Stat(env.AdaptersDir); !os.IsNotExist(err) {
		t.Fatalf("TUI mode must not create daemon adapters dir, stat err=%v", err)
	}
}

func TestRedirectFrameworkLogFallsBackToDiscard(t *testing.T) {
	// 用普通文件作父路径以触发 ENOTDIR，避免 root 下只读目录权限测试失效
	tmp := t.TempDir()
	parent := filepath.Join(tmp, "notadir")
	if err := os.WriteFile(parent, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := &ProcessEnv{HomeDir: parent, LogsDir: filepath.Join(parent, layout.LogsFolder)}
	env.redirectFrameworkLogWithLevel(logx.ModeDaemon, "")
	defer env.Close()

	if env.LogManager == nil || env.LogManager.OpenErr() == nil {
		t.Fatalf("打开失败时 LogManager.OpenErr() 应非 nil")
	}
	if len(env.Notices) != 1 || env.Notices[0].Kind != api.NoticeWarning || env.Notices[0].Code != api.NoticeCodeBootLogUnwritable {
		t.Fatalf("打开失败应推送 1 条 boot_log_unwritable warning notice，got %+v", env.Notices)
	}
	if stdlog.Writer() == os.Stderr {
		t.Fatal("标准库 log 未被重定向（仍指向 os.Stderr）")
	}
	if log.Default == nil || log.ContextDefault == nil {
		t.Fatal("框架 logger 被置空：丢弃路径也必须给出可用的 logger")
	}
}

func TestStartObservabilityDisabledAndUnsupported(t *testing.T) {
	ob, notices := StartObservability(config.Observability{Enabled: false, Service: "unknown"})
	if ob != nil || len(notices) != 0 {
		t.Fatalf("disabled observability = (%v, %+v), want (nil, empty)", ob, notices)
	}

	ob, notices = StartObservability(config.Observability{Enabled: true, Service: "unknown"})
	if ob != nil || len(notices) != 1 || notices[0].Code != api.NoticeCodeObsUnsupported || notices[0].Kind != api.NoticeWarning {
		t.Fatalf("unsupported observability = (%v, %+v), want obs_unsupported warning", ob, notices)
	}
}

func TestEnvOptionsOverrideHomeAndLogLevel(t *testing.T) {
	envHome := filepath.Join(t.TempDir(), "from-env")
	cliHome := filepath.Join(t.TempDir(), "from-cli")
	t.Setenv(EnvHomeDir, envHome)
	t.Setenv(EnvLogLevel, "debug")

	got, err := ResolveHomeDirWith(cliHome)
	if err != nil {
		t.Fatalf("ResolveHomeDirWith() error = %v", err)
	}
	if got != cliHome {
		t.Fatalf("ResolveHomeDirWith = %q, want %q", got, cliHome)
	}

	env, err := PrepareProcessEnvWithOptions(logx.ModeTUI, EnvOptions{
		HomeDir:  cliHome,
		LogLevel: "warn",
	})
	if err != nil {
		t.Fatalf("PrepareProcessEnvWithOptions() error = %v", err)
	}
	defer env.Close()

	if env.HomeDir != cliHome {
		t.Fatalf("env.HomeDir = %q, want %q", env.HomeDir, cliHome)
	}
	logx.TUI().Debugf("filtered debug line")
	logx.TUI().Warnf("visible warn line")
	env.Close()

	raw, err := os.ReadFile(filepath.Join(cliHome, layout.LogsFolder, layout.TUILogFile))
	if err != nil {
		t.Fatalf("read tui.log: %v", err)
	}
	content := string(raw)
	if strings.Contains(content, "filtered debug line") {
		t.Fatalf("expected debug line to be filtered at warn level, got:\n%s", content)
	}
	if !strings.Contains(content, "visible warn line") {
		t.Fatalf("expected warn line in tui.log, got:\n%s", content)
	}
}
