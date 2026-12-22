package gateway

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/logx"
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
	return slices.Sorted(maps.Keys(seen))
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

func (g *Gateway) requireReady(op string, notify bool) error {
	g.mu.Lock()
	closing := g.closing
	state := g.bootState
	g.mu.Unlock()
	if closing {
		return fmt.Errorf("gateway is closing")
	}
	if state != api.BootReady {
		if notify {
			g.setGlobalNotice(engine.Notice{Kind: engine.NoticeWarning, Code: api.NoticeCodeEngineNotReady})
		}
		return fmt.Errorf("engine is not ready for %s (state=%q)", op, state)
	}
	return nil
}

func (g *Gateway) evictMatchingAgentsLocked(match func(id string) bool) []Engine {
	var toShutdown []Engine
	for id, slot := range g.agents {
		if match(id) {
			if slot.eng != nil {
				toShutdown = append(toShutdown, slot.eng)
			}
			delete(g.agents, id)
		}
	}
	return toShutdown
}

// setCatalogLocked 仅替换网关目录快照而不驱逐运行中的 Engine（供新增 Agent 或待 /reload 生效的改盘使用）。
// 调用方须持 reloadMu。
func (g *Gateway) setCatalogLocked(cfg *GatewayConfig) error {
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}
	g.catalog = cfg.Clone()
	dispatch := g.enqueueEventLocked(api.GatewayEvent{Type: api.EventCatalog})
	g.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
	return nil
}

// evictAgentsLocked 校验目标与被删除 Agent 均空闲后，删除对应运行槽位并立即关闭其 Engine 实例，
// 同时更新目录快照；后续请求再经惰性启动按新配置拉起。调用方须持 reloadMu。
func (g *Gateway) evictAgentsLocked(cfg *GatewayConfig, evictIDs []string, evictAll bool) error {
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
		for id := range g.agents {
			if _, stillValid := cfg.Agents[id]; !stillValid {
				checkIDs = append(checkIDs, id)
			}
		}
	}
	if busy := g.busyAgentIDsLocked(checkIDs, checkAll); len(busy) > 0 {
		g.mu.Unlock()
		return &agentsBusyError{ids: busy}
	}

	toShutdown := g.evictMatchingAgentsLocked(func(id string) bool {
		_, stillValid := cfg.Agents[id]
		return !stillValid || evictAll || evict[id]
	})
	g.catalog = cfg.Clone()
	dispatch := g.enqueueEventLocked(api.GatewayEvent{Type: api.EventCatalog})
	g.mu.Unlock()

	shutdownEngines(toShutdown)
	if dispatch != nil {
		dispatch()
	}
	return nil
}

// Reload 显式重读磁盘上的 gateway.json 与 agents/ 目录：
// agentID 为空时重载全局配置并重建全部 Agent（任意 Agent 运行中则拒绝）；
// agentID 非空时仅重载该目标 Agent（目标运行中或涉及被删运行中 Agent 时拒绝，其余在跑 Agent 保持不变）。
func (g *Gateway) Reload(agentID string) error {
	agentID = strings.TrimSpace(agentID)
	if err := g.requireReady("reload", true); err != nil {
		return err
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
		return g.rejectBusyAgents(api.NoticeCodeBusyReload, "/reload", busy)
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
		logx.Gateway().Warnf("reload failed: target=%q err=%v", agentID, err)
		if errors.Is(err, errReloadAgentNotFound) {
			g.setGlobalNotice(engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   api.NoticeCodeAgentUnknown,
				Params: map[string]string{"id": agentID},
			})
			return fmt.Errorf("agent %q not found", agentID)
		}
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   api.NoticeCodeConfigReloadFailed,
			Params: map[string]string{"err": err.Error()},
		})
		return err
	}

	_, inNew := cfg.Agents[agentID]
	if err := g.evictAgentsLocked(cfg, evictIDs, evictAll); err != nil {
		logx.Gateway().Warnf("reload evict failed: target=%q err=%v", agentID, err)
		var busyErr *agentsBusyError
		if errors.As(err, &busyErr) {
			return g.rejectBusyAgents(api.NoticeCodeBusyReload, "/reload", busyErr.ids)
		}
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   api.NoticeCodeConfigReloadFailed,
			Params: map[string]string{"err": err.Error()},
		})
		return err
	}

	logx.Gateway().Infof("reload succeeded: target=%q agents=%v warnings=%d", agentID, sortedAgentIDs(cfg.Agents), len(g.store.Warnings()))

	if warnings := g.store.Warnings(); len(warnings) > 0 {
		g.setGlobalNotice(agentIgnoredNotice(warnings))
	} else if agentID != "" && inNew {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeSuccess,
			Code:   api.NoticeCodeAgentReloaded,
			Params: map[string]string{"id": agentID},
		})
	} else {
		g.setGlobalNotice(engine.Notice{Kind: engine.NoticeSuccess, Code: api.NoticeCodeConfigReloaded})
	}
	return nil
}
