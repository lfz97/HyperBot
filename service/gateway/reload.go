package gateway

import (
	"errors"
	"fmt"
	"reflect"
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
func agentsUsingTargetPreset(cfg *GatewayConfig, agentID string) ([]string, bool) {
	if cfg == nil {
		return nil, true
	}
	agentID = strings.TrimSpace(agentID)
	var targetPreset string
	if agentID == "" {
		targetPreset = defaultPresetForEmptyTarget(cfg, cfg.Agents)
	} else if ag, ok := cfg.Agents[agentID]; ok {
		targetPreset = strings.TrimSpace(ag.Model)
		if targetPreset == "" {
			targetPreset = DefaultModelPreset
		}
	} else if len(cfg.Agents) > 0 {
		// 未知 Agent 交由后续 saveModelFields 返回明确错误，不误拦其他运行中预设。
		return []string{agentID}, false
	} else {
		return nil, false
	}

	seen := make(map[string]bool)
	var affected []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			affected = append(affected, id)
		}
	}
	if agentID != "" {
		add(agentID)
	}
	for id, ag := range cfg.Agents {
		preset := strings.TrimSpace(ag.Model)
		if preset == "" {
			preset = DefaultModelPreset
		}
		if preset == targetPreset {
			add(id)
		}
	}
	sort.Strings(affected)
	return affected, false
}

func (g *Gateway) rejectBusyAgents(code, cmd string, busy []string) error {
	ids := strings.Join(busy, ", ")
	g.setGlobalNotice(engine.Notice{
		Kind:   engine.NoticeWarning,
		Code:   code,
		Params: map[string]string{"agents": ids},
	})
	return fmt.Errorf("agent is running (%s), try %s later", ids, cmd)
}

// updateCatalogLocked 用新配置替换目录快照；被移除、显式传入 evictIDs 或 evictAll=true 命中的运行中引擎
// 转入退役队列等待各自在途轮次结束后关闭，其余未受影响的 Agent 保持原样运行。调用方须持 reloadMu。
func (g *Gateway) updateCatalogLocked(cfg *GatewayConfig, evictIDs []string, evictAll bool) error {
	return g.updateCatalogGuardedLocked(cfg, evictIDs, evictAll, false)
}

func (g *Gateway) updateCatalogGuardedLocked(cfg *GatewayConfig, evictIDs []string, evictAll bool, rejectBusy bool) error {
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
	if rejectBusy {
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
	}

	var replaced []retiredEngine
	retiredSet := make(map[Engine]bool)
	for id, slot := range g.agents {
		if slot == nil {
			delete(g.agents, id)
			continue
		}
		_, stillValid := cfg.Agents[id]
		if !stillValid || evictAll || evict[id] {
			eng := slot.eng
			slot.eng = nil
			slot.info = engine.RuntimeInfo{}
			slot.startFailed = ""
			slot.gen++
			if eng != nil && !retiredSet[eng] {
				retiredSet[eng] = true
				replaced = append(replaced, retiredEngine{eng: eng, agentID: id})
			}
			if !stillValid && slot.starting == nil {
				delete(g.agents, id)
			}
		}
	}

	g.catalog = cfg.Clone()
	g.retired = append(g.retired, replaced...)
	toShutdown := g.takeIdleRetiredLocked()
	g.mu.Unlock()

	shutdownEngines(toShutdown)
	return nil
}

// takeIdleRetiredLocked 按具体 Engine 实例指针与会话操作状态判定退役回收：即使同 agentID 已切到新实例上运行，
// 旧实例只要自己的全部在途 turn 与 sessionOp 结束就会被立刻释放。调用方须持 g.mu，Shutdown 在锁外执行。
func (g *Gateway) takeIdleRetiredLocked() []Engine {
	if len(g.retired) == 0 {
		return nil
	}
	busyEngines := make(map[Engine]bool)
	busyOpAgentIDs := make(map[string]bool)
	for key, room := range g.rooms {
		room.mu.Lock()
		activeEng := room.activeEng
		busyOp := room.sessionOp
		room.mu.Unlock()
		if activeEng != nil {
			busyEngines[activeEng] = true
		}
		if busyOp {
			busyOpAgentIDs[key.AgentID] = true
			if cur := g.activeEngineLocked(key.AgentID); cur != nil {
				busyEngines[cur] = true
			}
		}
	}
	var ready []Engine
	kept := g.retired[:0]
	for _, r := range g.retired {
		if r.eng == nil {
			continue
		}
		if busyEngines[r.eng] || busyOpAgentIDs[r.agentID] {
			kept = append(kept, r)
			continue
		}
		ready = append(ready, r.eng)
	}
	g.retired = kept
	return ready
}

