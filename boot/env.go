package boot

import (
	"context"
	"fmt"
	stdlog "log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/adapter/httpapi"
	"HyperBot/service/adapter/im"
	"HyperBot/service/adapter/scheduler"
	"HyperBot/service/api"
	"HyperBot/service/engine/config"
	"HyperBot/service/gateway"
	"HyperBot/service/logx"
	"HyperBot/service/observability"
	"HyperBot/service/tui"

	"go.uber.org/zap"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/log"
	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

const (
	// EnvHomeDir 允许通过环境变量覆盖默认的 ~/.hyperbot/ 根目录。
	EnvHomeDir = "HYPERBOT_HOME"
	// EnvLogLevel 允许通过环境变量覆盖默认日志级别（debug/info/warn/error）。
	EnvLogLevel = "HYPERBOT_LOG_LEVEL"
	// EnvAddr 允许通过环境变量覆盖 HTTP/SSE 监听地址。
	EnvAddr = "HYPERBOT_ADDR"
	// EnvToken 允许通过环境变量覆盖 HTTP/SSE 鉴权 Bearer Token。
	EnvToken = "HYPERBOT_TOKEN"
	// EnvWorkDir 允许通过环境变量覆盖守护进程工作目录。
	EnvWorkDir = "HYPERBOT_WORKDIR"
)

// EnvOptions 允许 CLI（如 Cobra/Viper）显式覆盖根目录与日志级别；留空字段回退环境变量与默认值。
type EnvOptions struct {
	HomeDir  string
	LogLevel string
}

// ProcessEnv 保存进程级根目录布局、日志管理器与非致命启动提示。
type ProcessEnv struct {
	WorkDir            string
	ExeDir             string
	HomeDir            string // <HYPERBOT_HOME>（默认 ~/.hyperbot）
	GatewayConfigPath  string // <HomeDir>/gateway.json
	MCPConfigPath      string // <HomeDir>/mcp.json
	AdaptersConfigPath string // <HomeDir>/adapters.json
	TUIConfigPath      string // <HomeDir>/tui.json
	SkillsDir          string // <HomeDir>/skills
	StateDir           string // <HomeDir>/state
	DaemonInfoPath     string // <HomeDir>/state/daemon.json
	IMBindingsPath     string // <HomeDir>/state/im-reply-bindings.json
	SchedulesPath      string // <HomeDir>/state/schedules.json
	CacheDir           string // <HomeDir>/cache（兼作 Engine/localexec 工具输出缓存目录）
	LogsDir            string // <HomeDir>/logs
	LogManager         *logx.Manager
	Notices            []api.Notice

	restoreLog func()
}

// ResolveHomeDir 解析 HyperBot 单一根目录：优先取 HYPERBOT_HOME 环境变量，默认落至 ~/.hyperbot。
func ResolveHomeDir() (string, error) {
	return ResolveHomeDirWith("")
}

func expandHomeDir(raw string) (string, error) {
	if raw == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Clean(home), nil
	}
	if strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Clean(filepath.Join(home, raw[2:])), nil
	}
	return filepath.Clean(raw), nil
}

// ResolveHomeDirWith 解析 HyperBot 单一根目录：优先级为显式 override > HYPERBOT_HOME 环境变量 > ~/.hyperbot。
func ResolveHomeDirWith(override string) (string, error) {
	raw := strings.TrimSpace(override)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv(EnvHomeDir))
	}
	if raw != "" {
		resolved, err := expandHomeDir(raw)
		if err != nil {
			return "", fmt.Errorf("failed to resolve home directory for %s: %w", EnvHomeDir, err)
		}
		return resolved, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to resolve user home directory: %w", err)
	}
	return filepath.Join(home, api.DefaultConfigFolder), nil
}

// PrepareProcessEnv 按 Daemon 模式初始化 ~/.hyperbot（或 HYPERBOT_HOME）目录结构并重定向进程日志。
// 不会自动写入 gateway.json，缺省配置由上层 Gateway 引导创建。
func PrepareProcessEnv() (*ProcessEnv, error) {
	return PrepareProcessEnvForMode(logx.ModeDaemon)
}

// PrepareProcessEnvForMode 按指定进程模式（Daemon / TUI）初始化目录与隔离日志。
func PrepareProcessEnvForMode(mode logx.Mode) (*ProcessEnv, error) {
	return PrepareProcessEnvWithOptions(mode, EnvOptions{})
}

