package gateway

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"HyperBot/service/engine"
	"HyperBot/service/engine/config"

	"github.com/google/uuid"
)

var (
	errReloadAgentNotFound = errors.New("reload target agent not found")
	errAgentsBusy          = errors.New("target agent is running")
)

type agentsBusyError struct {
	ids []string
}

func (e *agentsBusyError) Error() string {
	return fmt.Sprintf("agent is running (%s)", strings.Join(e.ids, ", "))
}

func (e *agentsBusyError) Is(target error) bool {
	return target == errAgentsBusy
}

// busyAgentIDsLocked 返回目标范围内仍有在途运行或会话变更的 AgentID 列表（已去重排序）。
// 调用方须持 g.mu，遵循 g.mu -> room.mu 锁序，不将惰性启动中的空闲槽位视为忙碌。
func (g *Gateway) busyAgentIDsLocked(evictIDs []string, evictAll bool) []string {
	var target map[string]bool
	if !evictAll {
		if len(evictIDs) == 0 {
			return nil
		}
		target = make(map[string]bool, len(evictIDs))
		for _, id := range evictIDs {
			if id = strings.TrimSpace(id); id != "" {
				target[id] = true
			}
		}
		if len(target) == 0 {
			return nil
		}
	}

	seen := make(map[string]bool)
	for key, room := range g.rooms {
		if !evictAll && !target[key.AgentID] {
			continue
		}
		room.mu.Lock()
		busy := room.activeReqID != "" || room.sessionOp
		room.mu.Unlock()
		if busy {
			seen[key.AgentID] = true
		}
	}
	if len(seen) == 0 {
		return nil
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// agentsUsingTargetPreset 预估 UpdateConfig(agentID) 写盘后会受影响的全部 Agent 范围，
// 供写盘前拒绝忙碌中的共享预设修改，避免污染磁盘配置。
func (g *Gateway) rejectBusyAgents(code, cmd string, busy []string) error {
	ids := strings.Join(busy, ", ")
	g.setGlobalNotice(engine.Notice{
		Kind:   engine.NoticeWarning,
		Code:   code,
		Params: map[string]string{"agents": ids},
	})
	return fmt.Errorf("agent is running (%s), try %s later", ids, cmd)
}

// setCatalogLocked 仅替换网关目录快照而不驱逐运行中的 Engine（供新增 Agent 或待 /reload 生效的改盘使用）。
// 调用方须持 reloadMu。
func (g *Gateway) setCatalogLocked(cfg *GatewayConfig) error {
	if cfg == nil {
		return fmt.Errorf("gateway config is nil")
	}
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}
	g.catalog = cfg.Clone()
	g.mu.Unlock()
	return nil
}

// evictAgentsLocked 校验目标与被删除 Agent 均空闲后，删除对应运行槽位并立即关闭其 Engine 实例，
// 同时更新目录快照；后续请求再经惰性启动按新配置拉起。调用方须持 reloadMu。
func (g *Gateway) evictAgentsLocked(cfg *GatewayConfig, evictIDs []string, evictAll bool) error {
	if cfg == nil {
		return fmt.Errorf("gateway config is nil")
	}
	if g.store == nil || g.factory == nil {
		return engine.ErrEngineNotReady
	}

	evict := make(map[string]bool, len(evictIDs))
	for _, id := range evictIDs {
		if id = strings.TrimSpace(id); id != "" {
			evict[id] = true
		}
	}

	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}

	checkAll := evictAll
	var checkIDs []string
	if !checkAll {
		checkIDs = append(checkIDs, evictIDs...)
		for id, slot := range g.agents {
			if slot == nil {
				continue
			}
			if _, stillValid := cfg.Agents[id]; !stillValid {
				checkIDs = append(checkIDs, id)
			}
		}
	}
	if busy := g.busyAgentIDsLocked(checkIDs, checkAll); len(busy) > 0 {
		g.mu.Unlock()
		return &agentsBusyError{ids: busy}
	}

	var toShutdown []Engine
	seen := make(map[Engine]bool)
	for id, slot := range g.agents {
		if slot == nil {
			delete(g.agents, id)
			continue
		}
		_, stillValid := cfg.Agents[id]
		if !stillValid || evictAll || evict[id] {
			if slot.eng != nil && !seen[slot.eng] {
				seen[slot.eng] = true
				toShutdown = append(toShutdown, slot.eng)
			}
			delete(g.agents, id)
		}
	}
	g.catalog = cfg.Clone()
	g.mu.Unlock()

	shutdownEngines(toShutdown)
	return nil
}

