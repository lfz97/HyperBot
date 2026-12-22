package gateway

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"HyperBot/service/api"
	"HyperBot/service/logx"
)

type eventHandlerEntry struct {
	id uint64
	fn func(context.Context, api.GatewayEvent)
}

type outboundHandlerEntry struct {
	id      uint64
	handler api.OutboundHandler
}

type streamSub struct {
	ch     chan api.GatewayEvent
	userID string // 空串表示接收全部事件；非空时仅接收无用户归属的全局事件与该 userID 的事件
}

func (s *streamSub) accepts(ev api.GatewayEvent) bool {
	if s.userID == "" {
		return true
	}
	evUser := strings.TrimSpace(ev.SessionKey.UserID)
	return evUser == "" || evUser == s.userID
}

// eventBus 为 Gateway 提供线程安全的统一事件广播与渠道无关出站路由。
// 约束：Enqueue、Publish、PublishOutbound 与 CanDeliver 在持锁期间仅分配序列号、非阻塞写入 stream 缓冲通道并拷贝处理器列表，
// 同步回调函数一律在释放锁后调用，防止回调重入 Gateway 时引发死锁。
type eventBus struct {
	seq atomic.Uint64

	mu        sync.Mutex
	closed    bool
	nextID    uint64
	events    []eventHandlerEntry
	outbounds []outboundHandlerEntry
	streams   map[uint64]*streamSub
}

func newEventBus() *eventBus {
	return &eventBus{
		streams: make(map[uint64]*streamSub),
	}
}

func (b *eventBus) SubscribeEvents(handler func(context.Context, api.GatewayEvent)) func() {
	if b == nil || handler == nil {
		return func() {}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return func() {}
	}
	b.nextID++
	id := b.nextID
	b.events = append(b.events, eventHandlerEntry{id: id, fn: handler})
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			for i, entry := range b.events {
				if entry.id == id {
					b.events = append(b.events[:i], b.events[i+1:]...)
					break
				}
			}
			b.mu.Unlock()
		})
	}
}

func (b *eventBus) SubscribeStream(userID string, buf int) (<-chan api.GatewayEvent, func()) {
	if buf <= 0 {
		buf = 256
	}
	ch := make(chan api.GatewayEvent, buf)
	if b == nil {
		close(ch)
		return ch, func() {}
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		close(ch)
		return ch, func() {}
	}
	b.nextID++
	id := b.nextID
	b.streams[id] = &streamSub{
		ch:     ch,
		userID: strings.TrimSpace(userID),
	}
	b.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			b.mu.Lock()
			if sub, ok := b.streams[id]; ok {
				delete(b.streams, id)
				close(sub.ch)
			}
			b.mu.Unlock()
		})
	}
}

func (b *eventBus) RegisterOutboundHandler(handler api.OutboundHandler) func() {
	if b == nil || handler == nil {
		return func() {}
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return func() {}
	}
	b.nextID++
	id := b.nextID
	b.outbounds = append(b.outbounds, outboundHandlerEntry{id: id, handler: handler})
	b.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			for i, entry := range b.outbounds {
				if entry.id == id {
					b.outbounds = append(b.outbounds[:i], b.outbounds[i+1:]...)
					break
				}
			}
			b.mu.Unlock()
		})
	}
}

func (b *eventBus) CanDeliver(key api.SessionKey) bool {
	key = key.Normalize()
	if b == nil || key.AgentID == "" || key.UserID == "" || key.SessionID == "" {
		return false
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	handlers := make([]api.OutboundHandler, len(b.outbounds))
	for i, entry := range b.outbounds {
		handlers[i] = entry.handler
	}
	b.mu.Unlock()

	for _, h := range handlers {
		if h.CanDeliver(key) {
			return true
		}
	}
	return false
}

// eventBatch 收集持锁期间通过 eventBus.Enqueue 入队的同步回调分发器，供解锁后统一触发。
type eventBatch struct {
	fns []func()
}

func (b *eventBatch) add(fn func()) {
	if fn != nil {
		b.fns = append(b.fns, fn)
	}
}

func (b *eventBatch) dispatch() {
	for _, fn := range b.fns {
		fn()
	}
}

// CurrentSeq 返回当前已分配并已推入全部 stream 通道的最新事件序列号。
// 持 b.mu 读取以保证与 Enqueue/PublishOutbound 的 stream 写入严格线性化。
func (b *eventBus) CurrentSeq() uint64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	seq := b.seq.Load()
	b.mu.Unlock()
	return seq
}

