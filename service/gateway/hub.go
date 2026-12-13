package gateway

import (
	"sync/atomic"

	"HyperBot/service/engine"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

// eventHub 承接 engine.EngineSink 回调，按 sessionID 路由更新会话房间，
// 并作为后续多端实时订阅与扇出广播的扩展落脚点。
type eventHub struct {
	g      *Gateway
	closed atomic.Bool
}

var _ engine.EngineSink = (*eventHub)(nil)

func newEventHub(g *Gateway) *eventHub {
	return &eventHub{g: g}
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

// OnRecord 接收引擎产出的时间线记录并追加至对应会话房间。
func (h *eventHub) OnRecord(sessionID string, rec engine.Record) {
	if h.isInactive() {
		return
	}
	if sessionID == "" {
		sessionID = h.g.ActiveSessionID()
		if sessionID == "" {
			return
		}
	}
	h.g.getOrCreateRoom(sessionID).appendRecord(rec, h.g.nextVersion())
}

// OnDiscardDeltas 回滚指定会话房间尾部未定稿的流式增量记录。
func (h *eventHub) OnDiscardDeltas(sessionID string) {
	if h.isInactive() || sessionID == "" {
		return
	}
	room := h.g.room(sessionID)
	if room == nil {
		return
	}
	room.discardTrailingDeltas(h.g.nextVersion())
}

// OnTodoSnapshot 用最新待办清单快照覆盖指定会话房间。
func (h *eventHub) OnTodoSnapshot(sessionID string, items []todo.Item) {
	if h.isInactive() || sessionID == "" {
		return
	}
	h.g.getOrCreateRoom(sessionID).storeTodo(items)
}

// OnNotice 将引擎产生的结构化通知写入对应会话房间（空 sessionID 路由到当前活跃房间或全局通知槽）。
func (h *eventHub) OnNotice(sessionID string, n engine.Notice) {
	if h.isInactive() {
		return
	}
	if sessionID == "" {
		h.g.setActiveNotice(n)
		return
	}
	h.g.getOrCreateRoom(sessionID).applyNotice(n)
}
