package engine

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	m "HyperBot/service/engine/memory"
	s "HyperBot/service/engine/session"
	"HyperBot/service/engine/taskrun"
	"HyperBot/service/engine/tools/functions"
	"HyperBot/service/engine/tools/toolsets"
	"HyperBot/service/engine/tools/toolsets/localexec"

	ag "trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/summary"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	sessionDBFileName = "session.db"
	memoryDBFileName  = "memory.db"
)

//go:embed prompt/*
var fs embed.FS

type summaryFunc func(string)

func (f summaryFunc) AppendSummary(text string) { f(text) }

// summarizerResolver 返回按当前会话作用域构造摘要器的函数。
func (r *runtimeState) summarizerResolver() func(context.Context, *session.Session) (summary.SessionSummarizer, error) {
	return func(_ context.Context, sess *session.Session) (summary.SessionSummarizer, error) {
		var scope EventScope
		if sess != nil {
			scope.UserID = sess.UserID
			scope.SessionID = sess.ID
		}
		sink := summaryFunc(func(text string) {
			r.sink.emitTyped(scope, RecSummary, text)
		})
		return s.NewSummarizer(r.config.Load().Model, sink), nil
	}
}

// buildSessionService 构建按 DataDir 隔离的 SQLite 会话服务，失败时降级为内存服务并返回告警通知。
// 会话与记忆同归口到 Agent 自己的数据目录，不再往业务工作目录写 .hyperbot/；并统一包裹
// workspaceSessionService，确保所有新创建会话在 CreateSession 时原子带上 hyperbot:workspace 标签。
func (r *runtimeState) buildSessionService() (session.Service, []Notice) {
	svc, notices := r.buildRawSessionService()
	return wrapWorkspaceSessionService(svc, r.workspace), notices
}

