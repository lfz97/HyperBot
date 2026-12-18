package engine

import (
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/toolsets"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"HyperBot/service/engine/taskrun"
	ag "trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type configStore struct {
	mu      sync.RWMutex
	current *config.Config
}

func (s *configStore) replace(c *config.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = c
}

// snapshot 返回当前配置；replace 发布后的配置不得原地修改。
func (s *configStore) snapshot() *config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current
}

// Engine 编排纯 Agent 运行时、多会话并发执行登记与回调出口；启动后配置只读、零配置 I/O、零 UI 投影状态。
type Engine struct {
	runtime *runtimeState
	runs    *runRegistry
	ready   atomic.Bool

	shutdownOnce sync.Once
}

// SetSink 注册接收记录、快照与运行期通知的上层回调（nil 表示摘除）。
func (e *Engine) SetSink(s EngineSink) {
	e.runtime.sink.set(s)
}

// SkillItems 返回当前已加载技能命令的拷贝。
func (e *Engine) SkillItems() []SkillItem {
	if !e.ready.Load() || len(e.runtime.skillItems) == 0 {
		return nil
	}
	return append([]SkillItem(nil), e.runtime.skillItems...)
}

// StartupInfo 返回当前运行时能力摘要的原始数据。
func (e *Engine) StartupInfo() RuntimeInfo {
	if !e.ready.Load() {
		return RuntimeInfo{}
	}
	return e.runtime.runtimeInfo()
}

// runtimeState 拥有配置快照、常驻基础设施与可热替换的模型层（mainAgent/worker 与 config.Model）。
// SQLite/localexec/MCP/Runner/skills/prompt 在 Start 一次性装配后只读；模型变更经 applyModel 纯内存热换。
type runtimeState struct {
	config      configStore
	modelMu     sync.Mutex // 串行化运行期 UpdateModel，避免并发替换错序
	agentID     string
	agentName   string
	workspace   string
	dataDir     string
	skillDirs         []string
	outputDir         string
	agentPrompt       string
	workerExtraPrompt string
	hostTools         []tool.Tool

	skillRepo       skill.Repository
	builtinSkills   skill.Repository
	agentRunner     *Agentrunner
	mainAgent       atomic.Pointer[llmagent.LLMAgent]
	worker          atomic.Pointer[llmagent.LLMAgent]
	sessionService  session.Service
	memoryService   memory.Service
	systemPrompt    string
	workerPrompt    string
	mcpToolsets     []tool.ToolSet
	builtinTools    []tool.Tool
	builtinToolsets []tool.ToolSet
	workerToolsets  []tool.ToolSet // Worker 独立 localexec 实例，命令作业表与主 agent 隔离
	tasks           *taskrun.Manager
	sink            *sinkHolder
	viewSteer       viewSteer
	skillItems      []SkillItem
}

// displayName 返回展示名（仅用于提示词自称与描述），与存储主键 agentID 解耦。
func (r *runtimeState) displayName() string {
	return r.agentName
}

// mainSkillRepo 叠加用户技能与构造期注入的内置技能（同名由用户技能覆盖）。
func (r *runtimeState) mainSkillRepo() skill.Repository {
	return newCompositeSkillRepo(r.skillRepo, r.builtinSkills)
}

// Agentrunner 持有底层 ManagedRunner 实例。
type Agentrunner struct {
	Runner runner.ManagedRunner // 需支持按 requestID 取消与状态查询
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
	r.agentRunner = &Agentrunner{Runner: mr}

	// 必须在 runner 初始化之后创建，Manager 内部持有该 runner
	tasks, err := taskrun.New(Runner, workerAgentName, r.sessionService)
	if err != nil {
		return fmt.Errorf("failed to initialize task run manager: %w", err)
	}
	r.tasks = tasks
	return nil
}

func (r *runtimeState) loadMCPFromConfig() []tool.ToolSet {
	cfg := r.config.snapshot()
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
	var repos []skill.Repository
	for _, dir := range r.skillDirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		// 不存在的目录直接跳过，避免把无效路径带进 Roots() 的技能路径提示
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			continue
		}
		if repo, err := skill.NewFSRepository(dir); err == nil && repo != nil {
			repos = append(repos, repo)
		}
	}
	repo := newCompositeSkillRepo(repos...)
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
