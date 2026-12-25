package gateway

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"HyperBot/service/api"
)

func TestEventBusOrderingReentrancyAndClose(t *testing.T) {
	bus := newEventBus()

	streamCh, unsubStream := bus.SubscribeStream("", 16)
	var mu sync.Mutex
	var seen []api.GatewayEvent
	var unsubEvent func()
	unsubEvent = bus.SubscribeEvents(func(_ context.Context, ev api.GatewayEvent) {
		mu.Lock()
		seen = append(seen, ev)
		mu.Unlock()
		// 回调重入注册/注销不得引发死锁。
		if ev.Type == api.EventNotice {
			unsubEvent()
		}
	})

	bus.Publish(api.GatewayEvent{Type: api.EventCatalog})
	bus.Publish(api.GatewayEvent{Type: api.EventNotice})
	bus.Publish(api.GatewayEvent{Type: api.EventCatalog})

	mu.Lock()
	if len(seen) != 2 || seen[0].Seq != 1 || seen[1].Seq != 2 {
		t.Fatalf("event subscriber saw %+v, want seq 1 and 2 before unsubscribe", seen)
	}
	mu.Unlock()

	for wantSeq := uint64(1); wantSeq <= 3; wantSeq++ {
		select {
		case ev := <-streamCh:
			if ev.Seq != wantSeq {
				t.Fatalf("stream event seq = %d, want %d", ev.Seq, wantSeq)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for stream seq %d", wantSeq)
		}
	}

	// 幂等注销与 Close 后通道正常关闭。
	unsubEvent()
	unsubStream()
	unsubStream()
	if _, open := <-streamCh; open {
		t.Fatal("unsubscribed stream channel must be closed")
	}

	stream2, _ := bus.SubscribeStream("", 4)
	bus.Close()
	bus.Close()
	if _, open := <-stream2; open {
		t.Fatal("Close must close remaining stream channels")
	}
}

func TestEventBusOutboundHandlerPrecedence(t *testing.T) {
	bus := newEventBus()
	defer bus.Close()

	var order []string
	bus.RegisterOutboundHandler(api.OutboundHandlerFunc{
		DeliverFunc: func(_ context.Context, _ api.GatewayEvent) (api.OutboundResult, error) {
			order = append(order, "first-skip")
			return api.OutboundResult{Handled: false}, nil
		},
	})
	bus.RegisterOutboundHandler(api.OutboundHandlerFunc{
		DeliverFunc: func(_ context.Context, _ api.GatewayEvent) (api.OutboundResult, error) {
			order = append(order, "second-claim")
			return api.OutboundResult{Handled: true, ChannelID: "tg:1", MessageID: "msg-9"}, nil
		},
	})
	bus.RegisterOutboundHandler(api.OutboundHandlerFunc{
		DeliverFunc: func(_ context.Context, _ api.GatewayEvent) (api.OutboundResult, error) {
			order = append(order, "third-unreachable")
			return api.OutboundResult{Handled: true}, nil
		},
	})

	res, err := bus.PublishOutbound(context.Background(), api.GatewayEvent{
		Type:     api.EventOutbound,
		Outbound: &api.OutboundMessage{Text: "hello"},
	})
	if err != nil {
		t.Fatalf("PublishOutbound: %v", err)
	}
	if !res.Handled || res.ChannelID != "tg:1" || res.MessageID != "msg-9" {
		t.Fatalf("PublishOutbound result = %+v", res)
	}
	if len(order) != 2 || order[0] != "first-skip" || order[1] != "second-claim" {
		t.Fatalf("outbound handler call order = %v", order)
	}

	// 若首个处理器报错，立即中止并返回错误。
	errBus := newEventBus()
	defer errBus.Close()
	errBus.RegisterOutboundHandler(api.OutboundHandlerFunc{
		DeliverFunc: func(_ context.Context, _ api.GatewayEvent) (api.OutboundResult, error) {
			return api.OutboundResult{}, errors.New("network down")
		},
	})
	errBus.RegisterOutboundHandler(api.OutboundHandlerFunc{
		DeliverFunc: func(_ context.Context, _ api.GatewayEvent) (api.OutboundResult, error) {
			t.Fatal("subsequent outbound handler must not run after error")
			return api.OutboundResult{}, nil
		},
	})
	if _, err := errBus.PublishOutbound(context.Background(), api.GatewayEvent{
		Type:     api.EventOutbound,
		Outbound: &api.OutboundMessage{Text: "hi"},
	}); err == nil || err.Error() != "network down" {
		t.Fatalf("PublishOutbound error = %v, want network down", err)
	}
}

func TestEventBusCanDeliverShortCircuitValidationReentrancyAndClose(t *testing.T) {
	bus := newEventBus()
	validKey := api.SessionKey{AgentID: "main", UserID: "im:u1", SessionID: "im:s1"}

	// 空或缺失主键直接返回 false，不调用任何处理器。
	var called int
	var unsubFirst func()
	unsubFirst = bus.RegisterOutboundHandler(api.OutboundHandlerFunc{
		CanDeliverFunc: func(key api.SessionKey) bool {
			called++
			// 回调内重入注销不得死锁。
			if key == validKey {
				unsubFirst()
				return true
			}
			return false
		},
	})
	bus.RegisterOutboundHandler(api.OutboundHandlerFunc{
		CanDeliverFunc: func(key api.SessionKey) bool {
			t.Fatalf("second handler must not run after first match for %+v", key)
			return false
		},
	})

	for _, invalid := range []api.SessionKey{
		{},
		{AgentID: "main", UserID: "im:u1"},
		{AgentID: "main", SessionID: "im:s1"},
		{UserID: "im:u1", SessionID: "im:s1"},
		{AgentID: "  ", UserID: "im:u1", SessionID: "im:s1"},
	} {
		if bus.CanDeliver(invalid) {
			t.Fatalf("CanDeliver(%+v) = true, want false", invalid)
		}
	}
	if called != 0 {
		t.Fatalf("invalid keys must not invoke handlers, called = %d", called)
	}

	if !bus.CanDeliver(validKey) {
		t.Fatalf("CanDeliver(%+v) = false, want true", validKey)
	}
	if called != 1 {
		t.Fatalf("handler called %d times, want 1", called)
	}

	// 关闭后统一返回 false。
	bus.Close()
	if bus.CanDeliver(validKey) {
		t.Fatal("CanDeliver after Close must return false")
	}
}

func TestEventBusEnqueueAndCurrentSeq(t *testing.T) {
	bus := newEventBus()
	defer bus.Close()

	if got := bus.CurrentSeq(); got != 0 {
		t.Fatalf("initial CurrentSeq = %d, want 0", got)
	}

	stream, unsubStream := bus.SubscribeStream("", 8)
	defer unsubStream()

	var syncSeen []uint64
	unsubEv := bus.SubscribeEvents(func(_ context.Context, ev api.GatewayEvent) {
		syncSeen = append(syncSeen, ev.Seq)
	})
	defer unsubEv()

	seq1, d1 := bus.Enqueue(api.GatewayEvent{Type: api.EventCatalog})
	seq2, d2 := bus.Enqueue(api.GatewayEvent{Type: api.EventNotice})
	if seq1 != 1 || seq2 != 2 || bus.CurrentSeq() != 2 {
		t.Fatalf("seqs = (%d, %d), CurrentSeq = %d", seq1, seq2, bus.CurrentSeq())
	}
	// Enqueue 仅写入 stream，不触发同步订阅者。
	if len(syncSeen) != 0 {
		t.Fatalf("Enqueue must not invoke sync subscribers before dispatch, got %v", syncSeen)
	}
	if ev := <-stream; ev.Seq != 1 {
		t.Fatalf("stream[0].Seq = %d, want 1", ev.Seq)
	}
	if ev := <-stream; ev.Seq != 2 {
		t.Fatalf("stream[1].Seq = %d, want 2", ev.Seq)
	}

	var batch eventBatch
	batch.add(d1)
	batch.add(d2)
	batch.dispatch()
	if len(syncSeen) != 2 || syncSeen[0] != 1 || syncSeen[1] != 2 {
		t.Fatalf("syncSeen after dispatch = %v, want [1 2]", syncSeen)
	}
}

func TestEventBusStreamUserFilterAndOverflowResync(t *testing.T) {
	bus := newEventBus()
	defer bus.Close()

	// u1 使用极小缓冲 buf=2，用于同时验证“其他用户高流量不撑爆 u1 缓冲”与“自身溢出时排空并投递 EventResync”。
	u1Ch, unsubU1 := bus.SubscribeStream(" u1 ", 2)
	defer unsubU1()
	u2Ch, unsubU2 := bus.SubscribeStream("u2", 8)
	defer unsubU2()
	allCh, unsubAll := bus.SubscribeStream("", 32)
	defer unsubAll()

	drain := func(ch <-chan api.GatewayEvent) []api.GatewayEvent {
		var out []api.GatewayEvent
		for {
			select {
			case ev := <-ch:
				out = append(out, ev)
			default:
				return out
			}
		}
	}

	// 1. 全局事件（无 UserID）必须送达所有订阅者。
	bus.Publish(api.GatewayEvent{Type: api.EventCatalog})
	bus.Publish(api.GatewayEvent{Type: api.EventNotice, Notice: &api.Notice{Kind: api.NoticeSuccess}})
	if got := drain(u1Ch); len(got) != 2 || got[0].Type != api.EventCatalog || got[1].Type != api.EventNotice {
		t.Fatalf("u1 global events = %+v", got)
	}
	if got := drain(u2Ch); len(got) != 2 {
		t.Fatalf("u2 global events = %+v", got)
	}
	if got := drain(allCh); len(got) != 2 {
		t.Fatalf("all global events = %+v", got)
	}

	// 2. 其他用户（如 IM）突发大量事件，必须完全被过滤在写入 u1Ch/u2Ch 之前，既不泄漏也不触发缓冲溢出。
	imKey := api.SessionKey{AgentID: "main", UserID: "qq:1001:peer", SessionID: "qq:1001:peer"}
	for i := 0; i < 10; i++ {
		bus.Publish(api.GatewayEvent{Type: api.EventRecord, SessionKey: imKey, Record: &api.Record{Type: api.RecDelta}})
	}
	_, _ = bus.PublishOutbound(context.Background(), api.GatewayEvent{
		Type:       api.EventOutbound,
		SessionKey: imKey,
		Outbound:   &api.OutboundMessage{Text: "im-only"},
	})
	if got := drain(u1Ch); len(got) != 0 {
		t.Fatalf("u1 must not receive IM events, got %+v", got)
	}
	if got := drain(u2Ch); len(got) != 0 {
		t.Fatalf("u2 must not receive IM events, got %+v", got)
	}
	if got := drain(allCh); len(got) != 11 {
		t.Fatalf("unfiltered stream len = %d, want 11", len(got))
	}

	// 3. u1 自身事件（包含 PublishOutbound）仅投递到 u1Ch 与 allCh，不投递到 u2Ch。
	u1Key := api.SessionKey{AgentID: "main", UserID: "u1", SessionID: "s1"}
	bus.Publish(api.GatewayEvent{Type: api.EventRecord, SessionKey: u1Key, Record: &api.Record{Type: api.RecUser, Text: "hi"}})
	_, _ = bus.PublishOutbound(context.Background(), api.GatewayEvent{
		Type:       api.EventOutbound,
		SessionKey: u1Key,
		Outbound:   &api.OutboundMessage{Text: "u1-out"},
	})
	if got := drain(u1Ch); len(got) != 2 || got[0].Type != api.EventRecord || got[1].Type != api.EventOutbound {
		t.Fatalf("u1 own events = %+v", got)
	}
	if got := drain(u2Ch); len(got) != 0 {
		t.Fatalf("u2 must not receive u1 events, got %+v", got)
	}
	_ = drain(allCh)

	// 4. u1Ch 缓冲（cap=2）溢出：连续写入 3 条 u1 事件且不消费，即使这是最后一条事件也必须排空旧事件并留下显式 EventResync。
	bus.Publish(api.GatewayEvent{Type: api.EventRecord, SessionKey: u1Key, Record: &api.Record{Type: api.RecDelta}})
	bus.Publish(api.GatewayEvent{Type: api.EventRecord, SessionKey: u1Key, Record: &api.Record{Type: api.RecDelta}})
	lastSeq, _ := bus.Enqueue(api.GatewayEvent{Type: api.EventRoomState, SessionKey: u1Key, RoomState: &api.RoomState{Running: false}})

	gotOverflow := drain(u1Ch)
	if len(gotOverflow) != 1 || gotOverflow[0].Type != api.EventResync || gotOverflow[0].Seq != lastSeq {
		t.Fatalf("overflow u1Ch = %+v, want single EventResync{Seq:%d}", gotOverflow, lastSeq)
	}
}