func (r *runtimeState) buildRawSessionService() (session.Service, []Notice) {
	summarizer := summary.NewDynamicSummarizer(r.summarizerResolver())
	if strings.TrimSpace(r.dataDir) == "" {
		return s.NewMemorySessionService(summarizer), nil
	}

	dbPath := filepath.Join(r.dataDir, sessionDBFileName)
	svc, err := s.NewSQLiteSessionService(dbPath, summarizer)
	if err == nil {
		return svc, nil
	}

	// 用 os.Stat 判断目录缺失，避免依赖 sqlite3 驱动的错误映射
	if _, statErr := os.Stat(filepath.Dir(dbPath)); os.IsNotExist(statErr) {
		if mkErr := os.MkdirAll(filepath.Dir(dbPath), os.ModePerm); mkErr != nil {
			return s.NewMemorySessionService(summarizer), []Notice{{
				Kind:   NoticeWarning,
				Code:   NoticeCodeSessionDBDirFailed,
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
		Code:   NoticeCodeSessionServiceFailed,
		Params: map[string]string{"err": err.Error()},
		SetAt:  time.Now(),
	}}
}

// buildMemoryService 初始化按 DataDir 隔离的 SQLite 记忆服务。
func (r *runtimeState) buildMemoryService() error {
	if strings.TrimSpace(r.dataDir) == "" {
		return fmt.Errorf("failed to initialize sqlite memory service: dataDir is required")
	}
	if err := os.MkdirAll(r.dataDir, 0o755); err != nil {
		return fmt.Errorf("failed to create memory data directory: %w", err)
	}
	memoryService, err := m.NewSQLiteMemoryService(filepath.Join(r.dataDir, memoryDBFileName))
	if err != nil {
		return fmt.Errorf("failed to initialize sqlite memory service: %w", err)
	}
	r.memoryService = memoryService
	return nil
}

// buildBuiltinAssets 装配主 agent 与 Worker 共用的内置工具；按各自工作目录与输出目录隔离。
func (r *runtimeState) buildBuiltinAssets() {
	var tools []tool.Tool
	var sets []tool.ToolSet

	sets = append(sets, localexec.LocalExecWithOptions(r.workspace, r.outputDir))
	// Worker 使用独立实例：两边 command_* 的作业表互不可见
	workerSets := []tool.ToolSet{localexec.LocalExecWithOptions(r.workspace, r.outputDir)}

	fileopsTools := functions.GetFileOperationsToolsInDir(r.workspace)
	fileSystemTools := functions.GetFileSystemToolsInDir(r.workspace)
	tools = append(tools, fileopsTools...)
	tools = append(tools, fileSystemTools...)

	r.builtinTools = tools
	r.builtinToolsets = sets
	r.workerToolsets = workerSets
}

// mustReadPrompt 读取编译期嵌入的提示词，路径或大小写错误属于构建错误直接 panic。
func mustReadPrompt(name string) string {
	b, err := fs.ReadFile(name)
	if err != nil {
		panic(fmt.Sprintf("read embedded prompt %s: %v", name, err))
	}
	return string(b)
}

// buildSystemPrompt 把 Gateway 注入的 AgentPrompt（人设/规范/宿主语境）拼在引擎内置运行时协议之前。
// 人设在最前确立基调，协议段与代码守卫同源演进，不暴露给用户覆盖。
func (r *runtimeState) buildSystemPrompt() {
	p := r.applyPromptPlaceholders(mustReadPrompt("prompt/runtime_protocol.md"))
	if extra := strings.TrimSpace(r.agentPrompt); extra != "" {
		p = extra + "\n\n" + p
	}
	r.systemPrompt = p
}

// buildWorkerPrompt 加载并渲染 Worker 的系统提示词；若 Gateway 注入了 WORKER.md，则原样追加在内置角色段之后。
func (r *runtimeState) buildWorkerPrompt() {
	p := r.applyPromptPlaceholders(mustReadPrompt("prompt/workerprompt.md"))
	if extra := strings.TrimSpace(r.workerExtraPrompt); extra != "" {
		p = p + "\n\n" + extra
	}
	r.workerPrompt = p
}

// applyPromptPlaceholders 替换提示词模板中的运行时环境占位符。
func (r *runtimeState) applyPromptPlaceholders(prompt string) string {
	// 主/Worker 共用的执行环境块先展开，其内部占位符由下方统一替换
	env := mustReadPrompt("prompt/environment.md")
	prompt = strings.ReplaceAll(prompt, "{{ENVIRONMENT}}", strings.TrimRight(env, "\n"))

	prompt = strings.ReplaceAll(prompt, "{{NAME}}", r.displayName())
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

	prompt = strings.ReplaceAll(prompt, "{{OUTPUTDIR}}", r.outputDir)

	prompt = strings.ReplaceAll(prompt, "{{TODO_PROMPT}}", functions.GetTodoToolPrompt())

	return prompt
}

// newRunner 创建常驻 Runner 骨架与后台 taskrun.Manager（必须在首次 applyModel 前调用，主 Agent 依赖 tasks.Tools）。
// 通过 AgentFactory 每次按需读取原子指针 mainAgent/worker，既解开 Runner->tasks->mainAgent 构造顺序，
// 也支撑运行期 UpdateModel 仅热替换 LLMAgent 而不重建 Runner/MCP/SQLite。
func (r *runtimeState) newRunner() error {
	Runner := runner.NewRunnerWithAgentFactory(
		r.agentID,
		r.agentID,
		func(ctx context.Context, ro ag.RunOptions) (ag.Agent, error) {
			agInst := r.mainAgent.Load()
			if agInst == nil {
				return nil, errors.New("main agent is not initialized")
			}
			return agInst, nil
		},
		runner.WithAgentFactory(workerAgentName, func(ctx context.Context, ro ag.RunOptions) (ag.Agent, error) {
			agInst := r.worker.Load()
			if agInst == nil {
				return nil, errors.New("worker is not initialized")
			}
			return agInst, nil
		}),
		runner.WithSessionService(r.sessionService),
		runner.WithMemoryService(r.memoryService),
		runner.WithPlugins(&steerPullPlugin{onBoundary: r.pullAndEnqueueSteer}),
	)
	mr, ok := Runner.(runner.ManagedRunner)
	if !ok {
		return errors.New("runner does not implement ManagedRunner (framework contract regression)")
	}
	r.agentRunner = mr

	// 必须在 runner 初始化之后创建，Manager 内部持有该 runner；
	// 注入 agentID 上下文以便后台 Worker 的框架日志自动分流至对应 Agent 日志文件。
	tasks, err := taskrun.NewWithContext(r.agentContext(context.Background()), Runner, workerAgentName, r.sessionService)
	if err != nil {
		return fmt.Errorf("failed to initialize task run manager: %w", err)
	}
	r.tasks = tasks
	return nil
}

func (r *runtimeState) loadMCPFromConfig() []tool.ToolSet {
	cfg := r.config.Load()
	if cfg == nil {
		return nil
	}
	latestmcps := []tool.ToolSet{}
	idx := 0
	if len(cfg.HttpMcp) != 0 {
		for _, mcpConfig := range cfg.HttpMcp {
			if mcpConfig.Enabled {
				if mcpConfig.Name == "" { // 缺省名称按序号补全，避免工具前缀冲突
					mcpConfig.Name = fmt.Sprintf("mcp_%d", idx)
				}
				latestmcps = append(latestmcps, toolsets.HttpMCP(mcpConfig))
				idx++
			}
		}
	}
	if len(cfg.StdinMcp) != 0 {
		for _, stdinMcpConfig := range cfg.StdinMcp {
			if stdinMcpConfig.Enabled {
				if stdinMcpConfig.Name == "" {
					stdinMcpConfig.Name = fmt.Sprintf("mcp_%d", idx)
				}
				latestmcps = append(latestmcps, toolsets.StdinMCP(stdinMcpConfig))
				idx++
			}
		}
	}
	return latestmcps
}

// loadSkills 按优先级顺序叠加多个技能目录（先出现者覆盖同名），并更新技能列表。
func (r *runtimeState) loadSkills() {
	var validDirs []string
	for _, dir := range r.skillDirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		// 不存在的目录直接跳过，避免把无效路径带进 Roots() 的技能路径提示
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			validDirs = append(validDirs, dir)
		}
	}
	var repo skill.Repository
	if len(validDirs) > 0 {
		if fsRepo, err := skill.NewFSRepository(validDirs...); err == nil {
			repo = fsRepo
		}
	}
	r.skillRepo = repo
	r.publishSkillItems(repo)
}

// publishSkillItems 提取技能摘要并存入运行时缓存。
func (r *runtimeState) publishSkillItems(repo skill.Repository) {
	if repo == nil {
		r.skillItems = nil
		return
	}
	summaries := repo.Summaries()
	items := make([]SkillItem, 0, len(summaries))
	for _, s := range summaries {
		items = append(items, SkillItem{
			Cmd:  s.Name,
			Desc: strings.ReplaceAll(s.Description, "\n", " "),
		})
	}
	r.skillItems = items
}
