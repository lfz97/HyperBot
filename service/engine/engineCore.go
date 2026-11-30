package engine

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/observability"
	"HyperBot/service/engine/tools/askuser"

	"github.com/google/uuid"
	goalext "trpc.group/trpc-go/trpc-agent-go/agent/extension/goal"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// GetEngineService 创建引擎实例（轻量：只装配字段，不触盘）。
// 启动入口是 Init（boot.go 以 goroutine 异步调用）：成功返回即完全就绪。
func GetEngineService(name string) *Engine {
	return &Engine{
		Agentname: name,
		askUser:   askuser.New(),
		notice:    notice{Kind: NoticeNone},
		bootState: BootBooting,
		// retry 不在此构造：每轮 turn 由 SubmitInput 重铸（跨轮零残留），
		// 见 uistate.go newTurnRetry。
	}
}

// Init 完成环境检查（bootstrap）与运行时装配。**成功返回即引擎完全就绪**：
// 会话 ID、启动横幅、boot 态一步到位，调用方无需 post-Init 收尾。
// 检查与装配的分工见 bootstrap.go / assemble.go。
// 首次启动（Check 创建了默认配置）不再驻留退出：引擎照常装配模板配置，
// 置 bootState=config，由 TUI 弹配置页收集模型配置后 ApplyFirstStartupConfig
// 收尾（会话 ID 与横幅由它以真实配置生成——config 态在此不生成，配置页是
// 模态的、无对话）。
// 错误处理分两类路径，不混用机制：启动路径由调用方（boot.go）同步处理——
// 错误直接上抛，main 打印退出（此时 TUI 未启动、终端未进 raw mode，
// 无需 fatal 态渲染，故此处不再 setFatal）；TUI 运行期的致命路径只剩
// ApplyFirstStartupConfig 的 flush 失败——setFatal 由 TUI 渲染终态；
// 热重载失败（refresh/loadConfig）是软失败，告警降级不置终态。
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
			// 软失败：观测后端不可用不阻断聊天（对比启动/重装配的硬失败 error 链路）。
			// 配置层错误（host/key 缺失等）在这里零反馈会让人以为 tracing 开着。
			e.setNotice(NoticeWarning, fmt.Sprintf("observability start failed (%v): tracing disabled", err))
		} else {
			// 成功才发布 e.ob——Shutdown 的 nil 判定因此语义准确。
			// 注意 langfuse.Start 成功 ≠ 后端可达（启动路径无网络 I/O），
			// 首批导出失败只会进 hyperbot.log（见 observability/langfuse.go
			// 的 otel.SetErrorHandler）。
			(*e).ob = ob
			e.setNotice(NoticeSuccess, "langfuse tracing enabled")
		}
	}
	if env.ConfigCreated {
		// 快照模板 model 块为配置页预填值并进入 config 态（成对写入见 setBootState）。
		e.setBootState(BootConfigNeeded, templateModelFields(cfg.Model))
		return nil
	}
	// 挪自原 Run 尾段：就绪路径的会话 ID 与启动横幅在此一次完成。
	// 横幅先于 BootReady 写入——保证"观察到 Ready ⇒ 横幅已就绪"（TUI 的
	// startupOK gate 依赖此序，否则 ready 态可能空帧一轮）。
	e.newSessionID()
	e.setStartupInfo((*e).startupInfoLines())
	e.setBootState(BootReady, nil)
	return nil
}

// flush 释放上一轮装配的运行时资产后重跑 ⑥–⑪ + newRunner。
// 幂等：不改变语义状态，重复调用只是把资产按当前配置再重建一遍，结果收敛。
// 首次启动配置提交后整条装配路径重跑。session service 的摘要模型配置
// 由动态摘要器在每次摘要时现取（见 assemble.go），热重载不依赖本函数重建。
// 仅可在无回合进行中时调用
// （首次启动的配置页是模态的，天然满足；装配错误由调用方决定呈现方式）。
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
	return e.newRunner()
}

// releaseRuntime 关闭当前运行时资产（nil 安全：首次调用无事可放）。
// 顺序同 Shutdown：先停 taskService（取消并等待在跑的 Worker，它们还在使用
// MCP 工具集与 localexec 作业表），再放 runner 与工具集；worker 原子指针一并
// 清空，防止 flush 间隙的 spawn 拿到引用旧一代资产的实例。
// session service 接口自带 Close（内存/SQLite 实现均满足）。
func (e *Engine) releaseRuntime() {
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
	for _, ts := range e.builtinToolsets {
		ts.Close()
	}
	e.builtinToolsets = nil
	e.builtinTools = nil
	if e.SessionService_p != nil {
		_ = e.SessionService_p.Close() //session.Service 接口自带 Close（内存/SQLite 实现均满足）
		e.SessionService_p = nil
	}
}

