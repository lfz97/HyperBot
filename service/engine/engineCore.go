package engine

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/taskrun"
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

// runtimeState 拥有配置快照、常驻基础设施与可热替换的模型层（mainAgent/worker 与 config.Model）。
// SQLite/localexec/MCP/Runner/skills/prompt 在 Start 一次性装配后只读；模型变更经 applyModel 纯内存热换。
type runtimeState struct {
	config            atomic.Pointer[config.Config]
	modelMu           sync.Mutex // 串行化运行期 UpdateModel，避免并发替换错序
	agentID           string
	agentName         string
	workspace         string
	dataDir           string
	skillDirs         []string
	outputDir         string
	agentPrompt       string
	workerExtraPrompt string
	hostTools         []tool.Tool
	toolFilter        tool.FilterFunc

	skillRepo       skill.Repository
	builtinSkills   skill.Repository
	agentRunner     runner.ManagedRunner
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

// WithBuiltinSkills 注入纯内存内置技能仓库（由调用方按权限决定内容），仅挂载到主 agent，
// 叠在用户技能目录之后（同名由用户技能覆盖），Worker 与 TUI 技能列表均不可见。
func WithBuiltinSkills(repos ...skill.Repository) Option {
	return func(e *Engine) {
		e.runtime.builtinSkills = newCompositeSkillRepo(repos...)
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

// Start 使用注入的配置快照一次性装配常驻基础设施并完成首次模型装配；
// 结构性变更（MCP/技能/人设等）由上层重建新 Engine，纯模型切换走 UpdateModel 原地热换。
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
	logx.Agent(e.runtime.agentID).Infof("engine started: model=%s workspace=%s mcp=%d skills=%d",
		info.Model, info.CWD, info.MCP, info.Skills)
	return info, notices, nil
}

// UpdateModel 在进程内纯内存热替换当前 Engine 的模型层：
// 用新配置重建一对 *llmagent.LLMAgent（mainAgent + worker）并原子更新 r.config.Model 与原子指针，
// 不重建 Runner，不重启已连上的 MCP 子进程，不关闭 SQLite、localexec 作业表或 taskrun.Manager。
// 构造任一 Agent 失败时保持旧模型与旧 Agent 完整不变。
func (e *Engine) UpdateModel(m config.Model) (RuntimeInfo, error) {
	if !e.ready.Load() {
		return RuntimeInfo{}, ErrEngineNotReady
	}
	e.runtime.modelMu.Lock()
	defer e.runtime.modelMu.Unlock()
	if err := e.runtime.applyModel(m); err != nil {
		logx.Agent(e.runtime.agentID).Warnf("engine update model failed (model=%s): %v", m.Model, err)
		return RuntimeInfo{}, err
	}
	info := e.runtime.runtimeInfo()
	logx.Agent(e.runtime.agentID).Infof("engine model hot-swapped: model=%s api_type=%s", m.Model, m.APIType)
	return info, nil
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
	r.workspace = cfg.Workspace
	r.dataDir = cfg.DataDir
	r.outputDir = cfg.OutputDir
	r.skillDirs = cfg.SkillDirs
	r.agentPrompt = cfg.AgentPrompt
	r.workerExtraPrompt = cfg.WorkerPrompt
	r.config.Store(cfg)
}

// initWithConfig 仅在 Start 时调用一次：先建立全部常驻基础设施，再经 applyModel 装配初始模型层。
func (r *runtimeState) initWithConfig(ctx context.Context, cfg *config.Config) ([]Notice, error) {
	r.applyStartupConfig(cfg)

	// 1. 一次性常驻基础设施（SQLite / localexec / skills / MCP / Runner + taskrun）
	r.buildSystemPrompt()
	r.buildWorkerPrompt()
	sessSvc, notices := r.buildSessionService()
	r.sessionService = sessSvc
	if err := r.buildMemoryService(); err != nil {
		return notices, err
	}
	r.buildBuiltinAssets()
	r.loadSkills()
	r.mcpToolsets = r.loadMCPFromConfig()
	if err := r.newRunner(); err != nil {
		return notices, err
	}

	// 2. 装配可热替换的模型层（mainAgent + worker + r.config.Model）
	if err := r.applyModel(cfg.Model); err != nil {
		return notices, err
	}
	return notices, nil
}

// applyModel 纯内存构造新的一对 LLMAgent（mainAgent + worker）并原子发布模型快照与指针；
// 由 initWithConfig（首次启动）与 Engine.UpdateModel（运行期热换）共用，任一步失败均不污染旧状态。
func (r *runtimeState) applyModel(m config.Model) error {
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
	nextCfg := r.config.Load().Clone()
	nextCfg.Model = nextModel
	r.config.Store(nextCfg)
	r.mainAgent.Store(mainAgent)
	r.worker.Store(worker)
	return nil
}

// close 按依赖逆序关闭当前运行时资产，但不置空字段。
// 退出路径使用：框架的 flow goroutine 可能晚于事件通道退出并继续执行回调，
// 回调会无锁读取 tasks/agentRunner，此处置 nil 会与其形成数据竞争。
func (r *runtimeState) close() {
	// 先停 tasks 等待 Worker 退出，再关闭 runner、工具集与存储服务
	if r.tasks != nil {
		r.tasks.Close()
	}
	if r.agentRunner != nil {
		r.agentRunner.Close()
	}
	for _, ts := range r.mcpToolsets {
		ts.Close()
	}
	for _, ts := range r.builtinToolsets {
		ts.Close()
	}
	for _, ts := range r.workerToolsets {
		ts.Close()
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
				r.Cancel(ar.reqID)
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
		CWD:           r.workspace,
		Tools:         len(r.builtinTools) + len(r.builtinToolsets) + len(r.hostTools),
		Skills:        skills,
		MCP:           len(r.mcpToolsets),
	}
}
