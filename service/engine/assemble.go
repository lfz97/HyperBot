package engine

import (
	"HyperBot/service/engine/config"
	m "HyperBot/service/engine/memory"
	s "HyperBot/service/engine/session"
	functionTools "HyperBot/service/engine/tools/functions"
	"HyperBot/service/engine/tools/toolsets/localexec"
	"context"
	"embed"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

//go:embed prompt/*
var fs embed.FS

// assembleConfig 加载并校验配置文件到引擎。
func (e *Engine) assembleConfig() error {
	cfg, err := config.LoadConfig(e.HyperBotConfigPath)
	if err != nil {
		return fmt.Errorf("failed to load config file: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	e.config.replace(cfg)
	return nil
}

// summarizerResolver 返回按当前配置快照构造摘要器的函数，支持热重载后生效。
func (e *Engine) summarizerResolver() func(context.Context, *session.Session) (summary.SessionSummarizer, error) {
	return func(context.Context, *session.Session) (summary.SessionSummarizer, error) {
		return s.NewSummarizer(e.config.snapshot().Model, e), nil
	}
}

// buildSessionService 构建按 CWD 隔离的 SQLite 会话服务，初始化失败时降级为内存服务。
func (e *Engine) buildSessionService() session.Service {
	dbPath := filepath.Join(e.CWD, HyperBotConfigFolder, sessionDBFileName)
	summarizer := summary.NewDynamicSummarizer(e.summarizerResolver())

	svc, err := s.NewSQLiteSessionService(dbPath, summarizer)
	if err == nil {
		return svc
	}

	// 用 os.Stat 判断目录缺失，避免依赖 sqlite3 驱动的错误映射
	if _, statErr := os.Stat(filepath.Dir(dbPath)); os.IsNotExist(statErr) {
		if mkErr := os.MkdirAll(filepath.Dir(dbPath), os.ModePerm); mkErr != nil {
			e.setNotice(NoticeWarning, fmt.Sprintf(
				"sqlite session db directory create failed (%v), fallback to in-memory session service", mkErr))
			return s.NewMemorySessionService(summarizer)
		}
		svc, err = s.NewSQLiteSessionService(dbPath, summarizer)
		if err == nil {
			return svc
		}
	}

	e.setNotice(NoticeWarning, fmt.Sprintf(
		"sqlite session service failed (%v), fallback to in-memory session service", err))
	return s.NewMemorySessionService(summarizer)
}

// buildMemoryService 初始化 SQLite 记忆服务。
func (e *Engine) buildMemoryService() error {
	memoryService, err := m.NewSQLiteMemoryService(filepath.Join(e.ConfigFolderPath, memoryDBFileName))
	if err != nil {
		return fmt.Errorf("failed to initialize sqlite memory service: %w", err)
	}
	e.SqliteMemoryService = memoryService
	return nil
}

// buildBuiltinAssets 装配主 agent 与 Worker 共用的内置工具；localexec 各自持有独立作业表。
func (e *Engine) buildBuiltinAssets() error {
	var tools []tool.Tool
	var sets []tool.ToolSet

	sets = append(sets, localexec.LocalExec())
	// Worker 使用独立实例：两边 command_* 的作业表互不可见
	workerSets := []tool.ToolSet{localexec.LocalExec()}

	fileopsTools := functionTools.GetFileOperationsTools()
	fileSystemTools := functionTools.GetFileSystemTools()
	tools = append(tools, fileopsTools...)
	tools = append(tools, fileSystemTools...)

	e.builtinTools = tools
	e.builtinToolsets = sets
	e.workerToolsets = workerSets
	return nil
}

// mustReadPrompt 读取编译期嵌入的提示词，路径或大小写错误属于构建错误直接 panic。
func mustReadPrompt(name string) string {
	b, err := fs.ReadFile(name)
	if err != nil {
		panic(fmt.Sprintf("read embedded prompt %s: %v", name, err))
	}
	return string(b)
}

// buildSystemPrompt 加载并渲染主 agent 的系统提示词。
func (e *Engine) buildSystemPrompt() {
	e.Systemprompt = e.applyPromptPlaceholders(mustReadPrompt("prompt/systemprompt.md"))
}

// buildWorkerPrompt 加载并渲染 Worker 的系统提示词。
func (e *Engine) buildWorkerPrompt() {
	e.WorkerPrompt = e.applyPromptPlaceholders(mustReadPrompt("prompt/workerprompt.md"))
}

// applyPromptPlaceholders 替换提示词模板中的运行时环境占位符。
func (e *Engine) applyPromptPlaceholders(prompt string) string {
	// 主/Worker 共用的执行环境块先展开，其内部占位符由下方统一替换
	env := mustReadPrompt("prompt/environment.md")
	prompt = strings.ReplaceAll(prompt, "{{ENVIRONMENT}}", strings.TrimRight(env, "\n"))

	prompt = strings.ReplaceAll(prompt, "{{NAME}}", e.Agentname)
	// {{DATE}} 与 {{CWD}} 由 BeforeModel 状态栏动态注入，此处不静态替换
	zone, _ := time.Now().Zone()
	prompt = strings.ReplaceAll(prompt, "{{TIMEZONE}}", fmt.Sprintf("%s (%s)", time.Now().Location().String(), zone))

	prompt = strings.ReplaceAll(prompt, "{{OSTYPE}}", runtime.GOOS)

	prompt = strings.ReplaceAll(prompt, "{{AARCH}}", runtime.GOARCH)

	homeDir, _ := os.UserHomeDir()
	prompt = strings.ReplaceAll(prompt, "{{HOME}}", homeDir)

	prompt = strings.ReplaceAll(prompt, "{{TMPDIR}}", os.TempDir())

	username := ""
	if u, err := user.Current(); err == nil && u != nil {
		username = u.Username
	}
	prompt = strings.ReplaceAll(prompt, "{{CURRENTUSER}}", username)

	hostName, _ := os.Hostname()
	prompt = strings.ReplaceAll(prompt, "{{HOSTNAME}}", hostName)

	prompt = strings.ReplaceAll(prompt, "{{CONFIGPATH}}", e.ConfigFolderPath)

	prompt = strings.ReplaceAll(prompt, "{{HyperBotConfig}}", HyperBotConfig)
	prompt = strings.ReplaceAll(prompt, "{{SkillsFolder}}", SkillsFolder)
	prompt = strings.ReplaceAll(prompt, "{{HyperBotLogFile}}", HyperBotLogFile)
	// 锚定 ExeDir，与工具输出落盘目录保持一致
	outputPath := filepath.Join(e.ExeDir, outputDir)
	prompt = strings.ReplaceAll(prompt, "{{OUTPUTDIR}}", outputPath)

	prompt = strings.ReplaceAll(prompt, "{{TODO_PROMPT}}", functionTools.GetTodoToolPrompt())

	return prompt
}