// PrepareProcessEnvWithOptions 按指定进程模式与可选 CLI 覆盖项初始化目录与隔离日志。
func PrepareProcessEnvWithOptions(mode logx.Mode, opts EnvOptions) (*ProcessEnv, error) {
	if mode != logx.ModeTUI {
		mode = logx.ModeDaemon
	}
	env := &ProcessEnv{}

	homeDir, err := ResolveHomeDirWith(opts.HomeDir)
	if err != nil {
		return nil, err
	}
	env.HomeDir = homeDir

	if exePath, err := os.Executable(); err == nil {
		env.ExeDir = filepath.Dir(exePath)
	}
	// Getwd 失败时回退到 HomeDir，保证 WorkDir 非空
	env.WorkDir, err = os.Getwd()
	if err != nil {
		env.WorkDir = env.HomeDir
	}

	env.GatewayConfigPath = filepath.Join(env.HomeDir, gateway.DefaultConfigFile)
	env.MCPConfigPath = filepath.Join(env.HomeDir, gateway.DefaultMCPFile)
	env.AdaptersConfigPath = filepath.Join(env.HomeDir, adapter.DefaultConfigFile)
	env.TUIConfigPath = filepath.Join(env.HomeDir, tui.DefaultConfigFile)
	env.SkillsDir = filepath.Join(env.HomeDir, api.DefaultSkillsFolder)
	env.StateDir = filepath.Join(env.HomeDir, api.DefaultStateFolder)
	env.DaemonInfoPath = filepath.Join(env.StateDir, httpapi.DefaultDaemonFile)
	env.IMBindingsPath = filepath.Join(env.StateDir, im.DefaultBindingsFile)
	env.SchedulesPath = filepath.Join(env.StateDir, scheduler.DefaultSchedulesFile)
	env.CacheDir = filepath.Join(env.HomeDir, api.DefaultCacheFolder)
	env.LogsDir = filepath.Join(env.HomeDir, api.DefaultLogsFolder)

	if _, err := os.Stat(env.HomeDir); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to check home directory: %w", err)
		}
		if err := os.MkdirAll(env.HomeDir, 0o755); err != nil {
			return nil, fmt.Errorf("failed to create home directory: %w", err)
		}
		if mode == logx.ModeDaemon {
			env.Notices = append(env.Notices, api.Notice{
				Kind:  api.NoticeSuccess,
				Code:  api.NoticeCodeBootConfigFolderCreated,
				SetAt: time.Now(),
			})
		}
	}

	// 尽早重定向框架与标准库日志，防止启动期日志污染 TUI 终端并隔离 Daemon / TUI 日志文件
	env.redirectFrameworkLogWithLevel(mode, opts.LogLevel)

	if mode == logx.ModeDaemon {
		if _, err := os.Stat(env.SkillsDir); err != nil {
			if !os.IsNotExist(err) {
				env.Close()
				return nil, fmt.Errorf("failed to check skills directory: %w", err)
			}
			if err := os.MkdirAll(env.SkillsDir, 0o755); err != nil {
				env.Close()
				return nil, fmt.Errorf("failed to create default skills directory: %w", err)
			}
			env.Notices = append(env.Notices, api.Notice{
				Kind:  api.NoticeSuccess,
				Code:  api.NoticeCodeBootSkillsFolderCreated,
				SetAt: time.Now(),
			})
		}
		if err := os.MkdirAll(env.StateDir, 0o755); err != nil {
			env.Close()
			return nil, fmt.Errorf("failed to create state directory: %w", err)
		}
		if err := os.MkdirAll(env.CacheDir, 0o755); err != nil {
			env.Close()
			return nil, fmt.Errorf("failed to create cache directory: %w", err)
		}
	}

	return env, nil
}

// Close 安全还原全局日志钩子并关闭已打开的轮转日志文件。
func (e *ProcessEnv) Close() {
	if e == nil {
		return
	}
	if e.restoreLog != nil {
		restore := e.restoreLog
		e.restoreLog = nil
		restore()
	}
	if e.LogManager != nil {
		_ = e.LogManager.Close()
		e.LogManager = nil
	}
}

// redirectFrameworkLog 安装进程级轮转日志管理器，并将 trpc-agent-go、MCP 及标准库日志路由至对应文件。
// 打开失败时自动降级到 io.Discard 并推送告警通知，避免污染终端。
func (e *ProcessEnv) redirectFrameworkLog(mode logx.Mode) {
	e.redirectFrameworkLogWithLevel(mode, "")
}