// Reload 显式重读磁盘上的 gateway.json 与 agents/ 目录：
// agentID 为空时重载全局配置并重建全部 Agent（任意 Agent 运行中则拒绝）；
// agentID 非空时仅重载该目标 Agent（目标运行中或涉及被删运行中 Agent 时拒绝，其余在跑 Agent 保持不变）。
func (g *Gateway) Reload(agentID string) error {
	if g == nil || g.store == nil || g.factory == nil {
		return engine.ErrEngineNotReady
	}
	agentID = strings.TrimSpace(agentID)

	g.mu.Lock()
	closing := g.closing
	state := g.bootState
	g.mu.Unlock()
	if closing {
		return fmt.Errorf("gateway is closing")
	}
	if state != BootReady {
		g.setGlobalNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "engine_not_ready"})
		return fmt.Errorf("engine is not ready for reload (state=%q)", state)
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	var evictIDs []string
	evictAll := true
	if agentID != "" {
		evictIDs = []string{agentID}
		evictAll = false
	}

	g.mu.Lock()
	busy := g.busyAgentIDsLocked(evictIDs, evictAll)
	g.mu.Unlock()
	if len(busy) > 0 {
		return g.rejectBusyAgents("busy_reload", "/reload", busy)
	}

	var accept func(*GatewayConfig) error
	if agentID != "" {
		accept = func(cfg *GatewayConfig) error {
			if _, inNew := cfg.Agents[agentID]; inNew {
				return nil
			}
			if !g.hasConfiguredAgent(agentID) {
				return errReloadAgentNotFound
			}
			return nil
		}
	}

	cfg, err := g.store.reloadFromDisk(accept)
	if err != nil {
		if errors.Is(err, errReloadAgentNotFound) {
			g.setGlobalNotice(engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   "agent_unknown",
				Params: map[string]string{"id": agentID},
			})
			return fmt.Errorf("agent %q not found", agentID)
		}
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   "config_reload_failed",
			Params: map[string]string{"err": err.Error()},
		})
		return err
	}

	_, inNew := cfg.Agents[agentID]
	if err := g.evictAgentsLocked(cfg, evictIDs, evictAll); err != nil {
		var busyErr *agentsBusyError
		if errors.As(err, &busyErr) {
			return g.rejectBusyAgents("busy_reload", "/reload", busyErr.ids)
		}
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   "config_reload_failed",
			Params: map[string]string{"err": err.Error()},
		})
		return err
	}

	if warnings := g.store.Warnings(); len(warnings) > 0 {
		g.setGlobalNotice(agentIgnoredNotice(warnings))
	} else if agentID != "" && inNew {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeSuccess,
			Code:   "agent_reloaded",
			Params: map[string]string{"id": agentID},
		})
	} else {
		g.setGlobalNotice(engine.Notice{Kind: engine.NoticeSuccess, Code: "config_reloaded"})
	}
	return nil
}

// agentsUsingPreset 返回目录中引用指定模型预设名的全部 AgentID（已排序）。
func agentsUsingPreset(cfg *GatewayConfig, presetName string) []string {
	if cfg == nil {
		return nil
	}
	presetName = strings.TrimSpace(presetName)
	if presetName == "" {
		return nil
	}
	var affected []string
	for id, ag := range cfg.Agents {
		preset := strings.TrimSpace(ag.Model)
		if preset == "" {
			preset = DefaultModelPreset
		}
		if preset == presetName {
			affected = append(affected, id)
		}
	}
	sort.Strings(affected)
	return affected
}

