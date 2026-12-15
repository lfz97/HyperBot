package gateway

import (
	"sync"
	"sync/atomic"

	"HyperBot/service/engine"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

// EventKind 标识网关对外发布的事件类型。
type EventKind string

const (
	EventRecord        EventKind = "record"
	EventDiscardDeltas EventKind = "discard_deltas"
	EventTodoSnapshot  EventKind = "todo_snapshot"
	EventNotice        EventKind = "notice"
	EventTurnDone      EventKind = "turn_done"
)

// Event 是网关向订阅者（TUI/IM 渠道/Web 等）推送的统一实时事件信封。
type Event struct {
	Kind      EventKind
	Key       SessionKey
	RequestID string
	Record    *engine.Record
	Todos     []todo.Item
	Notice    *engine.Notice
	Outcome   engine.TurnOutcome
}

// EventHandler 处理网关推送的实时事件。
type EventHandler func(Event)

// eventHub 承接多个 Engine 实例的 EngineSink 回调，按 SessionKey 路由更新房间并向订阅者广播。
type eventHub struct {
	g      *Gateway
	closed atomic.Bool

	subMu     sync.RWMutex
	nextSubID uint64
	subs      map[uint64]EventHandler
}

func newEventHub(g *Gateway) *eventHub {
	return &eventHub{
		g:    g,
		subs: make(map[uint64]EventHandler),
	}
}

func (h *eventHub) close() {
	if h == nil {
		return
	}
	h.closed.Store(true)
}

func (h *eventHub) isInactive() bool {
	return h == nil || h.closed.Load() || h.g == nil || h.g.isClosing()
}

// Subscribe 注册实时事件订阅回调，返回幂等的取消订阅函数。
func (h *eventHub) Subscribe(fn EventHandler) func() {
	if h == nil || fn == nil {
		return func() {}
	}
	h.subMu.Lock()
	h.nextSubID++
	id := h.nextSubID
	h.subs[id] = fn
	h.subMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			h.subMu.Lock()
			delete(h.subs, id)
			h.subMu.Unlock()
		})
	}
}

func (h *eventHub) publish(ev Event) {
	if h.isInactive() {
		return
	}
	h.subMu.RLock()
	if len(h.subs) == 0 {
		h.subMu.RUnlock()
		return
	}
	handlers := make([]EventHandler, 0, len(h.subs))
	for _, fn := range h.subs {
		handlers = append(handlers, fn)
	}
	h.subMu.RUnlock()

	for _, fn := range handlers {
		fn(ev)
	}
}

func (h *eventHub) emitTurnDone(key SessionKey, reqID string, outcome engine.TurnOutcome) {
	h.publish(Event{
		Kind:      EventTurnDone,
		Key:       key,
		RequestID: reqID,
		Outcome:   outcome,
	})
}

func (h *eventHub) agentSink(agentID string) engine.EngineSink {
	return &agentSinkAdapter{hub: h, agentID: agentID}
}

// agentSinkAdapter 为每个 Engine 实例打上 agentID 标签后转发给共享 eventHub。
type agentSinkAdapter struct {
	hub     *eventHub
	agentID string
}

var _ engine.EngineSink = (*agentSinkAdapter)(nil)

func (a *agentSinkAdapter) scopeToKey(scope engine.EventScope) SessionKey {
	return a.hub.g.normalizeKey(SessionKey{
		AgentID:   a.agentID,
		UserID:    scope.UserID,
		SessionID: scope.SessionID,
	})
}

func (a *agentSinkAdapter) OnRecord(scope engine.EventScope, rec engine.Record) {
	if a.hub.isInactive() {
		return
	}
	key := a.scopeToKey(scope)
	// 无会话归属的记录不落房间，仅向订阅者广播（由客户端按自身寻址决定如何展示）
	if key.SessionID != "" {
		a.hub.g.getOrCreateRoom(key).appendRecord(rec, a.hub.g.nextVersion())
	}
	cp := rec
	a.hub.publish(Event{
		Kind:      EventRecord,
		Key:       key,
		RequestID: scope.RequestID,
		Record:    &cp,
	})
}

func (a *agentSinkAdapter) OnDiscardDeltas(scope engine.EventScope) {
	if a.hub.isInactive() || scope.SessionID == "" {
		return
	}
	key := a.scopeToKey(scope)
	if room := a.hub.g.room(key); room != nil {
		room.discardTrailingDeltas(a.hub.g.nextVersion())
	}
	a.hub.publish(Event{
		Kind:      EventDiscardDeltas,
		Key:       key,
		RequestID: scope.RequestID,
	})
}

func (a *agentSinkAdapter) OnTodoSnapshot(scope engine.EventScope, items []todo.Item) {
	if a.hub.isInactive() || scope.SessionID == "" {
		return
	}
	key := a.scopeToKey(scope)
	a.hub.g.getOrCreateRoom(key).storeTodo(items)
	var cp []todo.Item
	if items != nil {
		cp = append([]todo.Item(nil), items...)
	}
	a.hub.publish(Event{
		Kind:      EventTodoSnapshot,
		Key:       key,
		RequestID: scope.RequestID,
		Todos:     cp,
	})
}

func (a *agentSinkAdapter) OnNotice(scope engine.EventScope, n engine.Notice) {
	if a.hub.isInactive() {
		return
	}
	key := a.scopeToKey(scope)
	if key.SessionID == "" {
		// 无会话归属的通知落进程级槽位，客户端建房间时继承
		a.hub.g.setGlobalNotice(n)
	} else {
		a.hub.g.getOrCreateRoom(key).applyNotice(n)
	}
	cp := n
	a.hub.publish(Event{
		Kind:      EventNotice,
		Key:       key,
		RequestID: scope.RequestID,
		Notice:    &cp,
	})
}
