package engine

import (
	"HyperBot/service/engine/config"
	"fmt"
	"io"
	stdlog "log"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"trpc.group/trpc-go/trpc-agent-go/log"
	mcp "trpc.group/trpc-go/trpc-mcp-go"
)

const (
	HyperBotConfigFolder string = ".hyperbot"
	HyperBotConfig       string = "hyperbot.yaml"
	SkillsFolder         string = "skills"
	HyperBotLogFile      string = "hyperbot.log"
	memoryDBFileName     string = "memory.db"
	sessionDBFileName    string = "session.db"
	outputDir            string = "output"
)

// bootNotice 记录启动检查期间收集的非致命提示。
type bootNotice struct {
	Kind string
	Text string
}

// BootEnv 保存启动环境检查产出的路径、日志句柄与提示。
type BootEnv struct {
	CWD                string
	ExeDir             string // 资产根目录（锚定可执行文件所在目录）
	ConfigFolderPath   string
	HyperBotConfigPath string
	SkillFolderPath    string
	LogFile            *os.File
	ConfigCreated      bool // true 表示本次新建了默认配置，需进入首次配置流程

	Notices []bootNotice
}

// Check 检查并初始化配置目录、日志重定向与默认配置文件。
func Check() (*BootEnv, error) {
	env := &BootEnv{}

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

	env.ConfigFolderPath = filepath.Join(env.ExeDir, HyperBotConfigFolder)
	if _, err := os.Stat(env.ConfigFolderPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to check config directory: %w", err)
		}
		if err := os.MkdirAll(env.ConfigFolderPath, os.ModePerm); err != nil {
			return nil, fmt.Errorf("failed to create default config directory: %w", err)
		}
		env.Notices = append(env.Notices, bootNotice{NoticeSuccess, "config folder not found, created default"})
	}

	// 尽早重定向框架与标准库日志，防止启动期日志污染 TUI 终端
	env.redirectFrameworkLog()

	env.SkillFolderPath = filepath.Join(env.ConfigFolderPath, SkillsFolder)
	if _, err := os.Stat(env.SkillFolderPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to check skills directory: %w", err)
		}
		if err := os.MkdirAll(env.SkillFolderPath, os.ModePerm); err != nil {
			return nil, fmt.Errorf("failed to create default skills directory: %w", err)
		}
		env.Notices = append(env.Notices, bootNotice{NoticeSuccess, "skills folder not found, created default"})
	}

	env.HyperBotConfigPath = filepath.Join(env.ConfigFolderPath, HyperBotConfig)
	if _, err := os.Stat(env.HyperBotConfigPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("failed to check config file: %w", err)
		}
		fd, err := os.OpenFile(env.HyperBotConfigPath, os.O_RDWR|os.O_CREATE, 0600)
		if err != nil {
			return nil, fmt.Errorf("failed to create default config file: %w", err)
		}
		defer fd.Close()
		cfg := strings.ReplaceAll(config.Template, "{USERID}", uuid.New().String())
		if _, err := fd.WriteString(cfg); err != nil {
			return nil, fmt.Errorf("failed to write default config file: %w", err)
		}
		env.ConfigCreated = true
		return env, nil
	}

	return env, nil
}

// redirectFrameworkLog 将框架、MCP 及标准库日志重定向至日志文件，打开失败时丢弃以避免污染 TUI。
func (env *BootEnv) redirectFrameworkLog() {
	logPath := filepath.Join(env.ConfigFolderPath, HyperBotLogFile)
	sink := zapcore.AddSync(io.Discard)
	if logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644); err == nil {
		env.LogFile = logFile
		sink = zapcore.AddSync(logFile)
	} else {
		env.Notices = append(env.Notices, bootNotice{NoticeWarning, "log file not writable, framework logs discarded"})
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
