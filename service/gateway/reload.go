package gateway

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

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

// isAgentMutatingLocked 判断目标 Agent 是否正在执行 DB 写入/驱逐/删除维护窗口。
// 调用方须持 g.mu。
func (g *Gateway) isAgentMutatingLocked(agentID string) bool {
	return g.mutatingAgents[agentID] > 0
}

// acquireAgentMutationLocked 校验目标 Agent 空闲后登记维护计数，阻止并发启动新 turn，
// 返回幂等 release 函数；若任一目标忙碌则不登记并返回忙碌 ID 列表。
// 调用方须持 g.mu，并在释放 g.mu 后使用 defer release()。
func (g *Gateway) acquireAgentMutationLocked(agentIDs []string) (func(), []string) {
	if busy := g.busyAgentIDsLocked(agentIDs, false); len(busy) > 0 {
		return nil, busy
	}
	seen := make(map[string]bool, len(agentIDs))
	unique := make([]string, 0, len(agentIDs))
	for _, id := range agentIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return func() {}, nil
	}
	if g.mutatingAgents == nil {
		g.mutatingAgents = make(map[string]int)
	}
	for _, id := range unique {
		g.mutatingAgents[id]++
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			for _, id := range unique {
				if g.mutatingAgents[id] <= 1 {
					delete(g.mutatingAgents, id)
				} else {
					g.mutatingAgents[id]--
				}
			}
			g.mu.Unlock()
		})
	}, nil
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
	ready := g.ready
	g.mu.Unlock()
	if closing {
		return fmt.Errorf("gateway is closing")
	}
	if !ready {
		if notify {
			g.setGlobalNotice(engine.Notice{Kind: engine.NoticeWarning, Code: api.NoticeCodeEngineNotReady})
		}
		return fmt.Errorf("engine is not ready for %s", op)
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
	g.catalogGen++
	g.catalog = cfg.Clone()
	dispatch := g.enqueueEventLocked(api.GatewayEvent{Type: api.EventCatalog})
	g.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
	return nil
}

// evictAgentsLocked 校验目标与被删除 Agent 均空闲后，推进目录代次、删除对应运行槽位并立即关闭其 Engine 轻壳，
// 然后在锁外释放已删除 Agent 的池化资源并对仍在目录中的目标 Agent 做增量清理（保留未变 localexec；无状态 MCP broker 下次 Start 按最新 config.Config.MCPs 重建）。
// 调用方须持 reloadMu。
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

	deletedSeen := make(map[string]bool)
	var deletedIDs []string
	addDeleted := func(id string) {
		if _, stillValid := cfg.Agents[id]; !stillValid && !deletedSeen[id] {
			deletedSeen[id] = true
			deletedIDs = append(deletedIDs, id)
		}
	}
	if g.catalog != nil {
		for id := range g.catalog.Agents {
			addDeleted(id)
		}
	}
	for id := range g.agents {
		addDeleted(id)
	}

	checkAll := evictAll
	var checkIDs []string
	if !checkAll {
		checkIDs = append(checkIDs, evictIDs...)
		checkIDs = append(checkIDs, deletedIDs...)
	}
	if busy := g.busyAgentIDsLocked(checkIDs, checkAll); len(busy) > 0 {
		g.mu.Unlock()
		return &agentsBusyError{ids: busy}
	}

	toShutdown := g.evictMatchingAgentsLocked(func(id string) bool {
		_, stillValid := cfg.Agents[id]
		return !stillValid || evictAll || evict[id]
	})
	if len(deletedSeen) > 0 {
		for key := range g.rooms {
			if deletedSeen[key.AgentID] {
				delete(g.rooms, key)
			}
		}
	}

	var syncedIDs []string
	for id := range cfg.Agents {
		if evictAll || evict[id] {
			syncedIDs = append(syncedIDs, id)
		}
	}

	g.catalogGen++
	newGen := g.catalogGen
	g.catalog = cfg.Clone()
	dispatch := g.enqueueEventLocked(api.GatewayEvent{Type: api.EventCatalog})
	g.mu.Unlock()

	shutdownEngines(toShutdown)
	if g.tools != nil {
		for _, id := range deletedIDs {
			g.tools.ReleaseAgent(newGen, id)
		}
		g.tools.PruneRemovedAgents(newGen, func(id string) bool {
			_, ok := cfg.Agents[id]
			return ok
		})
		opts := g.store.Options()
		for _, id := range syncedIDs {
			p := resolveAgentPaths(id, opts)
			g.tools.SyncExisting(newGen, id, p.workDir, strings.TrimSpace(opts.OutputDir))
		}
	}
	if dispatch != nil {
		dispatch()
	}
	return nil
}

// Reload 显式重读 gateway/gateway.db 与可选 observability.json：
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

	nextCfg, err := g.store.readDBForReload(accept)
	if err != nil {
		logx.Gateway().Warnf("reload failed: target=%q err=%v", agentID, err)
		if errors.Is(err, errReloadAgentNotFound) {
			g.setGlobalNotice(engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   api.NoticeCodeAgentUnknown,
				Params: map[string]string{api.NoticeParamAgentID: agentID},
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

	_, inNew := nextCfg.Agents[agentID]
	if err := g.evictAgentsLocked(nextCfg, evictIDs, evictAll); err != nil {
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

	cfg := g.store.commitCatalog(nextCfg)
	logx.Gateway().Infof("reload succeeded: target=%q agents=%v", agentID, sortedAgentIDs(cfg.Agents))

	if agentID != "" && inNew {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeSuccess,
			Code:   api.NoticeCodeAgentReloaded,
			Params: map[string]string{api.NoticeParamAgentID: agentID},
		})
	} else {
		g.setGlobalNotice(engine.Notice{Kind: engine.NoticeSuccess, Code: api.NoticeCodeConfigReloaded})
	}
	return nil
}