// applyModelUpdateLocked 更新目录快照，并对受影响且已启动的 Agent 仅在进程内调用 Engine.UpdateModel
// 热换 LLMAgent 与模型快照（不重建 Runner、不杀 MCP、不断 localexec 作业）；
// 正在惰性启动中的槽位直接移出映射（旧启动完成后自动丢弃），已从目录消失且空闲的 Agent 立即关闭。调用方须持 reloadMu。
func (g *Gateway) applyModelUpdateLocked(cfg *GatewayConfig, affectedIDs []string) error {
	if cfg == nil {
		return fmt.Errorf("gateway config is nil")
	}
	if g.store == nil || g.factory == nil {
		return engine.ErrEngineNotReady
	}

	type hotTarget struct {
		id    string
		eng   Engine
		model config.Model
	}
	var targets []hotTarget
	var toShutdown []Engine

	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}

	// 清理本次目录同步中已消失且空闲的 Agent 槽位
	seenShutdown := make(map[Engine]bool)
	for id, slot := range g.agents {
		if slot == nil {
			delete(g.agents, id)
			continue
		}
		if _, stillValid := cfg.Agents[id]; !stillValid {
			if slot.eng != nil && !seenShutdown[slot.eng] {
				seenShutdown[slot.eng] = true
				toShutdown = append(toShutdown, slot.eng)
			}
			delete(g.agents, id)
		}
	}

	g.catalog = cfg.Clone()
	seen := make(map[string]bool, len(affectedIDs))
	for _, id := range affectedIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ag, ok := cfg.Agents[id]
		if !ok {
			continue
		}
		presetName := strings.TrimSpace(ag.Model)
		if presetName == "" {
			presetName = DefaultModelPreset
		}
		mdl, ok := cfg.Models[presetName]
		if !ok {
			continue
		}
		slot := g.agents[id]
		if slot == nil {
			continue
		}
		if slot.starting != nil {
			delete(g.agents, id)
			continue
		}
		if slot.eng != nil {
			targets = append(targets, hotTarget{
				id:    id,
				eng:   slot.eng,
				model: cloneModel(mdl),
			})
		}
	}
	g.mu.Unlock()

	shutdownEngines(toShutdown)

	var firstErr error
	for _, tgt := range targets {
		info, err := tgt.eng.UpdateModel(tgt.model)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			// 兜底：若热换异常，驱逐该槽位保证下次使用从干净状态重建
			_ = g.evictAgentsLocked(cfg, []string{tgt.id}, false)
			continue
		}
		g.mu.Lock()
		if slot := g.agents[tgt.id]; slot != nil && slot.eng == tgt.eng {
			slot.info = info
			slot.startFailed = false
		}
		g.mu.Unlock()
	}
	return firstErr
}

