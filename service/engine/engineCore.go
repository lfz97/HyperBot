package engine

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/observability"

	"github.com/google/uuid"
	goalext "trpc.group/trpc-go/trpc-agent-go/agent/extension/goal"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// GetEngineService 创建尚未初始化的引擎实例。
func GetEngineService(name string) *Engine {
	return &Engine{
		Agentname: name,
		notice:    notice{Kind: NoticeNone},
		bootState: BootBooting,
	}
}

// Init 执行环境检查、配置加载与运行时装配，成功后置引擎为可配置或就绪状态。
func (e *Engine) Init() error {
	env, err := Check()
	if err != nil {
		return err
	}
	e.absorb(env)
	if err := e.flush(); err != nil {
		return err
	}
	cfg := e.config.snapshot()
	if cfg.Observability.Enabled {
		obs := cfg.Observability
		ob := observability.NewObservabilityService(observability.ServiceType(obs.Service), obs.Public, obs.Secret, obs.Host, obs.Insecure)
		if ob == nil {
			e.setNotice(NoticeWarning, fmt.Sprintf("observability service %q is not supported, tracing disabled", obs.Service))
		} else if err := ob.Start(); err != nil {
			// 观测后端启动失败仅告警降级，不阻断主流程
			e.setNotice(NoticeWarning, fmt.Sprintf("observability start failed (%v): tracing disabled", err))
		} else {
			// 仅启动成功后赋值 e.ob，避免 Shutdown 对未启动实例调用 Stop
			(*e).ob = ob
			e.setNotice(NoticeSuccess, "langfuse tracing enabled")
		}
	}
	if env.ConfigCreated {
		e.setBootState(BootConfigNeeded, templateModelFields(cfg.Model))
		return nil
	}
	e.newSessionID()
	// 必须在置为 BootReady 前写入启动横幅，保证 TUI 看到就绪态时横幅已可用
	e.setStartupInfo((*e).startupInfoLines())
	e.setBootState(BootReady, nil)
	return nil
}

// flush 释放现有运行时资源并按当前配置重新装配引擎。
func (e *Engine) flush() error {
	e.releaseRuntime()
	if err := e.assembleConfig(); err != nil {
		return err
	}
	e.buildSystemPrompt()
	e.buildWorkerPrompt()
	e.SessionService_p = e.buildSessionService()
	if err := e.buildMemoryService(); err != nil {
		return err
	}
	if err := e.buildBuiltinAssets(); err != nil {
		return err
	}
	e.loadSkills()
	e.refreshMCPFromConfig()
	return e.newRunner()
}

// releaseRuntime 按依赖逆序安全关闭并清空当前运行时资产。
func (e *Engine) releaseRuntime() {
	// 先停 taskService 等待 Worker 退出，再关闭 runner 与工具集
	if e.taskService != nil {
		e.taskService.Close()
		e.taskService = nil
	}
	e.taskTools = nil
	e.worker.Store(nil)
	if e.AgentRunner_p != nil {
		(*e.AgentRunner_p).Runner.Close()
		e.AgentRunner_p = nil
	}
	for _, ts := range e.mcpToolsets {
		ts.Close()
	}
	e.mcpToolsets = nil
	for _, ts := range e.builtinToolsets {
		ts.Close()
	}
	e.builtinToolsets = nil
	for _, ts := range e.workerToolsets {
		ts.Close()
	}
	e.workerToolsets = nil
	e.builtinTools = nil
	if e.SessionService_p != nil {
		_ = e.SessionService_p.Close()
		e.SessionService_p = nil
	}
}

// ApplyFirstStartupConfig 校验并写入首次启动的模型配置，重装引擎后进入就绪态。
func (e *Engine) ApplyFirstStartupConfig(vals map[string]string) error {
	e.mu.Lock()
	state := e.bootState
	e.mu.Unlock()
	if state != BootConfigNeeded {
		return fmt.Errorf("engine is not waiting for first startup config")
	}
	if err := validateModelForm(vals); err != nil {
		return err
	}
	if err := config.UpdateModelFields(e.HyperBotConfigPath, normalizeModelForm(vals)); err != nil {
		return fmt.Errorf("failed to write config: %w", err)
	}
	if err := e.flush(); err != nil {
		// 装配失败后置为致命终态并立即返回，避免阻塞 TUI 事件循环
		e.setFatal(err.Error())
		return err
	}
	e.newSessionID()
	e.setStartupInfo(e.startupInfoLines())
	e.setBootState(BootReady, nil)
	return nil
}

// modelFormKeys 定义首次启动配置页提交的模型字段白名单。
var modelFormKeys = []string{"model", "baseurl", "apikey", "apitype"}

// validateModelForm 校验模型配置必填项与 apitype 枚举值。
func validateModelForm(vals map[string]string) error {
	for _, k := range modelFormKeys {
		if strings.TrimSpace(vals[k]) == "" {
			return fmt.Errorf("model config field %q is required", k)
		}
	}
	switch strings.ToLower(strings.TrimSpace(vals["apitype"])) {
	case "openai", "anthropic":
	default:
		return fmt.Errorf("apitype must be openai or anthropic, got %q", vals["apitype"])
	}
	return nil
}

