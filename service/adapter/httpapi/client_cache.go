package httpapi

import (
	"net/http"
	"slices"

	"HyperBot/service/api"
	"HyperBot/service/logx"
)

const maxHydrateAttempts = 3

type cachedRoom struct {
	hydrated   bool
	seq        uint64 // 已完整反映到本房间所有字段的最新事件/快照序列号
	maxSeenSeq uint64 // SSE 上针对本房间观察到的最大 Seq（含未水合窗口），用于检测快照落后
	records    []api.Record
	running    bool
	notice     api.Notice
	todos      []api.TodoItem
	queued     []string
	deferred   int
}

func (c *RemoteClient) markAllUnhydratedLocked() {
	for _, r := range c.rooms {
		r.hydrated = false
		r.seq = 0
		r.maxSeenSeq = 0
	}
	c.globalHydrated = false
	c.globalSeq = 0
	c.bootstrapValid = false
}

func (c *RemoteClient) markAllUnhydrated() {
	c.mu.Lock()
	c.markAllUnhydratedLocked()
	c.resyncSeq = 0
	c.mu.Unlock()
}

func (c *RemoteClient) invalidateBootstrap() {
	c.mu.Lock()
	c.bootstrapValid = false
	c.mu.Unlock()
}

func (c *RemoteClient) getOrCreateRoomLocked(key api.SessionKey) *cachedRoom {
	r := c.rooms[key]
	if r == nil {
		r = &cachedRoom{}
		c.rooms[key] = r
	}
	return r
}

func (c *RemoteClient) applyEvent(ev api.GatewayEvent) {
	if ev.Type == api.EventResync {
		logx.TUI().Warnf("sse received EventResync: seq=%d", ev.Seq)
	}
	key := ev.SessionKey.Normalize()

	c.mu.Lock()
	defer c.mu.Unlock()

	switch ev.Type {
	case api.EventResync:
		// 服务端该连接缓冲溢出并已排空旧事件：作废全部房间与全局水合标记以触发快照自愈，
		// 同时记录 resyncSeq 防止并发在途的旧快照在 EventResync 后错误置位 hydrated。
		c.markAllUnhydratedLocked()
		if ev.Seq > c.resyncSeq {
			c.resyncSeq = ev.Seq
		}
		return

	case api.EventCatalog:
		c.bootstrapValid = false

	case api.EventNotice:
		if ev.Notice == nil {
			return
		}
		n := *ev.Notice
		if key.SessionID == "" {
			if ev.Seq == 0 || ev.Seq > c.globalSeq {
				c.globalNotice = n
				if ev.Seq > c.globalSeq {
					c.globalSeq = ev.Seq
				}
			}
			return
		}
		r := c.getOrCreateRoomLocked(key)
		if ev.Seq > r.maxSeenSeq {
			r.maxSeenSeq = ev.Seq
		}
		if ev.Seq > 0 && ev.Seq <= r.seq {
			return
		}
		r.notice = n
		if r.hydrated && ev.Seq > r.seq {
			r.seq = ev.Seq
		}

	case api.EventRecord:
		if key.SessionID == "" || ev.Record == nil {
			return
		}
		r := c.getOrCreateRoomLocked(key)
		if ev.Seq > r.maxSeenSeq {
			r.maxSeenSeq = ev.Seq
		}
		if !r.hydrated {
			return
		}
		if ev.Seq > 0 && ev.Seq <= r.seq {
			return
		}
		r.records, _ = api.AppendRecord(r.records, *ev.Record)
		if ev.Seq > r.seq {
			r.seq = ev.Seq
		}

	case api.EventDiscardDeltas:
		if key.SessionID == "" {
			return
		}
		r := c.getOrCreateRoomLocked(key)
		if ev.Seq > r.maxSeenSeq {
			r.maxSeenSeq = ev.Seq
		}
		if !r.hydrated {
			return
		}
		if ev.Seq > 0 && ev.Seq <= r.seq {
			return
		}
		r.records, _ = api.DiscardTrailingDeltas(r.records)
		if ev.Seq > r.seq {
			r.seq = ev.Seq
		}

	case api.EventTodo:
		if key.SessionID == "" {
			return
		}
		r := c.getOrCreateRoomLocked(key)
		if ev.Seq > r.maxSeenSeq {
			r.maxSeenSeq = ev.Seq
		}
		if !r.hydrated {
			return
		}
		if ev.Seq > 0 && ev.Seq <= r.seq {
			return
		}
		r.todos = slices.Clone(ev.Todos)
		if ev.Seq > r.seq {
			r.seq = ev.Seq
		}

	case api.EventRoomState:
		if key.SessionID == "" || ev.RoomState == nil {
			return
		}
		r := c.getOrCreateRoomLocked(key)
		if ev.Seq > r.maxSeenSeq {
			r.maxSeenSeq = ev.Seq
		}
		if ev.Seq > 0 && ev.Seq <= r.seq {
			return
		}
		if ev.RoomState.Reset {
			// 重置/恢复会改写整份记录列表，标记待重新水合以确保与服务端一致。
			r.hydrated = false
		}
		if r.running != ev.RoomState.Running {
			c.bootstrapValid = false
		}
		r.running = ev.RoomState.Running
		r.queued = slices.Clone(ev.RoomState.Queued)
		r.deferred = ev.RoomState.Deferred
		if r.hydrated && ev.Seq > r.seq {
			r.seq = ev.Seq
		}
	}
}

