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
	_ engine.EngineSink  = (*agentSinkAdapter)(nil)
	_ engine.SteerSink   = (*agentSinkAdapter)(nil)
	_ engine.TaskRunSink = (*agentSinkAdapter)(nil)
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
	if key.SessionID == "" {
		return
	}
	room := a.hub.g.getOrCreateRoom(key)
	room.mu.Lock()
	apiRec := room.appendRecordLocked(rec)
	room.observeTurnRecordLocked(scope.RequestID, rec)
	dispatch := a.hub.g.enqueueEventLocked(api.GatewayEvent{
		Type:       api.EventRecord,
		SessionKey: key,
		RequestID:  scope.RequestID,
		Record:     &apiRec,
	})
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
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
	room := a.hub.g.room(key)
	if room == nil {
		return
	}
	room.mu.Lock()
	var dispatch func()
	if room.discardTrailingDeltasLocked() {
		dispatch = a.hub.g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventDiscardDeltas,
			SessionKey: key,
			RequestID:  scope.RequestID,
		})
	}
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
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
	room := a.hub.g.getOrCreateRoom(key)
	room.mu.Lock()
	room.storeTodosLocked(items)
	dispatch := a.hub.g.enqueueEventLocked(api.GatewayEvent{
		Type:       api.EventTodo,
		SessionKey: key,
		RequestID:  scope.RequestID,
		Todos:      toAPITodos(items),
	})
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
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
	var dispatch func()
	if len(items) > 0 {
		dispatch = a.hub.g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RequestID:  scope.RequestID,
			RoomState:  room.roomStateLocked(false),
		})
	}
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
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
	dispatch := a.hub.g.enqueueEventLocked(api.GatewayEvent{
		Type:       api.EventSteerConsumed,
		SessionKey: key,
		RequestID:  scope.RequestID,
	})
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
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
	var dispatch func()
	if room.restoreInflightSteerLocked() {
		dispatch = a.hub.g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RequestID:  scope.RequestID,
			RoomState:  room.roomStateLocked(false),
		})
	}
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
}

func (a *agentSinkAdapter) OnTaskRunCompleted(scope engine.EventScope, ev engine.TaskRunEvent) {
	if a.hub.isInactive() {
		return
	}
	key := a.scopeToKey(scope)
	if key.UserID == "" || key.SessionID == "" {
		return
	}
	a.hub.g.submitWorkerEvent(key, ev)
}

func (a *agentSinkAdapter) DismissTaskRunEvent(scope engine.EventScope, runID string) {
	if a.hub.isInactive() {
		return
	}
	key := a.scopeToKey(scope)
	if key.SessionID == "" || runID == "" {
		return
	}
	room := a.hub.g.room(key)
	if room == nil {
		return
	}
	room.mu.Lock()
	var dispatch func()
	if room.dismissWorkerEventLocked(runID) {
		dispatch = a.hub.g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RoomState:  room.roomStateLocked(false),
		})
	}
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
}

func (a *agentSinkAdapter) DrainWorkerEvents(scope engine.EventScope) []engine.TaskRunEvent {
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
	items := room.drainWorkerEventsToInflightLocked()
	var dispatch func()
	if len(items) > 0 {
		dispatch = a.hub.g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RequestID:  scope.RequestID,
			RoomState:  room.roomStateLocked(false),
		})
	}
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
	return items
}

func (a *agentSinkAdapter) OnWorkerEventsConsumed(scope engine.EventScope) {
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
	room.clearInflightWorkerLocked()
	dispatch := a.hub.g.enqueueEventLocked(api.GatewayEvent{
		Type:       api.EventSteerConsumed,
		SessionKey: key,
		RequestID:  scope.RequestID,
	})
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
}

func (a *agentSinkAdapter) RestoreWorkerEvents(scope engine.EventScope) {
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
	var dispatch func()
	if room.restoreInflightWorkerLocked() {
		dispatch = a.hub.g.enqueueEventLocked(api.GatewayEvent{
			Type:       api.EventRoomState,
			SessionKey: key,
			RequestID:  scope.RequestID,
			RoomState:  room.roomStateLocked(false),
		})
	}
	room.mu.Unlock()
	if dispatch != nil {
		dispatch()
	}
}
