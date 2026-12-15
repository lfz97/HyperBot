package engine

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"HyperBot/service/engine/config"

	goalext "trpc.group/trpc-go/trpc-agent-go/agent/extension/goal"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// turnShutdownTimeout 是 Shutdown 等待在途 run goroutine 退出的上限。
const turnShutdownTimeout = 2 * time.Second

// defaultAgentID 是未注入 AgentID 时的兜底稳定主键。
const defaultAgentID = "main"

// Option 配置 Engine 构造期行为。
type Option func(*Engine)

// WithHostTools 注入宿主级工具（由 Gateway 按权限决定内容），仅挂载到主 agent，Worker 不可见。
func WithHostTools(tools ...tool.Tool) Option {
	return func(e *Engine) {
		e.runtime.hostTools = append([]tool.Tool(nil), tools...)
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
	e := &Engine{runtime: runtime, runs: runs, prepare: runtime.refreshSkills}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

// Start 使用注入的配置快照装配完整运行时资产并置就绪态。
func (e *Engine) Start(ctx context.Context, cfg *config.Config) (RuntimeInfo, []Notice, error) {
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
	notices, err := e.runtime.flushWithConfig(ctx, cloned)
	if err != nil {
		return RuntimeInfo{}, notices, err
	}
	e.ready.Store(true)
	return e.runtime.runtimeInfo(), notices, nil
}

// ApplyConfig 在就绪态下热应用新注入的配置快照（更新模型/提示词/MCP/技能并重建 Worker，保留会话与记忆服务）。
func (e *Engine) ApplyConfig(ctx context.Context, cfg *config.Config) (RuntimeInfo, error) {
	if !e.ready.Load() {
		return RuntimeInfo{}, ErrEngineNotReady
	}
	if cfg == nil {
		return RuntimeInfo{}, fmt.Errorf("engine config is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if err := e.runtime.applyConfig(ctx, cfg.Clone()); err != nil {
		return RuntimeInfo{}, err
	}
	return e.runtime.runtimeInfo(), nil
}

// applyStartupConfigLocked 写入全部配置字段。结构性字段（agentID/workspace/dataDir/outputDir）
// 只在 Start 绑定：变更它们由 Gateway 重建实例负责，不在 ApplyConfig 里原地切换。
func (r *runtimeState) applyStartupConfigLocked(cfg *config.Config) {
	if id := strings.TrimSpace(cfg.AgentID); id != "" {
		r.agentID = id
	}
	r.workspace = cfg.Workspace
	r.dataDir = cfg.DataDir
	r.outputDir = cfg.OutputDir
	r.applyMutableConfigLocked(cfg)
	r.config.replace(cfg)
}

// applyMutableConfigLocked 写入可热应用字段（展示名/技能目录/人设），调用方须持 refreshMu。
func (r *runtimeState) applyMutableConfigLocked(cfg *config.Config) {
	name := strings.TrimSpace(cfg.AgentName)
	if name == "" {
		name = "HyperBot"
	}
	r.setDisplayName(name)
	r.skillDirs = append([]string(nil), cfg.SkillDirs...)
	r.agentPrompt = cfg.AgentPrompt
}

func (r *runtimeState) flushWithConfig(ctx context.Context, cfg *config.Config) ([]Notice, error) {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()

	r.releaseRuntime()
	r.applyStartupConfigLocked(cfg)
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	r.buildSystemPrompt()
	r.buildWorkerPrompt()
	sessSvc, notices := r.buildSessionService()
	r.sessionService = sessSvc
	if err := r.buildMemoryService(); err != nil {
		return notices, err
	}
	if err := r.buildBuiltinAssets(); err != nil {
		return notices, err
	}
	r.loadSkills()
	r.refreshMCPFromConfig()
	if err := r.newRunner(); err != nil {
		return notices, err
	}
	worker, err := r.initWorker()
	if err != nil {
		return notices, err
	}
	r.worker.Store(worker)
	return notices, nil
}

func (r *runtimeState) applyConfig(ctx context.Context, cfg *config.Config) error {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	r.config.replace(cfg)
	r.applyMutableConfigLocked(cfg)

	r.buildSystemPrompt()
	r.buildWorkerPrompt()
	r.refreshMCPFromConfig()
	if err := ctx.Err(); err != nil {
		return err
	}
	r.loadSkills()
	if err := ctx.Err(); err != nil {
		return err
	}
	worker, err := r.initWorker()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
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
	if r.agentRunner != nil && r.agentRunner.Runner != nil {
		r.agentRunner.Runner.Close()
	}
	for _, ts := range r.mcpToolsetsSnapshot() {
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

// releaseRuntime 按依赖逆序安全关闭并清空当前运行时资产（仅用于空闲期的重装）。
func (r *runtimeState) releaseRuntime() {
	r.close()
	r.worker.Store(nil)
	r.agentRunner = nil
	r.assetsMu.Lock()
	r.mcpToolsets = nil
	r.skillRepo = nil
	r.systemPrompt = ""
	r.workerPrompt = ""
	r.assetsMu.Unlock()
	r.builtinToolsets = nil
	r.workerToolsets = nil
	r.builtinTools = nil
	r.sessionService = nil
	r.memoryService = nil
}

// Shutdown 幂等：先取消并等待全部在途 run，再关闭运行时服务。
func (e *Engine) Shutdown() {
	e.shutdownOnce.Do(func() {
		cancelled := e.runs.beginShutdownAndCancelAll()
		if runner := e.runtime.agentRunner; runner != nil && runner.Runner != nil {
			for _, ar := range cancelled {
				runner.Runner.Cancel(ar.reqID)
			}
		}
		if !e.runs.wait(turnShutdownTimeout) {
			log.Default.Warnf("shutdown: in-flight turn did not stop within %s", turnShutdownTimeout)
		}

		// 只关不清：回调可能晚于 turn 退出继续读运行时资产。
		e.runtime.close()
	})
}

func (e *Engine) resolveUserID(explicit string) string {
	if uid := strings.TrimSpace(explicit); uid != "" {
		return uid
	}
	if cfg := e.runtime.config.snapshot(); cfg != nil {
		return strings.TrimSpace(cfg.DefaultUserID)
	}
	return ""
}

// StartGoal 为指定用户与会话设置活动目标。
func (e *Engine) StartGoal(ctx context.Context, userID, sessionID, objective string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	objective = strings.TrimSpace(objective)
	if objective == "" {
		return fmt.Errorf("goal objective is required")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("session id is required")
	}
	cfg := e.runtime.config.snapshot()
	if cfg == nil || e.runtime.sessionService == nil {
		return ErrEngineNotReady
	}

	key := session.Key{
		AppName:   e.runtime.agentID,
		UserID:    e.resolveUserID(userID),
		SessionID: sessionID,
	}
	if _, err := goalext.Start(ctx, e.runtime.sessionService, key, objective); err != nil {
		return err
	}
	// goal 可能先于首轮对话创建会话，此处补写 workspace 标签供 /resume 过滤
	e.runtime.tagSessionWorkspace(ctx, key)
	return nil
}

// runtimeInfo 收集当前环境与能力统计原始数据（排版与缩写由下游决定）。
func (r *runtimeState) runtimeInfo() RuntimeInfo {
	var modelCfg config.Model
	if cfg := r.config.snapshot(); cfg != nil {
		modelCfg = cfg.Model
	}
	skills := 0
	if repo := r.skillRepoSnapshot(); repo != nil {
		skills = len(repo.Summaries())
	}
	mcps := r.mcpToolsetsSnapshot()
	host, err := url.Parse(modelCfg.BaseURL)
	if err != nil || host == nil {
		host = &url.URL{}
	}
	return RuntimeInfo{
		Model:         modelCfg.Model,
		ContextWindow: modelCfg.ContextWindow,
		Endpoint:      host.Host,
		CWD:           r.workspace,
		Tools:         len(r.builtinTools) + len(r.builtinToolsets) + len(r.hostTools),
		Skills:        skills,
		MCP:           len(mcps),
	}
}