// normalizeModelForm 清理配置字段空白并规范化 apitype。
func normalizeModelForm(vals map[string]string) map[string]string {
	out := make(map[string]string, len(vals))
	for _, k := range modelFormKeys {
		out[k] = strings.TrimSpace(vals[k])
	}
	out["apitype"] = strings.ToLower(out["apitype"])
	return out
}

// absorb 接收启动检查产出的路径、日志句柄与提示。
func (e *Engine) absorb(env *BootEnv) {
	e.CWD = env.CWD
	e.ExeDir = env.ExeDir
	e.ConfigFolderPath = env.ConfigFolderPath
	e.HyperBotConfigPath = env.HyperBotConfigPath
	e.SkillFolderPath = env.SkillFolderPath
	e.FrameworkLogFile_p = env.LogFile
	for _, n := range env.Notices {
		e.setNotice(n.Kind, n.Text)
	}
}

// Shutdown 按依赖逆序释放后台任务、Runner、MCP 连接与观测服务。
func (e *Engine) Shutdown() {
	// 先停 taskService 等待 Worker 退出，最后停 ob 以完整刷出尾批 span
	if (*e).taskService != nil {
		(*e).taskService.Close()
	}
	if (*e).AgentRunner_p != nil {
		(*(*e).AgentRunner_p).Runner.Close()
	}
	for _, toolset := range (*e).mcpToolsets {
		toolset.Close()
	}
	if (*e).ob != nil {
		if err := (*e).ob.Stop(); err != nil {
			log.Default.Warnf("observability shutdown: %v", err)
		}
	}
}

// NewConversation 在空闲时清空消息记录、重置会话 ID，并留下 /new 记录与通知。
func (e *Engine) NewConversation() bool {
	if e.isRunning() {
		e.setNotice(NoticeWarning, "agent is running, try /new later")
		return false
	}
	e.clearRecords()
	(*e).appendTyped(RecSlash, "/new")
	e.newSessionID()
	(*e).setNotice(NoticeNewConversation, "")
	return true
}

// StartGoal 在空闲时为当前会话设置活动目标。
func (e *Engine) StartGoal(objective string) error {
	objective = strings.TrimSpace(objective)
	if objective == "" {
		e.setNotice(NoticeWarning, "usage: /goal <objective>")
		return fmt.Errorf("goal objective is required")
	}
	if e.isRunning() {
		e.setNotice(NoticeWarning, "agent is running, try /goal later")
		return fmt.Errorf("agent is running")
	}
	cfg := e.config.snapshot()
	if cfg == nil || (*e).SessionService_p == nil || (*e).AgentRunner_p == nil {
		e.setNotice(NoticeWarning, "engine is not ready")
		return fmt.Errorf("engine is not ready")
	}

	key := session.Key{
		AppName:   (*e).Agentname,
		UserID:    cfg.User.UserID,
		SessionID: (*(*e).AgentRunner_p).SessionId,
	}
	if _, err := goalext.Start(context.Background(), (*e).SessionService_p, key, objective); err != nil {
		e.setNotice(NoticeWarning, "failed to start goal: "+err.Error())
		return err
	}
	e.setNotice(NoticeSuccess, "goal started")
	return nil
}

// ClearRecords 在空闲时清空消息记录并触发界面清屏通知。
func (e *Engine) ClearRecords() bool {
	if e.isRunning() {
		e.setNotice(NoticeWarning, "agent is running, try again later")
		return false
	}
	e.clearRecords()
	e.setNotice(NoticeClear, "")
	return true
}

func (e *Engine) newSessionID() {
	(*(*e).AgentRunner_p).SessionId = uuid.New().String()

}

// startupInfoLines 生成启动横幅展示的环境与会话摘要行。
func (e *Engine) startupInfoLines() []string {
	cfg := e.config.snapshot().Model
	cwd := (*e).CWD
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(cwd, home) {
		cwd = "~" + cwd[len(home):]
	}
	sid := (*(*e).AgentRunner_p).SessionId
	if len(sid) > 8 {
		sid = sid[:8]
	}
	skills := 0
	if (*e).SkillRepo != nil {
		skills = len((*e).SkillRepo.Summaries())
	}
	host, err := url.Parse(cfg.BaseURL)
	if err != nil {
		host = &url.URL{
			Host: "",
		}
	}
	return []string{
		fmt.Sprintf("model        %s %d", cfg.Model, cfg.ContextWindow),
		fmt.Sprintf("endpoint     %s", host.Host),
		fmt.Sprintf("cwd          %s", cwd),
		fmt.Sprintf("tools        %d · skills %d · mcp %d",
			len((*e).builtinTools)+len((*e).builtinToolsets),
			skills,
			len((*e).mcpToolsets)),
		fmt.Sprintf("session      %s", sid),
	}
}
