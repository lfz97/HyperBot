package engine

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/observability"

	"github.com/google/uuid"
	goalext "trpc.group/trpc-go/trpc-agent-go/agent/extension/goal"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// turnShutdownTimeout 是 Shutdown 等待在途 turn goroutine 退出的上限。
const turnShutdownTimeout = 2 * time.Second

// GetEngineService 创建尚未初始化的引擎实例并连接三个状态组件。
func GetEngineService(name string) *Engine {
	view := &viewState{
		notice:    notice{Kind: NoticeNone},
		bootState: BootBooting,
	}
	runtime := &runtimeState{agentName: name, view: view}
	turns := &turnManager{}
	return &Engine{runtime: runtime, turns: turns, view: view, prepare: runtime.refresh}
}

// Init 执行环境检查、配置加载与运行时装配，成功后置引擎为可配置或就绪状态。
func (e *Engine) Init() error {
	env, err := Check()
	if err != nil {
		return err
	}
	e.runtime.absorb(env)
	if err := e.runtime.flush(); err != nil {
		return err
	}
	cfg := e.runtime.config.snapshot()
	if cfg.Observability.Enabled {
		obs := cfg.Observability
		ob := observability.NewObservabilityService(observability.ServiceType(obs.Service), obs.Public, obs.Secret, obs.Host, obs.Insecure)
		if ob == nil {
			e.view.setNotice(NoticeWarning, "obs_unsupported", map[string]string{"service": obs.Service})
		} else if err := ob.Start(); err != nil {
			// 观测后端启动失败仅告警降级，不阻断主流程
			e.view.setNotice(NoticeWarning, "obs_start_failed", map[string]string{"err": err.Error()})
		} else {
			e.runtime.observer = ob
			e.view.setNotice(NoticeSuccess, "obs_enabled", nil)
		}
	}
	if env.ConfigCreated {
		e.view.setBootState(BootConfigNeeded, templateModelFields(cfg.Model))
		return nil
	}
	e.runtime.newSessionID()
	// 必须在置为 BootReady 前写入启动横幅，保证 TUI 看到就绪态时横幅已可用
	e.view.setStartupInfo(e.runtime.startupInfo())
	e.view.setBootState(BootReady, nil)
	return nil
}

// flush 是 Engine 对运行时装配的门面入口。
func (e *Engine) flush() error { return e.runtime.flush() }

