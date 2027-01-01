package engine

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/taskrun"
	"HyperBot/service/engine/tools/toolsets"
	"HyperBot/service/logx"

	goalext "trpc.group/trpc-go/trpc-agent-go/agent/extension/goal"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// turnShutdownTimeout 是 Shutdown 等待在途 run goroutine 退出的上限。
const turnShutdownTimeout = 2 * time.Second

// defaultAgentID 是未注入 AgentID 时的兜底稳定主键。
const defaultAgentID = "main"

// Engine 编排纯 Agent 运行时、多会话并发执行登记与回调出口；启动后配置只读、零配置 I/O、零 UI 投影状态。
type Engine struct {
	runtime  *runtimeState
	runs     *runRegistry
	ready    atomic.Bool
	retryGap time.Duration // 仅用于测试加速失败重试退避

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

// ActiveTaskRuns 返回指定会话当前仍在后台运行的非终态 Worker 摘要列表。
func (e *Engine) ActiveTaskRuns(ctx context.Context, userID, sessionID string) []TaskRunActive {
	if !e.ready.Load() || e.runtime.tasks == nil {
		return nil
	}
	infos := e.runtime.tasks.ActiveRuns(ctx, userID, sessionID)
	if len(infos) == 0 {
		return nil
	}
	out := make([]TaskRunActive, len(infos))
	for i, info := range infos {
		out[i] = TaskRunActive{
			RunID:     info.RunID,
			AgentName: info.AgentName,
			Status:    info.Status,
			Elapsed:   info.Elapsed,
			Task:      info.Task,
		}
	}
	return out
}

// ActiveGoal 返回指定会话当前处于 active 状态的目标摘要；会话不存在或无活动目标时返回空串。
func (e *Engine) ActiveGoal(ctx context.Context, userID, sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, userID, err := e.prepareSessionCall(ctx, userID)
	if err != nil {
		return ""
	}
	sess, err := e.runtime.sessionService.GetSession(ctx, session.Key{
		AppName:   e.runtime.agentID,
		UserID:    userID,
		SessionID: sessionID,
	})
	if err != nil || sess == nil {
		return ""
	}
	g, ok, err := goalext.GetGoal(sess)
	if err != nil || !ok || g == nil || g.Status != goalext.GoalStatusActive {
		return ""
	}
	return strings.TrimSpace(g.Objective)
}

// runtimeState 拥有启动期一次性装配的只读配置快照与运行资产；
// 若通过 WithBorrowedTools 注入外部 ToolPool 句柄，则仅借用不关闭。
type runtimeState struct {
	config            atomic.Pointer[config.Config]
	agentID           string
	agentName         string
	workDir           string
	dataDir           string
	skillDirs         []string
	outputDir         string
	mainExtraPrompt   string
	workerExtraPrompt string
	hostTools         []tool.Tool
	toolFilter        tool.FilterFunc
	toolGuard         ToolGuard
	borrowedTools     toolsets.AgentTools

	skillRepo          skill.Repository
	builtinSkills      skill.Repository
	agentRunner        runner.ManagedRunner
	mainAgent          atomic.Pointer[llmagent.LLMAgent]
	worker             atomic.Pointer[llmagent.LLMAgent]
	sessionService     session.Service
	memoryService      memory.Service
	mainSystemPrompt   string
	workerSystemPrompt string
	mcpTools           []tool.Tool
	mcpServers         []string
	builtinTools       []tool.Tool
	mainToolSets       []tool.ToolSet
	workerToolSets     []tool.ToolSet // Worker 独立 localexec 实例，命令作业表与主 agent 隔离
	tasks              *taskrun.Manager
	sink               *sinkHolder
	viewSteer          viewSteer
	skillItems         []SkillItem
}

// displayName 返回展示名（仅用于提示词自称与描述），与存储主键 agentID 解耦。
func (r *runtimeState) displayName() string {
	return r.agentName
}

// mainSkillRepo 叠加用户技能与构造期注入的内置技能（同名由用户技能覆盖）。
func (r *runtimeState) mainSkillRepo() skill.Repository {
	return newCompositeSkillRepo(r.skillRepo, r.builtinSkills)
}

// Option 配置 Engine 构造期行为。
type Option func(*Engine)

// WithHostTools 注入宿主级工具（由 Gateway 按权限决定内容），仅挂载到主 agent，Worker 不可见。
func WithHostTools(tools ...tool.Tool) Option {
	return func(e *Engine) {
		e.runtime.hostTools = append([]tool.Tool(nil), tools...)
	}
}

// WithToolFilter 注入主 agent 的按会话动态工具过滤器（如按出站能力隐藏 send_message），Worker 不受影响。
func WithToolFilter(filter tool.FilterFunc) Option {
	return func(e *Engine) {
		e.runtime.toolFilter = filter
	}
}

// WithToolGuard 注入 BeforeTool 阶段的工具调用守卫，同时挂载到主 agent 与 Worker。
func WithToolGuard(guard ToolGuard) Option {
	return func(e *Engine) {
		e.runtime.toolGuard = guard
	}
}

// WithBuiltinSkills 注入纯内存内置技能仓库（由调用方按权限决定内容），仅挂载到主 agent，
// 叠在用户技能目录之后（同名由用户技能覆盖），Worker 与 TUI 技能列表均不可见。
func WithBuiltinSkills(repos ...skill.Repository) Option {
	return func(e *Engine) {
		e.runtime.builtinSkills = newCompositeSkillRepo(repos...)
	}
}

// WithBorrowedTools 注入由外部 ToolPool 托管的有状态工具集（主/Worker localexec）与按需 MCP broker 工具。
// 借用工具集的关闭生命周期归 ToolPool 管理，Engine.Shutdown() 不会关闭它们。
func WithBorrowedTools(tools toolsets.AgentTools) Option {
	return func(e *Engine) {
		cp := tools
		cp.MCPTools = slices.Clone(tools.MCPTools)
		cp.MCPServers = slices.Clone(tools.MCPServers)
		e.runtime.borrowedTools = cp
	}
}

// New 创建尚未启动的纯执行内核实例（默认不触盘、零进程全局副作用）。
func New(opts ...Option) *Engine {
	sink := &sinkHolder{}
	runtime := &runtimeState{
		agentID:   defaultAgentID,
		agentName: "HyperBot",
		sink:      sink,
	}
	runs := newRunRegistry()
	e := &Engine{runtime: runtime, runs: runs}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

// agentContext 将当前 Engine 的稳定 agentID 写入 ctx，供上下文日志分流至 logs/agents/<agent-id>.log。
func (r *runtimeState) agentContext(ctx context.Context) context.Context {
	return logx.WithAgentID(ctx, r.agentID)
}

// Start 使用注入的配置快照一次性装配运行资产与 LLMAgent；
// 配置变更（模型、人设、技能或 MCP）由上层关闭旧轻壳并借用 ToolPool 重建新 Engine。
func (e *Engine) Start(ctx context.Context, cfg *config.Config) (RuntimeInfo, []Notice, error) {
	if e.ready.Load() {
		return RuntimeInfo{}, nil, fmt.Errorf("engine already started")
	}
	if cfg == nil {
		return RuntimeInfo{}, nil, fmt.Errorf("engine config is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RuntimeInfo{}, nil, err
	}

	cloned := cfg.Clone()
	agentID := strings.TrimSpace(cloned.AgentID)
	if agentID == "" {
		agentID = e.runtime.agentID
	}
	ctx = logx.WithAgentID(ctx, agentID)
	notices, err := e.runtime.initWithConfig(ctx, cloned)
	if err != nil {
		logx.Agent(agentID).Errorf("engine start failed: %v", err)
		e.runtime.close()
		return RuntimeInfo{}, notices, err
	}
	e.ready.Store(true)
	info := e.runtime.runtimeInfo()
	logx.Agent(e.runtime.agentID).Infof("engine started: model=%s workdir=%s mcp=%d skills=%d",
		info.Model, info.WorkDir, info.MCP, info.Skills)
	return info, notices, nil
}

func (r *runtimeState) applyStartupConfig(cfg *config.Config) {
	if id := strings.TrimSpace(cfg.AgentID); id != "" {
		r.agentID = id
	}
	name := strings.TrimSpace(cfg.AgentName)
	if name == "" {
		name = "HyperBot"
	}
	r.agentName = name
	r.workDir = cfg.WorkDir
	r.dataDir = cfg.DataDir
	r.outputDir = cfg.OutputDir
	r.skillDirs = cfg.SkillDirs
	r.mainExtraPrompt = cfg.AgentPrompt
	r.workerExtraPrompt = cfg.WorkerPrompt
	r.config.Store(cfg)
}

// initWithConfig 仅在 Start 时调用一次：装配基础设施（或复用借用工具集）及一对初始 LLMAgent。
func (r *runtimeState) initWithConfig(ctx context.Context, cfg *config.Config) ([]Notice, error) {
	r.applyStartupConfig(cfg)

	// 1. 装配会话/记忆/技能/工具集/Runner（主 Agent 依赖 tasks.Tools）
	r.buildSystemPrompt()
	r.buildWorkerPrompt()
	sessSvc, notices := r.buildSessionService()
	r.sessionService = sessSvc
	if err := r.buildMemoryService(); err != nil {
		return notices, err
	}
	r.buildBuiltinAssets()
	r.loadSkills()
	r.mcpTools = slices.Clone(r.borrowedTools.MCPTools)
	r.mcpServers = slices.Clone(r.borrowedTools.MCPServers)
	if err := r.newRunner(); err != nil {
		return notices, err
	}

	// 2. 装配 mainAgent + worker
	if err := r.initAgents(cfg.Model); err != nil {
		return notices, err
	}
	return notices, nil
}

// initAgents 构造 mainAgent 与 worker 并发布指针。
func (r *runtimeState) initAgents(m config.Model) error {
	nextModel := m.Clone()
	counter := newTokenCounter(nextModel.Model)
	mainAgent, err := r.initMainAgentWith(nextModel, counter)
	if err != nil {
		return err
	}
	worker, err := r.initWorkerWith(nextModel, counter)
	if err != nil {
		return err
	}
	r.mainAgent.Store(mainAgent)
	r.worker.Store(worker)
	return nil
}

// close 按依赖逆序关闭当前运行时资产，但不置空字段。
// 退出路径使用：框架的 flow goroutine 可能晚于事件通道退出并继续执行回调，
// 回调会无锁读取 tasks/agentRunner，此处置 nil 会与其形成数据竞争。
// 有状态工具集（localexec / MCP）统一由外部 ToolPool 托管，Engine 不负责关闭。
func (r *runtimeState) close() {
	// 先停 tasks 等待 Worker 退出，再关闭 runner 与存储服务
	if r.tasks != nil {
		r.tasks.Close()
	}
	if r.agentRunner != nil {
		r.agentRunner.Close()
	}
	if r.sessionService != nil {
		_ = r.sessionService.Close()
	}
	if r.memoryService != nil {
		_ = r.memoryService.Close()
	}
}

// Shutdown 幂等：先取消并等待全部在途 run，再关闭运行时服务。
func (e *Engine) Shutdown() {
	e.shutdownOnce.Do(func() {
		agentLog := logx.Agent(e.runtime.agentID)
		cancelled := e.runs.beginShutdownAndCancelAll()
		if r := e.runtime.agentRunner; r != nil {
			for _, ar := range cancelled {
				r.Cancel(ar.requestID)
			}
		}
		if !e.runs.wait(turnShutdownTimeout) {
			agentLog.Warnf("shutdown: in-flight turn did not stop within %s", turnShutdownTimeout)
		}

		// 只关不清：回调可能晚于 turn 退出继续读运行时资产。
		e.runtime.close()
		agentLog.Infof("engine shutdown complete: cancelled=%d", len(cancelled))
	})
}

func (e *Engine) prepareSessionCall(ctx context.Context, userID string) (context.Context, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, "", fmt.Errorf("user id is required")
	}
	if e.runtime.config.Load() == nil || e.runtime.sessionService == nil {
		return nil, "", ErrEngineNotReady
	}
	return e.runtime.agentContext(ctx), userID, nil
}

// StartGoal 为指定用户与会话设置活动目标。
func (e *Engine) StartGoal(ctx context.Context, userID, sessionID, objective string) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return fmt.Errorf("user id is required")
	}
	objective = strings.TrimSpace(objective)
	if objective == "" {
		return fmt.Errorf("goal objective is required")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("session id is required")
	}
	ctx, userID, err := e.prepareSessionCall(ctx, userID)
	if err != nil {
		return err
	}

	key := session.Key{
		AppName:   e.runtime.agentID,
		UserID:    userID,
		SessionID: sessionID,
	}
	if _, err := goalext.Start(ctx, e.runtime.sessionService, key, objective); err != nil {
		return err
	}
	return nil
}

// runtimeInfo 收集当前环境与能力统计原始数据（排版与缩写由下游决定）。
func (r *runtimeState) runtimeInfo() RuntimeInfo {
	var modelCfg config.Model
	if cfg := r.config.Load(); cfg != nil {
		modelCfg = cfg.Model
	}
	skills := 0
	if r.skillRepo != nil {
		skills = len(r.skillRepo.Summaries())
	}
	host, err := url.Parse(modelCfg.BaseURL)
	if err != nil {
		host = &url.URL{}
	}
	return RuntimeInfo{
		Model:         modelCfg.Model,
		ContextWindow: modelCfg.ContextWindow,
		Endpoint:      host.Host,
		WorkDir:       r.workDir,
		Tools:         len(r.builtinTools) + len(r.mainToolSets) + len(r.hostTools),
		Skills:        skills,
		MCP:           len(r.mcpServers),
	}
}
