package gateway

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"HyperBot/service/api"
)

type eventHandlerEntry struct {
	id uint64
	fn func(context.Context, api.GatewayEvent)
}

type outboundHandlerEntry struct {
	id      uint64
	handler api.OutboundHandler
}

// eventBus 为 Gateway 提供线程安全的统一事件广播与渠道无关出站路由。
// 约束：Publish、PublishOutbound 与 CanDeliver 在持锁期间仅分配序列号、非阻塞写入 stream 缓冲通道并拷贝处理器列表，
// 同步回调函数一律在释放锁后调用，防止回调重入 Gateway 时引发死锁。
type eventBus struct {
	seq atomic.Uint64

	mu        sync.Mutex
	closed    bool
	nextID    uint64
	events    []eventHandlerEntry
	outbounds []outboundHandlerEntry
	streams   map[uint64]chan api.GatewayEvent
}

func newEventBus() *eventBus {
	return &eventBus{
		streams: make(map[uint64]chan api.GatewayEvent),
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

func (b *eventBus) SubscribeStream(buf int) (<-chan api.GatewayEvent, func()) {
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
	b.streams[id] = ch
	b.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			b.mu.Lock()
			if c, ok := b.streams[id]; ok {
				delete(b.streams, id)
				close(c)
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

func (b *eventBus) Publish(ev api.GatewayEvent) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	ev.Seq = b.seq.Add(1)
	for _, ch := range b.streams {
		select {
		case ch <- ev:
		default:
		}
	}
	handlers := make([]func(context.Context, api.GatewayEvent), len(b.events))
	for i, entry := range b.events {
		handlers[i] = entry.fn
	}
	b.mu.Unlock()

	ctx := context.Background()
	for _, fn := range handlers {
		fn(ctx, ev)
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
	for _, ch := range b.streams {
		select {
		case ch <- ev:
		default:
		}
	}
	handlers := make([]api.OutboundHandler, len(b.outbounds))
	for i, entry := range b.outbounds {
		handlers[i] = entry.handler
	}
	b.mu.Unlock()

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
	for id, ch := range b.streams {
		delete(b.streams, id)
		close(ch)
	}
	b.mu.Unlock()
}