// SwitchModel 将指定 Agent 切换到已有模型预设：校验空闲后原子写回 agents/<id>/agent.json，
// 并对已启动的 Engine 原地热换模型层（不重建 Runner、不断 MCP 与 localexec）。
func (g *Gateway) SwitchModel(agentID, preset string) error {
	if g == nil || g.store == nil || g.factory == nil {
		return engine.ErrEngineNotReady
	}
	agentID = strings.TrimSpace(agentID)
	preset = strings.TrimSpace(preset)
	if agentID == "" {
		return fmt.Errorf("agent id is required")
	}
	if preset == "" {
		return fmt.Errorf("model preset is required")
	}

	g.mu.Lock()
	closing := g.closing
	state := g.bootState
	g.mu.Unlock()
	if closing {
		return fmt.Errorf("gateway is closing")
	}
	if state != BootReady {
		g.setGlobalNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "engine_not_ready"})
		return fmt.Errorf("engine is not ready for model switch (state=%q)", state)
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	g.mu.Lock()
	cfg := g.catalog.Clone()
	busy := g.busyAgentIDsLocked([]string{agentID}, false)
	g.mu.Unlock()

	if len(busy) > 0 {
		return g.rejectBusyAgents("busy_model", "/model", busy)
	}
	if cfg == nil {
		return engine.ErrEngineNotReady
	}
	ag, ok := cfg.Agents[agentID]
	if !ok {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   "agent_unknown",
			Params: map[string]string{"id": agentID},
		})
		return fmt.Errorf("agent %q not found", agentID)
	}
	mdl, ok := cfg.Models[preset]
	if !ok {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   "model_unknown",
			Params: map[string]string{"preset": preset},
		})
		return fmt.Errorf("unknown model preset %q", preset)
	}

	curPreset := strings.TrimSpace(ag.Model)
	if curPreset == "" {
		curPreset = DefaultModelPreset
	}
	if curPreset == preset {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeSuccess,
			Code:   "model_switched",
			Params: map[string]string{"preset": preset, "model": mdl.Model},
		})
		return nil
	}

	updated, err := g.store.PatchAgent(agentID, func(a *AgentConfig) error {
		a.Model = preset
		return nil
	})
	if err != nil {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   "model_switch_failed",
			Params: map[string]string{"err": err.Error()},
		})
		return err
	}
	if err := g.applyModelUpdateLocked(updated, []string{agentID}); err != nil {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   "model_switch_failed",
			Params: map[string]string{"err": err.Error()},
		})
		return err
	}
	g.setGlobalNotice(engine.Notice{
		Kind:   engine.NoticeSuccess,
		Code:   "model_switched",
		Params: map[string]string{"preset": preset, "model": updated.Models[preset].Model},
	})
	return nil
}

// SaveModelPreset 在运行期新增或编辑 gateway.json 中的具名模型预设：
// isNew=true 时校验不重名、写入 gateway.json，并自动把 agentID 切换到该新预设且原地热换；
// isNew=false 时校验所有引用该预设的 Agent 空闲，更新 gateway.json 并对受影响已启动 Agent 原地热换。
func (g *Gateway) SaveModelPreset(agentID, preset string, vals map[string]string, isNew bool) error {
	if g == nil || g.store == nil || g.factory == nil {
		return engine.ErrEngineNotReady
	}
	agentID = strings.TrimSpace(agentID)
	preset = strings.TrimSpace(preset)

	g.mu.Lock()
	closing := g.closing
	state := g.bootState
	g.mu.Unlock()
	if closing {
		return fmt.Errorf("gateway is closing")
	}
	if state != BootReady {
		return fmt.Errorf("engine is not ready for model update (state=%q)", state)
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	g.mu.Lock()
	oldCfg := g.catalog.Clone()
	var checkBusyIDs []string
	if isNew {
		if agentID != "" {
			checkBusyIDs = []string{agentID}
		}
	} else {
		checkBusyIDs = agentsUsingPreset(oldCfg, preset)
	}
	busy := g.busyAgentIDsLocked(checkBusyIDs, false)
	g.mu.Unlock()

	if len(busy) > 0 {
		return g.rejectBusyAgents("busy_model", "/model", busy)
	}

	if isNew {
		if oldCfg != nil && agentID != "" && len(oldCfg.Agents) > 0 {
			if _, ok := oldCfg.Agents[agentID]; !ok {
				return fmt.Errorf("agent %q not found", agentID)
			}
		}
		cfg, err := g.store.saveModelPreset(preset, vals, presetSaveCreate)
		if err != nil {
			return err
		}
		finalCfg := cfg
		var affected []string
		if agentID != "" {
			if _, ok := cfg.Agents[agentID]; ok {
				patched, err := g.store.PatchAgent(agentID, func(a *AgentConfig) error {
					a.Model = preset
					return nil
				})
				if err != nil {
					return err
				}
				finalCfg = patched
				affected = []string{agentID}
			}
		}
		if err := g.applyModelUpdateLocked(finalCfg, affected); err != nil {
			return err
		}
		if warnings := g.store.Warnings(); len(warnings) > 0 {
			g.setGlobalNotice(agentIgnoredNotice(warnings))
		} else {
			g.setGlobalNotice(engine.Notice{
				Kind:   engine.NoticeSuccess,
				Code:   "model_added",
				Params: map[string]string{"preset": preset, "model": finalCfg.Models[preset].Model},
			})
		}
		return nil
	}

	cfg, err := g.store.saveModelPreset(preset, vals, presetSaveUpdate)
	if err != nil {
		return err
	}
	affected := agentsUsingPreset(cfg, preset)
	if err := g.applyModelUpdateLocked(cfg, affected); err != nil {
		return err
	}
	if warnings := g.store.Warnings(); len(warnings) > 0 {
		g.setGlobalNotice(agentIgnoredNotice(warnings))
	} else {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeSuccess,
			Code:   "model_updated",
			Params: map[string]string{"preset": preset, "model": cfg.Models[preset].Model},
		})
	}
	return nil
}

