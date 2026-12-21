package gateway

import (
	"sync/atomic"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

// eventHub 承接多个 Engine 实例的 EngineSink 回调，并按 SessionKey 路由更新房间或全局通知槽位。
type eventHub struct {
	g      *Gateway
	closed atomic.Bool
}

func newEventHub(g *Gateway) *eventHub {
	return &eventHub{g: g}
}

func (h *eventHub) close() {
	h.closed.Store(true)
}

func (h *eventHub) isInactive() bool {
	return h.closed.Load() || h.g.isClosing()
}

func (h *eventHub) agentSink(agentID string) engine.EngineSink {
	return &agentSinkAdapter{hub: h, agentID: agentID}
}

// agentSinkAdapter 为每个 Engine 实例打上 agentID 标签后转发给共享 eventHub。
type agentSinkAdapter struct {
	hub     *eventHub
	agentID string
}

var (
	_ engine.EngineSink = (*agentSinkAdapter)(nil)
	_ engine.SteerSink  = (*agentSinkAdapter)(nil)
)

func (a *agentSinkAdapter) scopeToKey(scope engine.EventScope) api.SessionKey {
	return (api.SessionKey{
		AgentID:   a.agentID,
		UserID:    scope.UserID,
		SessionID: scope.SessionID,
	}).Normalize()
}

func (a *agentSinkAdapter) OnRecord(scope engine.EventScope, rec engine.Record) {
	if a.hub.isInactive() {
		return
	}
	key := a.scopeToKey(scope)
	if key.SessionID != "" {
		ver := a.hub.g.nextVersion()
		a.hub.g.getOrCreateRoom(key).appendRecord(rec, ver)
		apiRec := toAPIRecord(rec)
		a.hub.g.publishEvent(api.GatewayEvent{
			Type:       api.EventRecord,
			SessionKey: key,
			RequestID:  scope.RequestID,
			Version:    ver,
			Record:     &apiRec,
		})
	}
}

func (a *agentSinkAdapter) OnDiscardDeltas(scope engine.EventScope) {
	if a.hub.isInactive() {
		return
	}
	key := a.scopeToKey(scope)
	if key.SessionID == "" {
		return
	}
	if room := a.hub.g.room(key); room != nil {
		ver := a.hub.g.nextVersion()
		if room.discardTrailingDeltas(ver) {
			a.hub.g.publishEvent(api.GatewayEvent{
				Type:       api.EventDiscardDeltas,
				SessionKey: key,
				RequestID:  scope.RequestID,
				Version:    ver,
			})
		}
	}
}

func (a *agentSinkAdapter) OnTodoSnapshot(scope engine.EventScope, items []todo.Item) {
	if a.hub.isInactive() {
		return
	}
	key := a.scopeToKey(scope)
	if key.SessionID == "" {
		return
	}
	a.hub.g.getOrCreateRoom(key).storeTodo(items)
	a.hub.g.publishEvent(api.GatewayEvent{
		Type:       api.EventTodo,
		SessionKey: key,
		RequestID:  scope.RequestID,
		Todos:      toAPITodos(items),
	})
}

func (a *agentSinkAdapter) OnNotice(scope engine.EventScope, n engine.Notice) {
	if a.hub.isInactive() {
		return
	}
	a.hub.g.noticeForKey(a.scopeToKey(scope), n)
}

func (a *agentSinkAdapter) DrainSteer(scope engine.EventScope) []string {
	if a.hub.isInactive() {
		return nil
	}
	key := a.scopeToKey(scope)
	if key.SessionID == "" {
		return nil
	}
	room := a.hub.g.room(key)
	if room == nil {
		return nil
	}
	room.mu.Lock()
	items := room.drainQueuedToInflightLocked()
	room.mu.Unlock()
	return items
}

func (a *agentSinkAdapter) OnSteerConsumed(scope engine.EventScope) {
	if a.hub.isInactive() {
		return
	}
	key := a.scopeToKey(scope)
	if key.SessionID == "" {
		return
	}
	room := a.hub.g.room(key)
	if room == nil {
		return
	}
	room.mu.Lock()
	room.clearInflightSteerLocked()
	room.mu.Unlock()
	a.hub.g.publishEvent(api.GatewayEvent{
		Type:       api.EventSteerConsumed,
		SessionKey: key,
		RequestID:  scope.RequestID,
	})
}

func (a *agentSinkAdapter) RestoreSteer(scope engine.EventScope) {
	if a.hub.isInactive() {
		return
	}
	key := a.scopeToKey(scope)
	if key.SessionID == "" {
		return
	}
	room := a.hub.g.room(key)
	if room == nil {
		return
	}
	room.mu.Lock()
	room.restoreInflightSteerLocked()
	room.mu.Unlock()
}
