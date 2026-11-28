package engine

// assemble 引擎资产装配：Config、系统提示词、会话/记忆服务、内置工具、技能仓库。
// 与 bootstrap 的检查分工：Check 只做路径存在性检查与默认文件落盘；
// 这里在 absorb（路径已拷入引擎字段）之后由引擎创建真正的运行时对象。

import (
	"HyperBot/service/engine/config"
	m "HyperBot/service/engine/memory"
	s "HyperBot/service/engine/session"
	functionTools "HyperBot/service/engine/tools/functiontools"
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

// assembleConfig 加载配置文件到引擎（⑥）。
func (e *Engine) assembleConfig() error {
	cfg, err := config.LoadConfig(e.HyperBotConfigPath)
	if err != nil {
		return fmt.Errorf("failed to load config file: %w", err)
	}
	e.config.replace(cfg)
	return nil
}

// summarizerResolver 每次摘要判定/生成时按当前配置代际构造摘要器：
// refresh 热重载后无需重建 SessionService 即可切到新一代 config.Model。
func (e *Engine) summarizerResolver() func(context.Context, *session.Session) (summary.SessionSummarizer, error) {
	return func(context.Context, *session.Session) (summary.SessionSummarizer, error) {
		return s.NewSummarizer(e.config.snapshot().Model, e), nil
	}
}

// buildSessionService 构建会话服务：默认 SQLite 持久化（<CWD>/.hyperbot/session.db）。
// 会话按工作目录归属：同 CWD 的多实例共享同一 db（WAL 等参数支撑并发读写），不同 CWD 各自独立。
// 创建失败降级为内存服务（不阻断启动）：目录不存在则建目录重试一次，其余原因直接降级。
// "路径不存在"用 os.Stat 判定而非解析驱动错误：go-sqlite3 的 CantOpen 不保证 errors.Is 到 fs.ErrNotExist。
//
// 摘要器注入动态外壳：模型配置在每次摘要时从 config 现取，
// refresh 热重载后无需重建 SessionService。
func (e *Engine) buildSessionService() session.Service {
	dbPath := filepath.Join(e.CWD, HyperBotConfigFolder, sessionDBFileName)
	summarizer := summary.NewDynamicSummarizer(e.summarizerResolver())

	svc, err := s.NewSQLiteSessionService(dbPath, summarizer)
	if err == nil {
		return svc
	}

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

// buildMemoryService 构建 sqlite 记忆服务（⑨）。
func (e *Engine) buildMemoryService() error {
	memoryService, err := m.NewSQLiteMemoryService(filepath.Join(e.ConfigFolderPath, memoryDBFileName))
	if err != nil {
		return fmt.Errorf("failed to initialize sqlite memory service: %w", err)
	}
	e.SqliteMemoryService = memoryService
	return nil
}

// buildBuiltinAssets 内置 function 工具与工具集（localexec）（⑩）。
// 主 agent 与 Worker 共享这份清单；todo_write / 记忆 / taskrun 调度面是主 agent
// 的专属工具，由 members.go 的装配路径按角色追加，Worker 不持有。
func (e *Engine) buildBuiltinAssets() error {
	var tools []tool.Tool
	var sets []tool.ToolSet

	sets = append(sets, localexec.LocalExec())

	fileopsTools := functionTools.GetFileOperationsTools()
	fileSystemTools := functionTools.GetFileSystemTools()
	tools = append(tools, fileopsTools...)
	tools = append(tools, fileSystemTools...)

	e.builtinTools = tools
	e.builtinToolsets = sets
	return nil
}

// buildSystemPrompt 读取系统提示词模板并替换其中的占位符（⑦）。
func (e *Engine) buildSystemPrompt() {
	systemprompt_b, _ := fs.ReadFile("prompt/systemprompt.md")
	e.Systemprompt = e.applyPromptPlaceholders(string(systemprompt_b))
}

// buildWorkerPrompt 读取 Worker 提示词并替换占位符：环境块与主 agent 同款替换，
// Worker 模板只使用其中的环境/安全/执行段落，不含 todo 与记忆段落。
func (e *Engine) buildWorkerPrompt() {
	workerprompt_b, _ := fs.ReadFile("prompt/workerprompt.md")
	e.WorkerPrompt = e.applyPromptPlaceholders(string(workerprompt_b))
}

// applyPromptPlaceholders 把环境占位符替换进提示词模板（主/Worker 共用同一套替换）。
func (e *Engine) applyPromptPlaceholders(prompt string) string {
	prompt = strings.ReplaceAll(prompt, "{{NAME}}", e.Agentname)
	// {{DATE}}/{{CWD}} 不注入：已由 BeforeModel 状态栏每次调用刷新提供
	zone, _ := time.Now().Zone()
	prompt = strings.ReplaceAll(prompt, "{{TIMEZONE}}", fmt.Sprintf("%s (%s)", time.Now().Location().String(), zone))

	prompt = strings.ReplaceAll(prompt, "{{OSTYPE}}", runtime.GOOS)

	prompt = strings.ReplaceAll(prompt, "{{AARCH}}", runtime.GOARCH)

	homeDir, _ := os.UserHomeDir()
	prompt = strings.ReplaceAll(prompt, "{{HOME}}", homeDir)

	prompt = strings.ReplaceAll(prompt, "{{TMPDIR}}", os.TempDir())

	u, _ := user.Current()
	prompt = strings.ReplaceAll(prompt, "{{CURRENTUSER}}", u.Username)

	hostName, _ := os.Hostname()
	prompt = strings.ReplaceAll(prompt, "{{HOSTNAME}}", hostName)

	prompt = strings.ReplaceAll(prompt, "{{CONFIGPATH}}", e.ConfigFolderPath)

	prompt = strings.ReplaceAll(prompt, "{{HyperBotConfig}}", HyperBotConfig)
	prompt = strings.ReplaceAll(prompt, "{{SkillsFolder}}", SkillsFolder)
	prompt = strings.ReplaceAll(prompt, "{{HyperBotLogFile}}", HyperBotLogFile)
	//输出目录（锚定 ExeDir，与 localexec/tooloutput 的 spill 目录保持一致）
	outputPath := filepath.Join(e.ExeDir, outputDir)
	prompt = strings.ReplaceAll(prompt, "{{OUTPUTDIR}}", outputPath)

	//todo_write 工具使用说明（框架 tool/todo.DefaultToolPrompt，随框架版本走，不在提示词里硬编码）
	prompt = strings.ReplaceAll(prompt, "{{TODO_PROMPT}}", functionTools.GetTodoToolPrompt())

	return prompt
}
