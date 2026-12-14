package engine

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/observability"

	"github.com/google/uuid"
	goalext "trpc.group/trpc-go/trpc-agent-go/agent/extension/goal"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

// turnShutdownTimeout 是 Shutdown 等待在途 run goroutine 退出的上限。
const turnShutdownTimeout = 2 * time.Second

// GetEngineService 创建尚未初始化的纯执行内核实例。
func GetEngineService(name string) *Engine {
	sink := &sinkHolder{}
	runtime := &runtimeState{
		agentName:     name,
		sink:          sink,
		builtinSkills: mustLoadBuiltinSkills(),
	}
	runs := newRunRegistry()
	return &Engine{runtime: runtime, runs: runs, prepare: runtime.refresh}
}

// Prepare 检查目录、重定向日志并探测配置文件是否存在（不创建默认配置、不启动运行时）。
func (e *Engine) Prepare() (hasConfig bool, notices []Notice, err error) {
	env, err := Check()
	if err != nil {
		return false, nil, err
	}
	notices = e.runtime.absorb(env)
	e.prepared.Store(true)
	e.ready.Store(false)
	return env.ConfigExists, notices, nil
}

// ModelFields 返回当前生效配置的 7 项模型表单字段；未就绪或无配置时回退内存模板。
func (e *Engine) ModelFields() map[string]string {
	var cfg *config.Config
	if snap := e.runtime.config.snapshot(); snap != nil {
		cfg = snap
	} else if e.runtime.hyperBotConfigPath != "" {
		if loaded, err := config.LoadConfig(e.runtime.hyperBotConfigPath); err == nil {
			cfg = loaded
		}
	}
	if cfg == nil {
		cfg, _ = config.LoadTemplate()
	}
	if cfg == nil {
		return map[string]string{}
	}
	m := cfg.Model
	return map[string]string{
		"model":            m.Model,
		"baseurl":          m.BaseURL,
		"apikey":           m.APIKey,
		"apitype":          m.APIType,
		"contextwindow":    strconv.Itoa(m.ContextWindow),
		"reasoning_effort": m.ReasoningEffort,
		"vision":           strconv.FormatBool(m.Vision),
	}
}

// SaveConfig 校验表单值并保存配置文件（首次创建与运行期覆盖共用同一入口）。
func (e *Engine) SaveConfig(vals map[string]string) error {
	if !e.prepared.Load() || e.runtime.hyperBotConfigPath == "" {
		return ErrEngineNotReady
	}
	return config.SaveModelFields(e.runtime.hyperBotConfigPath, uuid.New().String(), vals)
}

// RefreshConfig 在就绪态下热重载配置、MCP 工具集、技能并重建 Worker（保留会话历史）。
func (e *Engine) RefreshConfig(ctx context.Context) (RuntimeInfo, error) {
	if !e.ready.Load() {
		return RuntimeInfo{}, ErrEngineNotReady
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := e.runtime.refresh(ctx); err != nil {
		return RuntimeInfo{}, err
	}
	return e.runtime.runtimeInfo(), nil
}

// Start 完成配置加载、运行时装配与可观测性启动，并置就绪态。
func (e *Engine) Start() (RuntimeInfo, []Notice, error) {
	if !e.prepared.Load() {
		return RuntimeInfo{}, nil, ErrEngineNotReady
	}
	notices, err := e.runtime.flush()
	if err != nil {
		return RuntimeInfo{}, notices, err
	}
	if cfg := e.runtime.config.snapshot(); cfg != nil && e.runtime.observer == nil && cfg.Observability.Enabled {
		notices = append(notices, e.runtime.startObservability(cfg.Observability)...)
	}
	e.ready.Store(true)
	return e.runtime.runtimeInfo(), notices, nil
}

func (r *runtimeState) startObservability(obs config.Observability) []Notice {
	ob := observability.NewObservabilityService(observability.ServiceType(obs.Service), obs.Public, obs.Secret, obs.Host, obs.Insecure)
	if ob == nil {
		return []Notice{{
			Kind:   NoticeWarning,
			Code:   "obs_unsupported",
			Params: map[string]string{"service": obs.Service},
			SetAt:  time.Now(),
		}}
	}
	if err := ob.Start(); err != nil {
		// 观测后端启动失败仅告警降级，不阻断主流程
		return []Notice{{
			Kind:   NoticeWarning,
			Code:   "obs_start_failed",
			Params: map[string]string{"err": err.Error()},
			SetAt:  time.Now(),
		}}
	}
	r.observer = ob
	return []Notice{{
		Kind:  NoticeSuccess,
		Code:  "obs_enabled",
		SetAt: time.Now(),
	}}
}

// flush 是 Engine 对运行时装配的门面入口。
func (e *Engine) flush() ([]Notice, error) { return e.runtime.flush() }

// flush 释放现有运行时资源并按当前配置重新装配。
func (r *runtimeState) flush() ([]Notice, error) {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()

	r.releaseRuntime()
	if err := r.assembleConfig(); err != nil {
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
	return notices, nil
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
	r.assetsMu.Unlock()
	r.builtinToolsets = nil
	r.workerToolsets = nil
	r.builtinTools = nil
	r.sessionService = nil
	r.memoryService = nil
}

// absorb 接收启动检查产出的路径、日志句柄，并返回启动提示列表。
func (r *runtimeState) absorb(env *BootEnv) []Notice {
	r.cwd = env.CWD
	r.exeDir = env.ExeDir
	r.configFolderPath = env.ConfigFolderPath
	r.hyperBotConfigPath = env.HyperBotConfigPath
	r.skillFolderPath = env.SkillFolderPath
	r.frameworkLogFile = env.LogFile
	var notices []Notice
	for _, n := range env.Notices {
		notices = append(notices, Notice{Kind: n.Kind, Code: n.Code, SetAt: time.Now()})
	}
	return notices
}

// Shutdown 幂等：先取消并等待全部在途 run，再关闭运行时、可观测服务与日志。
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

// StartGoal 为指定会话设置活动目标。
func (e *Engine) StartGoal(ctx context.Context, sessionID, objective string) error {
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
		AppName:   e.runtime.agentName,
		UserID:    cfg.User.UserID,
		SessionID: sessionID,
	}
	_, err := goalext.Start(ctx, e.runtime.sessionService, key, objective)
	return err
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
		CWD:           r.cwd,
		Tools:         len(r.builtinTools) + len(r.builtinToolsets),
		Skills:        skills,
		MCP:           len(mcps),
	}
}