func (e *ProcessEnv) redirectFrameworkLogWithLevel(mode logx.Mode, level string) {
	logsDir := strings.TrimSpace(e.LogsDir)
	if logsDir == "" && strings.TrimSpace(e.HomeDir) != "" {
		logsDir = filepath.Join(e.HomeDir, api.DefaultLogsFolder)
		e.LogsDir = logsDir
	}
	level = strings.TrimSpace(level)
	if level == "" {
		level = os.Getenv(EnvLogLevel)
	}

	mgr := logx.NewManager(logx.Options{
		LogsDir: logsDir,
		Mode:    mode,
		Level:   level,
	})
	e.LogManager = mgr
	if mgr.OpenErr() != nil {
		e.Notices = append(e.Notices, api.Notice{
			Kind:  api.NoticeWarning,
			Code:  api.NoticeCodeBootLogUnwritable,
			SetAt: time.Now(),
		})
	}

	prevMgr := logx.SetDefault(mgr)
	prevDefault := log.Default
	prevContextDefault := log.ContextDefault
	prevDebugCtx := log.DebugContext
	prevDebugfCtx := log.DebugfContext
	prevInfoCtx := log.InfoContext
	prevInfofCtx := log.InfofContext
	prevWarnCtx := log.WarnContext
	prevWarnfCtx := log.WarnfContext
	prevErrorCtx := log.ErrorContext
	prevErrorfCtx := log.ErrorfContext
	prevFatalCtx := log.FatalContext
	prevFatalfCtx := log.FatalfContext
	prevTracefCtx := log.TracefContext
	prevStdOut := stdlog.Writer()

	routeCtx := func(ctx context.Context) *zap.SugaredLogger {
		if id := resolveAgentIDFromContext(ctx); id != "" {
			return mgr.AgentForFramework(id)
		}
		return mgr.Framework()
	}

	log.Default = mgr.Framework()
	log.ContextDefault = mgr.Framework()
	log.DebugContext = func(ctx context.Context, args ...any) { routeCtx(ctx).Debug(args...) }
	log.DebugfContext = func(ctx context.Context, format string, args ...any) { routeCtx(ctx).Debugf(format, args...) }
	log.InfoContext = func(ctx context.Context, args ...any) { routeCtx(ctx).Info(args...) }
	log.InfofContext = func(ctx context.Context, format string, args ...any) { routeCtx(ctx).Infof(format, args...) }
	log.WarnContext = func(ctx context.Context, args ...any) { routeCtx(ctx).Warn(args...) }
	log.WarnfContext = func(ctx context.Context, format string, args ...any) { routeCtx(ctx).Warnf(format, args...) }
	log.ErrorContext = func(ctx context.Context, args ...any) { routeCtx(ctx).Error(args...) }
	log.ErrorfContext = func(ctx context.Context, format string, args ...any) { routeCtx(ctx).Errorf(format, args...) }
	log.FatalContext = func(ctx context.Context, args ...any) { routeCtx(ctx).Fatal(args...) }
	log.FatalfContext = func(ctx context.Context, format string, args ...any) { routeCtx(ctx).Fatalf(format, args...) }
	log.TracefContext = func(ctx context.Context, format string, args ...any) {
		if !log.IsTraceEnabled() {
			return
		}
		routeCtx(ctx).Debugf("[TRACE] "+format, args...)
	}

	mcp.SetDefaultLogger(mgr.MCP())
	stdlog.SetOutput(mgr.StdLogWriter())

	e.restoreLog = func() {
		logx.SetDefault(prevMgr)
		log.Default = prevDefault
		log.ContextDefault = prevContextDefault
		log.DebugContext = prevDebugCtx
		log.DebugfContext = prevDebugfCtx
		log.InfoContext = prevInfoCtx
		log.InfofContext = prevInfofCtx
		log.WarnContext = prevWarnCtx
		log.WarnfContext = prevWarnfCtx
		log.ErrorContext = prevErrorCtx
		log.ErrorfContext = prevErrorfCtx
		log.FatalContext = prevFatalCtx
		log.FatalfContext = prevFatalfCtx
		log.TracefContext = prevTracefCtx
		stdlog.SetOutput(prevStdOut)
	}
}

func resolveAgentIDFromContext(ctx context.Context) string {
	if id := logx.AgentIDFromContext(ctx); id != "" {
		return id
	}
	if ctx == nil {
		return ""
	}
	if inv, ok := agent.InvocationFromContext(ctx); ok && inv != nil {
		if inv.Session != nil && strings.TrimSpace(inv.Session.AppName) != "" {
			return strings.TrimSpace(inv.Session.AppName)
		}
	}
	return ""
}

// StartObservability 在进程级初始化可观测性服务（每进程至多调用一次），失败时软告警降级。
func StartObservability(obs config.Observability) (observability.Service, []api.Notice) {
	if !obs.Enabled {
		return nil, nil
	}
	ob := observability.New(observability.ServiceType(obs.Service), obs.Public, obs.Secret, obs.Host, obs.Insecure)
	if ob == nil {
		return nil, []api.Notice{{
			Kind:   api.NoticeWarning,
			Code:   api.NoticeCodeObsUnsupported,
			Params: map[string]string{"service": obs.Service},
			SetAt:  time.Now(),
		}}
	}
	if err := ob.Start(); err != nil {
		return nil, []api.Notice{{
			Kind:   api.NoticeWarning,
			Code:   api.NoticeCodeObsStartFailed,
			Params: map[string]string{"err": err.Error()},
			SetAt:  time.Now(),
		}}
	}
	return ob, []api.Notice{{
		Kind:  api.NoticeSuccess,
		Code:  api.NoticeCodeObsEnabled,
		SetAt: time.Now(),
	}}
}