func drainEventChan(ch chan api.GatewayEvent) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

func (b *eventBus) pushToStreamsLocked(ev api.GatewayEvent) []string {
	var overflowUsers []string
	for _, sub := range b.streams {
		if !sub.accepts(ev) {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			// 缓冲溢出：排空该连接已落后的旧事件并投递显式 EventResync，
			// 即使当前是最后一跳事件也能立即通知客户端重水合，且兼容按 userID 过滤后的非连续 Seq。
			drainEventChan(sub.ch)
			select {
			case sub.ch <- api.GatewayEvent{Seq: ev.Seq, Type: api.EventResync}:
			default:
			}
			overflowUsers = append(overflowUsers, sub.userID)
		}
	}
	return overflowUsers
}

func logStreamOverflow(users []string, seq uint64) {
	for _, user := range users {
		logx.Gateway().Warnf("sse stream buffer overflow, sent EventResync: user=%q seq=%d", user, seq)
	}
}

// Enqueue 在叶锁 b.mu 内分配单调 Seq、按严格顺序写入全部匹配的 stream 缓冲通道并拷贝同步处理器快照。
// 调用方可在持有 Gateway.mu 或 sessionRoom.mu 时安全调用本方法，再于解锁后调用返回的 dispatch 触发同步订阅回调。
func (b *eventBus) Enqueue(ev api.GatewayEvent) (uint64, func()) {
	if b == nil {
		return 0, nil
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, nil
	}
	ev.Seq = b.seq.Add(1)
	overflowUsers := b.pushToStreamsLocked(ev)
	var handlers []func(context.Context, api.GatewayEvent)
	if len(b.events) > 0 {
		handlers = make([]func(context.Context, api.GatewayEvent), len(b.events))
		for i, entry := range b.events {
			handlers[i] = entry.fn
		}
	}
	b.mu.Unlock()
	logStreamOverflow(overflowUsers, ev.Seq)

	if len(handlers) == 0 {
		return ev.Seq, nil
	}
	return ev.Seq, func() {
		ctx := context.Background()
		for _, fn := range handlers {
			fn(ctx, ev)
		}
	}
}

func (b *eventBus) Publish(ev api.GatewayEvent) {
	if _, dispatch := b.Enqueue(ev); dispatch != nil {
		dispatch()
	}
}

func (b *eventBus) PublishOutbound(ctx context.Context, ev api.GatewayEvent) (api.OutboundResult, error) {
	if b == nil {
		return api.OutboundResult{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return api.OutboundResult{}, fmt.Errorf("gateway is closing")
	}
	ev.Seq = b.seq.Add(1)
	overflowUsers := b.pushToStreamsLocked(ev)
	handlers := make([]api.OutboundHandler, len(b.outbounds))
	for i, entry := range b.outbounds {
		handlers[i] = entry.handler
	}
	b.mu.Unlock()
	logStreamOverflow(overflowUsers, ev.Seq)

	for _, h := range handlers {
		res, err := h.Deliver(ctx, ev)
		if err != nil {
			return res, err
		}
		if res.Handled {
			return res, nil
		}
	}
	return api.OutboundResult{Handled: false}, nil
}

func (b *eventBus) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	b.events = nil
	b.outbounds = nil
	for id, sub := range b.streams {
		delete(b.streams, id)
		close(sub.ch)
	}
	b.mu.Unlock()
}
