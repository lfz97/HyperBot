package gateway

import (
	"errors"
	"fmt"
	"reflect"
	"strings"

	"HyperBot/service/engine"

	"github.com/google/uuid"
)

var errReloadAgentNotFound = errors.New("reload target agent not found")

// updateCatalogLocked 用新配置替换目录快照；被移除、显式传入 evictIDs 或 evictAll=true 命中的运行中引擎
// 转入退役队列等待各自在途轮次结束后关闭，其余未受影响的 Agent 保持原样运行。调用方须持 reloadMu。
func (g *Gateway) updateCatalogLocked(cfg *GatewayConfig, evictIDs []string, evictAll bool) error {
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
// agentID 为空时重载全局配置并驱逐全部 Agent（按需重新惰性启动）；
// agentID 非空时只驱逐该目标 Agent，其余在跑 Agent 保持不变。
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

	var evictIDs []string
	evictAll := true
	_, inNew := cfg.Agents[agentID]
	if agentID != "" {
		evictIDs = []string{agentID}
		evictAll = false
	}

	if err := g.updateCatalogLocked(cfg, evictIDs, evictAll); err != nil {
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

// UpdateConfig 统一处理首次配置与运行期 /config 配置更新；首次启动失败直接返回错误以支持重试，
// 运行期更新按模型变更影响面驱逐受影响 Agent 并在下次使用时按需重建（在途轮次优雅退役，不中断执行，也不重建会话历史）。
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
		g.mu.Unlock()

		cfg, err := g.store.saveModelFields(agentID, vals)
		if err != nil {
			return err
		}
		evictIDs, evictAll := diffModelAffectedAgents(oldCfg, cfg)
		if err := g.updateCatalogLocked(cfg, evictIDs, evictAll); err != nil {
			return err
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
