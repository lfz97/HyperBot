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

	streamCh, unsubStream := bus.SubscribeStream(16)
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

	stream2, _ := bus.SubscribeStream(4)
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
	bus.RegisterOutboundHandler(func(_ context.Context, _ api.GatewayEvent) (api.OutboundResult, error) {
		order = append(order, "first-skip")
		return api.OutboundResult{Handled: false}, nil
	})
	bus.RegisterOutboundHandler(func(_ context.Context, _ api.GatewayEvent) (api.OutboundResult, error) {
		order = append(order, "second-claim")
		return api.OutboundResult{Handled: true, Channel: "tg:1", MessageID: "msg-9"}, nil
	})
	bus.RegisterOutboundHandler(func(_ context.Context, _ api.GatewayEvent) (api.OutboundResult, error) {
		order = append(order, "third-unreachable")
		return api.OutboundResult{Handled: true}, nil
	})

	res, err := bus.PublishOutbound(context.Background(), api.GatewayEvent{
		Type:     api.EventOutbound,
		Outbound: &api.OutboundMessage{Text: "hello"},
	})
	if err != nil {
		t.Fatalf("PublishOutbound: %v", err)
	}
	if !res.Handled || res.Channel != "tg:1" || res.MessageID != "msg-9" {
		t.Fatalf("PublishOutbound result = %+v", res)
	}
	if len(order) != 2 || order[0] != "first-skip" || order[1] != "second-claim" {
		t.Fatalf("outbound handler call order = %v", order)
	}

	// 若首个处理器报错，立即中止并返回错误。
	errBus := newEventBus()
	defer errBus.Close()
	errBus.RegisterOutboundHandler(func(_ context.Context, _ api.GatewayEvent) (api.OutboundResult, error) {
		return api.OutboundResult{}, errors.New("network down")
	})
	errBus.RegisterOutboundHandler(func(_ context.Context, _ api.GatewayEvent) (api.OutboundResult, error) {
		t.Fatal("subsequent outbound handler must not run after error")
		return api.OutboundResult{}, nil
	})
	if _, err := errBus.PublishOutbound(context.Background(), api.GatewayEvent{
		Type:     api.EventOutbound,
		Outbound: &api.OutboundMessage{Text: "hi"},
	}); err == nil || err.Error() != "network down" {
		t.Fatalf("PublishOutbound error = %v, want network down", err)
	}
}
