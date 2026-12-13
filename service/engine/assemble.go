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
func (r *runtimeState) assembleConfig() error {
	cfg, err := config.LoadConfig(r.hyperBotConfigPath)
	if err != nil {
		return fmt.Errorf("failed to load config file: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	r.config.replace(cfg)
	return nil
}

type summaryFunc func(string)

func (f summaryFunc) AppendSummary(text string) { f(text) }

// summarizerResolver 返回按当前配置快照构造摘要器的函数，支持热重载后生效。
func (r *runtimeState) summarizerResolver() func(context.Context, *session.Session) (summary.SessionSummarizer, error) {
	return func(_ context.Context, sess *session.Session) (summary.SessionSummarizer, error) {
		sid := ""
		if sess != nil {
			sid = sess.ID
		}
		sink := summaryFunc(func(text string) {
			r.sink.emitTyped(sid, RecSummary, text)
		})
		return s.NewSummarizer(r.config.snapshot().Model, sink), nil
	}
}

// buildSessionService 构建按 CWD 隔离的 SQLite 会话服务，初始化失败时降级为内存服务并返回告警通知。
func (r *runtimeState) buildSessionService() (session.Service, []Notice) {
	dbPath := filepath.Join(r.cwd, HyperBotConfigFolder, sessionDBFileName)
	summarizer := summary.NewDynamicSummarizer(r.summarizerResolver())

	svc, err := s.NewSQLiteSessionService(dbPath, summarizer)
	if err == nil {
		return svc, nil
	}

	// 用 os.Stat 判断目录缺失，避免依赖 sqlite3 驱动的错误映射
	if _, statErr := os.Stat(filepath.Dir(dbPath)); os.IsNotExist(statErr) {
		if mkErr := os.MkdirAll(filepath.Dir(dbPath), os.ModePerm); mkErr != nil {
			return s.NewMemorySessionService(summarizer), []Notice{{
				Kind:   NoticeWarning,
				Code:   "session_db_dir_failed",
				Params: map[string]string{"err": mkErr.Error()},
				SetAt:  time.Now(),
			}}
		}
		svc, err = s.NewSQLiteSessionService(dbPath, summarizer)
		if err == nil {
			return svc, nil
		}
	}

	return s.NewMemorySessionService(summarizer), []Notice{{
		Kind:   NoticeWarning,
		Code:   "session_service_failed",
		Params: map[string]string{"err": err.Error()},
		SetAt:  time.Now(),
	}}
}

// buildMemoryService 初始化 SQLite 记忆服务。
func (r *runtimeState) buildMemoryService() error {
	memoryService, err := m.NewSQLiteMemoryService(filepath.Join(r.configFolderPath, memoryDBFileName))
	if err != nil {
		return fmt.Errorf("failed to initialize sqlite memory service: %w", err)
	}
	r.memoryService = memoryService
	return nil
}

// buildBuiltinAssets 装配主 agent 与 Worker 共用的内置工具；localexec 各自持有独立作业表。
func (r *runtimeState) buildBuiltinAssets() error {
	var tools []tool.Tool
	var sets []tool.ToolSet

	sets = append(sets, localexec.LocalExec())
	// Worker 使用独立实例：两边 command_* 的作业表互不可见
	workerSets := []tool.ToolSet{localexec.LocalExec()}

	fileopsTools := functionTools.GetFileOperationsTools()
	fileSystemTools := functionTools.GetFileSystemTools()
	tools = append(tools, fileopsTools...)
	tools = append(tools, fileSystemTools...)

	r.builtinTools = tools
	r.builtinToolsets = sets
	r.workerToolsets = workerSets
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
func (r *runtimeState) buildSystemPrompt() {
	r.systemPrompt = r.applyPromptPlaceholders(mustReadPrompt("prompt/systemprompt.md"))
}

// buildWorkerPrompt 加载并渲染 Worker 的系统提示词。
func (r *runtimeState) buildWorkerPrompt() {
	r.workerPrompt = r.applyPromptPlaceholders(mustReadPrompt("prompt/workerprompt.md"))
}

// applyPromptPlaceholders 替换提示词模板中的运行时环境占位符。
func (r *runtimeState) applyPromptPlaceholders(prompt string) string {
	// 主/Worker 共用的执行环境块先展开，其内部占位符由下方统一替换
	env := mustReadPrompt("prompt/environment.md")
	prompt = strings.ReplaceAll(prompt, "{{ENVIRONMENT}}", strings.TrimRight(env, "\n"))

	prompt = strings.ReplaceAll(prompt, "{{NAME}}", r.agentName)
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

	prompt = strings.ReplaceAll(prompt, "{{CONFIGPATH}}", r.configFolderPath)
	prompt = strings.ReplaceAll(prompt, "{{HyperBotConfig}}", HyperBotConfig)
	prompt = strings.ReplaceAll(prompt, "{{SkillsFolder}}", SkillsFolder)
	prompt = strings.ReplaceAll(prompt, "{{HyperBotLogFile}}", HyperBotLogFile)
	// 锚定 ExeDir，与工具输出落盘目录保持一致
	outputPath := filepath.Join(r.exeDir, outputDir)
	prompt = strings.ReplaceAll(prompt, "{{OUTPUTDIR}}", outputPath)

	prompt = strings.ReplaceAll(prompt, "{{TODO_PROMPT}}", functionTools.GetTodoToolPrompt())

	return prompt
}