// reapRetired 在锁外关闭已空闲的退役实例（每轮 Submit/sessionOp 收尾与配置重载后调用）。
func (g *Gateway) reapRetired() {
	g.mu.Lock()
	ready := g.takeIdleRetiredLocked()
	g.mu.Unlock()
	shutdownEngines(ready)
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
	if err := g.updateCatalogGuardedLocked(cfg, evictIDs, evictAll, true); err != nil {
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
// 正在惰性启动中的槽位递增 gen 重试，已从目录消失的 Agent 仍走退役回收。调用方须持 reloadMu。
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
	var replaced []retiredEngine
	var toShutdown []Engine

	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}

	// 清理本次磁盘同步中已消失的 Agent 槽位
	retiredSet := make(map[Engine]bool)
	for id, slot := range g.agents {
		if slot == nil {
			delete(g.agents, id)
			continue
		}
		if _, stillValid := cfg.Agents[id]; !stillValid {
			eng := slot.eng
			slot.eng = nil
			slot.info = engine.RuntimeInfo{}
			slot.startFailed = ""
			slot.gen++
			if eng != nil && !retiredSet[eng] {
				retiredSet[eng] = true
				replaced = append(replaced, retiredEngine{eng: eng, agentID: id})
			}
			if slot.starting == nil {
				delete(g.agents, id)
			}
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
			slot.gen++
		}
		if slot.eng != nil {
			targets = append(targets, hotTarget{
				id:    id,
				eng:   slot.eng,
				model: cloneModel(mdl),
			})
		}
	}

	if len(replaced) > 0 {
		g.retired = append(g.retired, replaced...)
		toShutdown = g.takeIdleRetiredLocked()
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
			_ = g.updateCatalogLocked(cfg, []string{tgt.id}, false)
			continue
		}
		g.mu.Lock()
		if slot := g.agents[tgt.id]; slot != nil && slot.eng == tgt.eng {
			slot.info = info
			slot.startFailed = ""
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

// UpdateConfig 统一处理首次配置与运行期模型配置更新；首次启动失败直接返回错误以支持重试，
// 运行期若目标 Agent 或共享同一模型预设的同级 Agent 正在运行则拒绝修改，否则原地热换受影响 Agent。
func (g *Gateway) UpdateConfig(agentID string, vals map[string]string) error {
	if g.store == nil {
		return engine.ErrEngineNotReady
	}
	agentID = strings.TrimSpace(agentID)
	g.mu.Lock()
	state := g.bootState
	g.mu.Unlock()

	switch state {
	case BootConfigNeeded:
		cfg, err := g.store.saveModelFields(agentID, vals)
		if err != nil {
			return err
		}
		notices := append([]engine.Notice(nil), g.initialNotices...)
		if warnings := g.store.Warnings(); len(warnings) > 0 {
			notices = append(notices, agentIgnoredNotice(warnings))
		}
		return g.loadAgents(cfg, notices)

	case BootReady:
		g.reloadMu.Lock()
		defer g.reloadMu.Unlock()

		g.mu.Lock()
		oldCfg := g.catalog.Clone()
		preEvictIDs, preEvictAll := agentsUsingTargetPreset(oldCfg, agentID)
		busy := g.busyAgentIDsLocked(preEvictIDs, preEvictAll)
		g.mu.Unlock()
		if len(busy) > 0 {
			return g.rejectBusyAgents("busy_config", "/model", busy)
		}

		cfg, err := g.store.saveModelFields(agentID, vals)
		if err != nil {
			return err
		}
		affectedIDs, evictAll := diffModelAffectedAgents(oldCfg, cfg)
		if evictAll {
			if err := g.updateCatalogLocked(cfg, affectedIDs, true); err != nil {
				return err
			}
		} else {
			if err := g.applyModelUpdateLocked(cfg, affectedIDs); err != nil {
				return err
			}
		}
		if warnings := g.store.Warnings(); len(warnings) > 0 {
			g.setGlobalNotice(agentIgnoredNotice(warnings))
		} else {
			g.setGlobalNotice(engine.Notice{Kind: engine.NoticeSuccess, Code: "config_updated"})
		}
		return nil

	default:
		return fmt.Errorf("engine is not ready for config update (state=%q)", state)
	}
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
	if err := g.updateCatalogLocked(updated, nil, false); err != nil {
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

func diffModelAffectedAgents(oldCfg, newCfg *GatewayConfig) ([]string, bool) {
	if oldCfg == nil || newCfg == nil {
		return nil, true
	}
	changedModels := make(map[string]bool)
	for name, newM := range newCfg.Models {
		oldM, ok := oldCfg.Models[name]
		if !ok || !reflect.DeepEqual(oldM, newM) {
			changedModels[name] = true
		}
	}
	for name := range oldCfg.Models {
		if _, ok := newCfg.Models[name]; !ok {
			changedModels[name] = true
		}
	}

	seen := make(map[string]bool)
	var affected []string
	add := func(id string) {
		if !seen[id] {
			seen[id] = true
			affected = append(affected, id)
		}
	}
	for id, newAg := range newCfg.Agents {
		oldAg, ok := oldCfg.Agents[id]
		if !ok || !reflect.DeepEqual(oldAg, newAg) || changedModels[oldAg.Model] || changedModels[newAg.Model] {
			add(id)
		}
	}
	for id := range oldCfg.Agents {
		if _, ok := newCfg.Agents[id]; !ok {
			add(id)
		}
	}
	return affected, false
}
