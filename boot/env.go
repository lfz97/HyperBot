package boot

import (
	"fmt"
	"io"
	stdlog "log"
	"os"
	"path/filepath"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/observability"
	"HyperBot/service/gateway"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"trpc.group/trpc-go/trpc-agent-go/log"
	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

// ProcessEnv 保存进程级启动目录、日志句柄与非致命启动提示。
type ProcessEnv struct {
	CWD        string
	ExeDir     string
	ConfigDir  string
	ConfigPath string
	SkillsDir  string
	OutputDir  string
	LogFile    *os.File
	Notices    []engine.Notice
}

// PrepareProcessEnv 初始化可执行文件旁边的配置目录、技能目录并重定向进程全局日志。
// 不会自动写入 gateway.json，缺省配置由上层 Gateway 引导创建。
func PrepareProcessEnv() (*ProcessEnv, error) {
	env := &ProcessEnv{}

	exePath, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("failed to get executable directory: %w", err)
	}
	env.ExeDir = filepath.Dir(exePath)

	// Getwd 失败时回退到 ExeDir，保证 CWD 非空
	env.CWD, err = os.Getwd()
	if err != nil {
		env.CWD = env.ExeDir
	}

	env.ConfigDir = filepath.Join(env.ExeDir, gateway.DefaultConfigFolder)
	if _, err := os.Stat(env.ConfigDir); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to check config directory: %w", err)
		}
		if err := os.MkdirAll(env.ConfigDir, os.ModePerm); err != nil {
			return nil, fmt.Errorf("failed to create default config directory: %w", err)
		}
		env.Notices = append(env.Notices, engine.Notice{
			Kind:  engine.NoticeSuccess,
			Code:  api.NoticeCodeBootConfigFolderCreated,
			SetAt: time.Now(),
		})
	}

	// 尽早重定向框架与标准库日志，防止启动期日志污染 TUI 终端
	env.redirectFrameworkLog()

	env.SkillsDir = filepath.Join(env.ConfigDir, gateway.DefaultSkillsFolder)
	if _, err := os.Stat(env.SkillsDir); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to check skills directory: %w", err)
		}
		if err := os.MkdirAll(env.SkillsDir, os.ModePerm); err != nil {
			return nil, fmt.Errorf("failed to create default skills directory: %w", err)
		}
		env.Notices = append(env.Notices, engine.Notice{
			Kind:  engine.NoticeSuccess,
			Code:  api.NoticeCodeBootSkillsFolderCreated,
			SetAt: time.Now(),
		})
	}

	env.ConfigPath = filepath.Join(env.ConfigDir, gateway.DefaultConfigFile)
	env.OutputDir = filepath.Join(env.ExeDir, gateway.DefaultOutputFolder)
	return env, nil
}

// Close 安全关闭日志文件句柄。
func (e *ProcessEnv) Close() {
	if e == nil || e.LogFile == nil {
		return
	}
	_ = e.LogFile.Close()
	e.LogFile = nil
}

// redirectFrameworkLog 将框架、MCP 及标准库日志重定向至日志文件，打开失败时丢弃以避免污染 TUI。
func (e *ProcessEnv) redirectFrameworkLog() {
	logPath := filepath.Join(e.ConfigDir, gateway.DefaultLogFile)
	sink := zapcore.AddSync(io.Discard)
	if logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644); err == nil {
		e.LogFile = logFile
		sink = zapcore.AddSync(logFile)
	} else {
		e.Notices = append(e.Notices, engine.Notice{
			Kind:  engine.NoticeWarning,
			Code:  api.NoticeCodeBootLogUnwritable,
			SetAt: time.Now(),
		})
	}
	encoderCfg := zapcore.EncoderConfig{
		TimeKey:        "ts",
		LevelKey:       "lvl",
		NameKey:        "name",
		CallerKey:      "caller",
		MessageKey:     "message",
		StacktraceKey:  "stacktrace",
		LineEnding:     zapcore.DefaultLineEnding,
		EncodeLevel:    zapcore.CapitalLevelEncoder,
		EncodeTime:     zapcore.RFC3339TimeEncoder,
		EncodeDuration: zapcore.SecondsDurationEncoder,
		EncodeCaller:   zapcore.ShortCallerEncoder,
	}
	core := zapcore.NewCore(
		zapcore.NewConsoleEncoder(encoderCfg),
		sink,
		zapcore.DebugLevel,
	)
	fileLogger := zap.New(core, zap.AddCaller(), zap.AddCallerSkip(1)).Sugar()
	log.Default = fileLogger
	log.ContextDefault = fileLogger

	mcp.SetDefaultLogger(fileLogger)

	stdlog.SetOutput(sink)
}

// StartObservability 在进程级初始化可观测性服务（每进程至多调用一次），失败时软告警降级。
func StartObservability(obs config.Observability) (observability.ObserverService, []engine.Notice) {
	if !obs.Enabled {
		return nil, nil
	}
	ob := observability.NewObservabilityService(observability.ServiceType(obs.Service), obs.Public, obs.Secret, obs.Host, obs.Insecure)
	if ob == nil {
		return nil, []engine.Notice{{
			Kind:   engine.NoticeWarning,
			Code:   api.NoticeCodeObsUnsupported,
			Params: map[string]string{"service": obs.Service},
			SetAt:  time.Now(),
		}}
	}
	if err := ob.Start(); err != nil {
		return nil, []engine.Notice{{
			Kind:   engine.NoticeWarning,
			Code:   api.NoticeCodeObsStartFailed,
			Params: map[string]string{"err": err.Error()},
			SetAt:  time.Now(),
		}}
	}
	return ob, []engine.Notice{{
		Kind:  engine.NoticeSuccess,
		Code:  api.NoticeCodeObsEnabled,
		SetAt: time.Now(),
	}}
}