func (c *RemoteClient) ensureRoom(key api.SessionKey) *cachedRoom {
	key = key.Normalize()
	if !key.Valid() {
		return nil
	}
	c.mu.Lock()
	r := c.rooms[key]
	hydrated := r != nil && r.hydrated
	c.mu.Unlock()
	if hydrated {
		return r
	}
	return c.refreshRoomSnapshot(key)
}

func (c *RemoteClient) refreshRoomSnapshot(key api.SessionKey) *cachedRoom {
	key = key.Normalize()
	if !key.Valid() {
		return nil
	}
	var lastRoom *cachedRoom
	for attempt := 0; attempt < maxHydrateAttempts; attempt++ {
		var snap api.SessionSnapshot
		if err := c.doJSON(http.MethodPost, "/v1/session/snapshot", keyRequest{Key: key}, &snap); err != nil {
			return lastRoom
		}

		c.mu.Lock()
		if snap.Seq > c.globalSeq || (snap.Seq == c.globalSeq && snap.GlobalNotice.SetAt.After(c.globalNotice.SetAt)) {
			c.globalNotice = snap.GlobalNotice
			if snap.Seq > c.globalSeq {
				c.globalSeq = snap.Seq
			}
		}
		if snap.Seq >= c.resyncSeq {
			c.globalHydrated = true
		}

		r := c.getOrCreateRoomLocked(key)
		lastRoom = r
		// 已水合且本地已应用相同或更新 Seq 的 SSE 状态时，丢弃旧快照以防覆盖最新的 running/queued/todos。
		if r.hydrated && snap.Seq > 0 && snap.Seq <= r.seq {
			c.mu.Unlock()
			return r
		}
		minRequiredSeq := r.maxSeenSeq
		if c.resyncSeq > minRequiredSeq {
			minRequiredSeq = c.resyncSeq
		}
		// 若未水合窗口内已观察到更新的 SSE 事件或 EventResync，先应用较新快照但不置 hydrated，重试拉取对齐。
		missedNewerSSE := !r.hydrated && minRequiredSeq > snap.Seq
		if !missedNewerSSE || snap.Seq >= r.seq {
			r.records = slices.Clone(snap.Records)
			r.seq = snap.Seq
			r.running = snap.RunState.Running
			r.notice = snap.Notice
			r.todos = slices.Clone(snap.Todos)
			r.queued = slices.Clone(snap.Queued)
			r.deferred = snap.Deferred
		}
		if !missedNewerSSE {
			r.hydrated = true
			c.mu.Unlock()
			return r
		}
		c.mu.Unlock()
	}
	return lastRoom
}

func (c *RemoteClient) refreshGlobalNotice() {
	var snap api.SessionSnapshot
	if err := c.doJSON(http.MethodPost, "/v1/session/snapshot", keyRequest{}, &snap); err != nil {
		return
	}
	c.mu.Lock()
	if snap.Seq > c.globalSeq || (snap.Seq == c.globalSeq && snap.GlobalNotice.SetAt.After(c.globalNotice.SetAt)) {
		c.globalNotice = snap.GlobalNotice
		if snap.Seq > c.globalSeq {
			c.globalSeq = snap.Seq
		}
	}
	if snap.Seq >= c.resyncSeq {
		c.globalHydrated = true
	}
	c.mu.Unlock()
}

func (c *RemoteClient) ensureGlobalNotice() {
	c.mu.Lock()
	hydrated := c.globalHydrated
	c.mu.Unlock()
	if !hydrated {
		c.refreshGlobalNotice()
	}
}
