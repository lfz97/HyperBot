package gateway

import (
	"fmt"
	"slices"
	"strings"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"

	"github.com/google/uuid"
)

func (g *Gateway) setModelPresetNotice(code, preset, modelName string) {
	if warnings := g.store.Warnings(); len(warnings) > 0 {
		g.setGlobalNotice(agentIgnoredNotice(warnings))
		return
	}
	g.setGlobalNotice(engine.Notice{
		Kind:   engine.NoticeSuccess,
		Code:   code,
		Params: map[string]string{"preset": preset, "model": modelName},
	})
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
		if ag.modelPreset() == presetName {
			affected = append(affected, id)
		}
	}
	slices.Sort(affected)
	return affected
}

// applyModelUpdateLocked 更新目录快照，并对受影响且已启动的 Agent 仅在进程内调用 Engine.UpdateModel
// 热换 LLMAgent 与模型快照（不重建 Runner、不杀 MCP、不断 localexec 作业）；
// 正在惰性启动中的槽位直接移出映射（旧启动完成后自动丢弃），已从目录消失且空闲的 Agent 立即关闭。调用方须持 reloadMu。
func (g *Gateway) applyModelUpdateLocked(cfg *GatewayConfig, affectedIDs []string) error {
	type hotTarget struct {
		id    string
		eng   Engine
		model config.Model
	}
	var targets []hotTarget

	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}

	// 清理本次目录同步中已消失且空闲的 Agent 槽位
	toShutdown := g.evictMatchingAgentsLocked(func(id string) bool {
		_, stillValid := cfg.Agents[id]
		return !stillValid
	})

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
		mdl, ok := cfg.Models[ag.modelPreset()]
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
				model: mdl,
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
	g.publishEvent(api.GatewayEvent{Type: api.EventCatalog})
	return firstErr
}

// SwitchModel 将指定 Agent 切换到已有模型预设：校验空闲后原子写回 agents/<id>/agent.json，
// 并对已启动的 Engine 原地热换模型层（不重建 Runner、不断 MCP 与 localexec）。
func (g *Gateway) SwitchModel(agentID, preset string) error {
	agentID = strings.TrimSpace(agentID)
	preset = strings.TrimSpace(preset)
	if agentID == "" {
		return fmt.Errorf("agent id is required")
	}
	if preset == "" {
		return fmt.Errorf("model preset is required")
	}

	if err := g.requireReady("model switch", true); err != nil {
		return err
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	g.mu.Lock()
	cfg := g.catalog
	busy := g.busyAgentIDsLocked([]string{agentID}, false)
	g.mu.Unlock()

	if len(busy) > 0 {
		return g.rejectBusyAgents(api.NoticeCodeBusyModel, "/model", busy)
	}
	ag, ok := cfg.Agents[agentID]
	if !ok {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   api.NoticeCodeAgentUnknown,
			Params: map[string]string{"id": agentID},
		})
		return fmt.Errorf("agent %q not found", agentID)
	}
	mdl, ok := cfg.Models[preset]
	if !ok {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   api.NoticeCodeModelUnknown,
			Params: map[string]string{"preset": preset},
		})
		return fmt.Errorf("unknown model preset %q", preset)
	}

	if ag.modelPreset() == preset {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeSuccess,
			Code:   api.NoticeCodeModelSwitched,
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
			Code:   api.NoticeCodeModelSwitchFailed,
			Params: map[string]string{"err": err.Error()},
		})
		return err
	}
	if err := g.applyModelUpdateLocked(updated, []string{agentID}); err != nil {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   api.NoticeCodeModelSwitchFailed,
			Params: map[string]string{"err": err.Error()},
		})
		return err
	}
	g.setGlobalNotice(engine.Notice{
		Kind:   engine.NoticeSuccess,
		Code:   api.NoticeCodeModelSwitched,
		Params: map[string]string{"preset": preset, "model": updated.Models[preset].Model},
	})
	return nil
}

// SaveModelPreset 在运行期新增或编辑 gateway.json 中的具名模型预设：
// isNew=true 时校验不重名、写入 gateway.json，并自动把 agentID 切换到该新预设且原地热换；
// isNew=false 时校验所有引用该预设的 Agent 空闲，更新 gateway.json 并对受影响已启动 Agent 原地热换。
func (g *Gateway) SaveModelPreset(agentID, preset string, vals map[string]string, isNew bool) error {
	agentID = strings.TrimSpace(agentID)
	preset = strings.TrimSpace(preset)

	if err := g.requireReady("model update", false); err != nil {
		return err
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	g.mu.Lock()
	oldCfg := g.catalog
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
		return g.rejectBusyAgents(api.NoticeCodeBusyModel, "/model", busy)
	}

	if isNew {
		if agentID != "" && len(oldCfg.Agents) > 0 {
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
		g.setModelPresetNotice(api.NoticeCodeModelAdded, preset, finalCfg.Models[preset].Model)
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
	g.setModelPresetNotice(api.NoticeCodeModelUpdated, preset, cfg.Models[preset].Model)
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
	if state != api.BootConfigNeeded {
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
	if g.store == nil {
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
	catalog := g.catalog
	g.mu.Unlock()

	if state != api.BootReady {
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