// ApplyFirstStartupConfig 接收 TUI 配置页提交的模型配置（yaml 字段名 → 值）：
// 校验 → UpdateModelFields 读-改-写 hyperbot.yaml → flush 整体重跑装配。仅 config 态可调用；
// 成功后引擎进入 ready，TUI 侧横幅与本页关闭由返回值驱动。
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
		// 写回成功但装配失败：引擎已不可用，置终态交给 TUI 任意键退出。
		// 只 setFatal 不驻留：本方法在 TUI 事件循环 goroutine 上调用，驻留会冻死渲染。
		e.setFatal(FatalError, err.Error(), true)
		return err
	}
	e.newSessionID()
	e.setBootState(BootReady, nil) // 成对写：清空预填值 + 推进状态，同一临界区（裸写 firstStartupFields 是数据竞争）
	e.setStartupInfo(e.startupInfoLines())
	return nil
}

// modelFormKeys 配置页可提交的字段白名单（yaml 字段名）。
var modelFormKeys = []string{"model", "baseurl", "apikey", "apitype"}

// validateModelForm 必填与枚举校验；白名单外的键忽略（前向兼容）。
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

// normalizeModelForm 裁剪空白并统一 apitype 小写。
func normalizeModelForm(vals map[string]string) map[string]string {
	out := make(map[string]string, len(vals))
	for _, k := range modelFormKeys {
		out[k] = strings.TrimSpace(vals[k])
	}
	out["apitype"] = strings.ToLower(out["apitype"])
	return out
}

// Run 已删除：原职责全部并入 Init（就绪尾段 + fatal 幂等兜底，见其注释）。
// 启动入口收敛为 boot.go 的 go e.Init()——Init 成功返回即完全就绪。

// absorb 把 bootstrap 检查产物（路径、日志句柄）拷入引擎字段，
// 并上屏启动期收集的非致命提示。运行时对象的装配在 Init 后续步骤完成。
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

// parkWithFatal 已删除：唯一调用点 loadConfig 改为软失败（沿用上一代配置+
// 告警，见 init.go）。goroutine 永久驻留会让 turn 永不结束、输入永久拒绝——
// 对话以整个进程退出收场，比"本轮降级跑在旧配置上"代价大一个量级。
// TUI 运行期的致命路径只剩 ApplyFirstStartupConfig 的 flush 失败：
// setFatal + return（不驻留，TUI 渲染终态），无需 park 形态。

// agentLoop 已删除：输入消费从"常驻循环读 channel"改为"SubmitInput 直通"。
// 它的串行化职责由 SubmitInput 的同步占坑（tryClaimRunning）承接，其余遗留
// 职责各自归位：retry 充值与用户记录在 SubmitInput，会话 ID 与横幅在 Run。

// ── 斜杠命令的后端能力接口（前端注册表见 service/tui/handler.go）──────

// Shutdown /exit 的引擎侧收尾：释放 runner 与 MCP 连接。置终态与退出由前端接管（tea.Quit）。
// taskService 最先关：它会取消并等待在跑的 Worker 退出，之后才能安全关闭
// 它们正在使用的 MCP 工具集与 localexec 作业表。
// ob 最后停：在跑 Worker 的 span 要先 End，尾批 flush 才完整（Stop 自带
// 5s 超时，Langfuse 不可达不会挂住 /exit；失败仅日志）。
func (e *Engine) Shutdown() {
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

// NewConversation /new：重置 SessionID 开新对话。running 时拒绝：
// SessionId 读写无锁，turn 进行中重置是 data race，这里显式兜底。
func (e *Engine) NewConversation() bool {
	if e.isAwaiting() {
		e.setNotice(NoticeWarning, "answer or cancel the pending question first")
		return false
	}
	if e.isRunning() {
		e.setNotice(NoticeWarning, "agent is running, try /new later")
		return false
	}
	(*e).appendTyped(RecSlash, "/new")
	e.newSessionID()
	(*e).setNotice(NoticeNewConversation, "")
	return true
}

// StartGoal /goal <objective>：把 objective 写入当前 session 的 active goal。
// 必须在 Runner.Run 之前调用；running 时拒绝，避免 goal.Start 与在途 invocation
// 各自持有不同 session 快照。objective 为空时由引擎给出 usage notice。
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

// ClearRecords /clear：丢弃全部消息记录（连命令本身也不留痕）。running 拒绝同 NewConversation。
func (e *Engine) ClearRecords() bool {
	if e.isRunning() {
		e.setNotice(NoticeWarning, "agent is running, try /clear later")
		return false
	}
	e.clearRecords()
	e.setNotice(NoticeClear, "")
	return true
}

func (e *Engine) newSessionID() {
	(*(*e).AgentRunner_p).SessionId = uuid.New().String()

}

// startupInfoLines 拼出启动横幅的信息行（label 补齐到 13 列），宽度截断交给 TUI。
// 调用时机在 Init 就绪尾段（newSessionID 之后、BootReady 写入之前），
// 此时 bootstrap/newRunner/newSessionID 均已完成。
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
	// SkillRepo 可能为 nil（loadSkills 忽略了错误），不判空会 panic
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