// flush 释放现有运行时资源并按当前配置重新装配。
func (r *runtimeState) flush() error {
	r.releaseRuntime()
	if err := r.assembleConfig(); err != nil {
		return err
	}
	r.buildSystemPrompt()
	r.buildWorkerPrompt()
	r.sessionService = r.buildSessionService()
	if err := r.buildMemoryService(); err != nil {
		return err
	}
	if err := r.buildBuiltinAssets(); err != nil {
		return err
	}
	r.loadSkills()
	r.refreshMCPFromConfig()
	return r.newRunner()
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

// releaseRuntime 按依赖逆序安全关闭并清空当前运行时资产（仅用于空闲期的重装）。
func (r *runtimeState) releaseRuntime() {
	r.close()
	r.worker.Store(nil)
	r.agentRunner = nil
	r.mcpToolsets = nil
	r.builtinToolsets = nil
	r.workerToolsets = nil
	r.builtinTools = nil
	r.sessionService = nil
	r.memoryService = nil
}

// ApplyFirstStartupConfig 校验并写入首次启动的模型配置，重装引擎后进入就绪态。
func (e *Engine) ApplyFirstStartupConfig(vals map[string]string) error {
	if e.view.bootStateSnapshot() != BootConfigNeeded {
		return fmt.Errorf("engine is not waiting for first startup config")
	}
	if err := validateModelForm(vals); err != nil {
		return err
	}
	if err := config.UpdateModelFields(e.runtime.hyperBotConfigPath, normalizeModelForm(vals)); err != nil {
		return fmt.Errorf("failed to write config: %w", err)
	}
	if err := e.runtime.flush(); err != nil {
		// 首次配置属于可重试的用户输入：失败只回给配置页展示，不置 fatal。
		// fatal 会触发 TUI 的 waitingKey，而配置页在 draw() 里覆盖主视图，
		// 结果是错误正文被遮住、下一次按键直接退出，用户无法修改后重试。
		return err
	}
	e.runtime.newSessionID()
	e.view.setStartupInfo(e.runtime.startupInfo())
	e.view.setBootState(BootReady, nil)
	return nil
}

// modelFormKeys 定义首次启动配置页提交的模型字段白名单。
var modelFormKeys = []string{"model", "baseurl", "apikey", "apitype"}

func validateModelForm(vals map[string]string) error {
	for _, k := range modelFormKeys {
		if strings.TrimSpace(vals[k]) == "" {
			return fmt.Errorf("model config field %q is required", k)
		}
	}
	return config.ValidateAPIType(vals["apitype"])
}

func normalizeModelForm(vals map[string]string) map[string]string {
	out := make(map[string]string, len(vals))
	for _, k := range modelFormKeys {
		out[k] = strings.TrimSpace(vals[k])
	}
	out["apitype"] = strings.ToLower(out["apitype"])
	return out
}

// absorb 接收启动检查产出的路径、日志句柄与提示。
func (r *runtimeState) absorb(env *BootEnv) {
	r.cwd = env.CWD
	r.exeDir = env.ExeDir
	r.configFolderPath = env.ConfigFolderPath
	r.hyperBotConfigPath = env.HyperBotConfigPath
	r.skillFolderPath = env.SkillFolderPath
	r.frameworkLogFile = env.LogFile
	for _, n := range env.Notices {
		r.view.setNotice(n.Kind, n.Code, nil)
	}
}

// Shutdown 幂等：先取消并等待在途 turn，再关闭运行时、可观测服务与日志。
func (e *Engine) Shutdown() {
	e.shutdownOnce.Do(func() {
		e.turns.beginShutdown()
		e.interrupt()
		if !e.turns.wait(turnShutdownTimeout) {
			log.Default.Warnf("shutdown: in-flight turn did not stop within %s", turnShutdownTimeout)
		}
		// 会话变更（/resume 的异步切换）同样持有 session service 等资产，
		// 必须一并等待；beginSessionOp 与 shuttingDown 在锁内互斥，Wait 不会
		// 与新 Add 竞争。
		if !e.turns.waitSessionOps(turnShutdownTimeout) {
			log.Default.Warnf("shutdown: in-flight session operation did not stop within %s", turnShutdownTimeout)
		}

		// 只关不清：回调可能晚于 turn 退出继续读运行时资产。
		e.runtime.close()
		if e.runtime.observer != nil {
			if err := e.runtime.observer.Stop(); err != nil {
				log.Default.Warnf("observability shutdown: %v", err)
			}
			e.runtime.observer = nil
		}
		if e.runtime.frameworkLogFile != nil {
			_ = e.runtime.frameworkLogFile.Close()
			e.runtime.frameworkLogFile = nil
		}
	})
}

// NewConversation 在空闲时清空消息记录、重置会话 ID，并留下 /new 记录与通知。
func (e *Engine) NewConversation() bool {
	if !e.turns.beginSessionOp() {
		e.view.setNotice(NoticeWarning, "busy_new", nil)
		return false
	}
	defer e.turns.endSessionOp()
	e.view.clearRecords()
	e.view.appendSlash("new")
	e.runtime.newSessionID()
	e.view.setNotice(NoticeNewConversation, "", nil)
	return true
}

// StartGoal 在空闲时为当前会话设置活动目标。
func (e *Engine) StartGoal(objective string) error {
	objective = strings.TrimSpace(objective)
	if objective == "" {
		e.view.setNotice(NoticeWarning, "goal_usage", nil)
		return fmt.Errorf("goal objective is required")
	}
	if !e.turns.beginSessionOp() {
		e.view.setNotice(NoticeWarning, "busy_goal", nil)
		return fmt.Errorf("agent is running")
	}
	defer e.turns.endSessionOp()
	cfg := e.runtime.config.snapshot()
	if cfg == nil || e.runtime.sessionService == nil || e.runtime.agentRunner == nil {
		e.view.setNotice(NoticeWarning, "engine_not_ready", nil)
		return fmt.Errorf("engine is not ready")
	}

	key := session.Key{
		AppName:   e.runtime.agentName,
		UserID:    cfg.User.UserID,
		SessionID: e.runtime.agentRunner.SessionID(),
	}
	if _, err := goalext.Start(context.Background(), e.runtime.sessionService, key, objective); err != nil {
		e.view.setNotice(NoticeWarning, "goal_failed", map[string]string{"err": err.Error()})
		return err
	}
	e.view.setNotice(NoticeSuccess, "goal_started", nil)
	return nil
}

// ClearRecords 在空闲时清空消息记录并触发界面清屏通知。
func (e *Engine) ClearRecords() bool {
	if !e.turns.beginSessionOp() {
		e.view.setNotice(NoticeWarning, "busy_clear", nil)
		return false
	}
	defer e.turns.endSessionOp()
	e.view.clearRecords()
	e.view.setNotice(NoticeClear, "", nil)
	return true
}

func (r *runtimeState) newSessionID() {
	r.agentRunner.SetSessionID(uuid.New().String())
	r.view.resetTodoSnapshot(nil)
}

// startupInfo 收集启动横幅展示的环境与会话数据。排版由 TUI 决定。
func (r *runtimeState) startupInfo() StartupInfo {
	cfg := r.config.snapshot().Model
	cwd := r.cwd
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(cwd, home) {
		cwd = "~" + cwd[len(home):]
	}
	sid := r.agentRunner.SessionID()
	if len(sid) > 8 {
		sid = sid[:8]
	}
	skills := 0
	if r.skillRepo != nil {
		skills = len(r.skillRepo.Summaries())
	}
	host, err := url.Parse(cfg.BaseURL)
	if err != nil || host == nil {
		host = &url.URL{}
	}
	return StartupInfo{
		Model:         cfg.Model,
		ContextWindow: cfg.ContextWindow,
		Endpoint:      host.Host,
		CWD:           cwd,
		Tools:         len(r.builtinTools) + len(r.builtinToolsets),
		Skills:        skills,
		MCP:           len(r.mcpToolsets),
		Session:       sid,
	}
}
