package gateway

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"HyperBot/service/api"
	"HyperBot/service/engine"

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
func agentsUsingPreset(cfg *GatewayConfig, preset string) []string {
	if cfg == nil {
		return nil
	}
	preset = strings.TrimSpace(preset)
	if preset == "" {
		return nil
	}
	var affected []string
	for id, ag := range cfg.Agents {
		if ag.modelPreset() == preset {
			affected = append(affected, id)
		}
	}
	slices.Sort(affected)
	return affected
}

// SwitchModel 将指定 Agent 切换到已有模型预设：校验空闲后原子写回 agents/<id>/agent.json，
// 并经 evictAgentsLocked 驱逐旧轻壳（池化 localexec 与未变 MCP 在后续重建时原样复用）。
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
			Params: map[string]string{api.NoticeParamAgentID: agentID},
		})
		return fmt.Errorf("agent %q not found", agentID)
	}
	modelCfg, ok := cfg.Models[preset]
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
			Params: map[string]string{"preset": preset, "model": modelCfg.Model},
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
	if err := g.evictAgentsLocked(updated, []string{agentID}, false); err != nil {
		var busyErr *agentsBusyError
		if errors.As(err, &busyErr) {
			return g.rejectBusyAgents(api.NoticeCodeBusyModel, "/model", busyErr.ids)
		}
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
// isNew=true 时校验不重名、在单次目录扫描内写入 gateway.json 并绑定到 agentID，随后驱逐受影响轻壳；
// isNew=false 时校验所有引用该预设的 Agent 空闲，更新 gateway.json 并驱逐受影响轻壳。
// 池化 localexec 与未变 MCP 在后续重建时原样复用。
func (g *Gateway) SaveModelPreset(agentID, preset string, fields map[string]string, isNew bool) error {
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
		finalCfg, bound, err := g.store.saveModelPresetAndBindAgent(preset, fields, agentID)
		if err != nil {
			return err
		}
		var affected []string
		if bound {
			affected = []string{agentID}
		}
		if err := g.evictAgentsLocked(finalCfg, affected, false); err != nil {
			var busyErr *agentsBusyError
			if errors.As(err, &busyErr) {
				return g.rejectBusyAgents(api.NoticeCodeBusyModel, "/model", busyErr.ids)
			}
			return err
		}
		g.setModelPresetNotice(api.NoticeCodeModelAdded, preset, finalCfg.Models[preset].Model)
		return nil
	}

	cfg, err := g.store.saveModelPreset(preset, fields, presetSaveUpdate)
	if err != nil {
		return err
	}
	affected := agentsUsingPreset(cfg, preset)
	if err := g.evictAgentsLocked(cfg, affected, false); err != nil {
		var busyErr *agentsBusyError
		if errors.As(err, &busyErr) {
			return g.rejectBusyAgents(api.NoticeCodeBusyModel, "/model", busyErr.ids)
		}
		return err
	}
	g.setModelPresetNotice(api.NoticeCodeModelUpdated, preset, cfg.Models[preset].Model)
	return nil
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
	ready := g.ready
	catalog := g.catalog
	g.mu.Unlock()

	if !ready {
		return "", fmt.Errorf("engine is not ready to create agent")
	}
	if catalog == nil || len(catalog.Models) == 0 {
		return "", fmt.Errorf("no model configured yet; run /model to add one first")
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
	if !api.IsValidAgentID(id) {
		return "agent-" + uuid.NewString()[:8]
	}
	return id
}