// UpdateConfig 仅处理首次启动引导期（BootConfigNeeded）的模型初始化，写入预设并进入 BootReady；
// 运行期模型切换与编辑统一经 /model（SwitchModel / SaveModelPreset）处理。
func (g *Gateway) UpdateConfig(_ string, vals map[string]string) error {
	if g.store == nil {
		return engine.ErrEngineNotReady
	}
	g.mu.Lock()
	state := g.bootState
	g.mu.Unlock()
	if state != BootConfigNeeded {
		return fmt.Errorf("initial setup only (state=%q); use /model at runtime", state)
	}

	preset := DefaultModelPreset
	if snap := g.store.Snapshot(); snap != nil && len(snap.Models) > 0 {
		preset = defaultModelPresetFor(snap.Models)
	}
	cfg, err := g.store.saveModelPreset(preset, vals, presetSaveUpsert)
	if err != nil {
		return err
	}
	notices := append([]engine.Notice(nil), g.initialNotices...)
	if warnings := g.store.Warnings(); len(warnings) > 0 {
		notices = append(notices, agentIgnoredNotice(warnings))
	}
	return g.loadAgents(cfg, notices)
}

// CreateAgent 按名称派生合法 ID、校验并在 agents/<id>/agent.json 原子落盘后更新网关目录（永不覆盖已存在文件）。
func (g *Gateway) CreateAgent(name string) (string, error) {
	if g == nil || g.store == nil {
		return "", engine.ErrEngineNotReady
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("agent name is required")
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return "", fmt.Errorf("gateway is closing")
	}
	state := g.bootState
	catalog := g.catalog.Clone()
	g.mu.Unlock()

	if state != BootReady || catalog == nil {
		return "", fmt.Errorf("engine is not ready to create agent (state=%q)", state)
	}

	preset := defaultModelPresetFor(catalog.Models)
	id := deriveAgentID(name)
	updated, err := g.store.CreateAgent(id, AgentConfig{Name: name, Model: preset}, "", "", "")
	if err != nil {
		return "", err
	}
	if err := g.setCatalogLocked(updated); err != nil {
		return "", fmt.Errorf("agent %q persisted but failed to register: %w", id, err)
	}
	return id, nil
}

func deriveAgentID(name string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_':
			b.WriteRune(r)
			lastDash = false
		case r == '-' || r == ' ' || r == '\t' || r == '.' || r == '/':
			if b.Len() > 0 && !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	id := strings.Trim(b.String(), "-_")
	if len(id) > 32 {
		id = strings.Trim(id[:32], "-_")
	}
	if !agentIDPattern.MatchString(id) {
		return "agent-" + uuid.NewString()[:8]
	}
	return id
}
