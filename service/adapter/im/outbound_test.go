package im

import (
	"context"
	"testing"
	"time"

	"HyperBot/service/api"
)

func newTestOutboundManager(t *testing.T) (*Manager, *fakeChannel, api.SessionKey) {
	t.Helper()
	ch := newFakeChannel("qq:102000099", api.IMPlatformQQ)
	mgr, err := NewManager(ManagerOptions{
		Port: &fakePort{submitted: make(chan string, 4)},
		Bindings: []Binding{
			{Channel: ch, AgentID: "main", AllowUsers: []string{"u1"}},
		},
		InboxDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	key, _, _ := mgr.replyBindings.ResolveOrCreate("main", ConversationKey{
		ChannelID: "qq:102000099",
		ChatType:  ChatTypeC2C,
		PeerID:    "peer-u1",
	}, "msg-1", time.Now())
	return mgr, ch, key
}

func emitRecord(mgr *Manager, key api.SessionKey, reqID string, rec api.Record) {
	mgr.handleEvent(context.Background(), api.GatewayEvent{
		Type:       api.EventRecord,
		SessionKey: key,
		RequestID:  reqID,
		Record:     &rec,
	})
}

func emitTurnFinish(mgr *Manager, key api.SessionKey, reqID string, tf api.TurnFinish) {
	mgr.handleEvent(context.Background(), api.GatewayEvent{
		Type:       api.EventTurnFinish,
		SessionKey: key,
		RequestID:  reqID,
		TurnFinish: &tf,
	})
}

func assertNoMessage(t *testing.T, ch *fakeChannel) {
	t.Helper()
	select {
	case msg := <-ch.sendCh:
		t.Fatalf("unexpected outbound message: %+v", msg)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestOutboundFallbackConsecutiveErrorsSendsOnlyLast(t *testing.T) {
	mgr, ch, key := newTestOutboundManager(t)
	emitRecord(mgr, key, "req-1", api.Record{Type: api.RecError, Text: "error #1"})
	emitRecord(mgr, key, "req-1", api.Record{Type: api.RecError, Text: "error #2"})
	emitRecord(mgr, key, "req-1", api.Record{Type: api.RecError, Text: "failed 3 times (last error: 401)"})
	emitTurnFinish(mgr, key, "req-1", api.TurnFinish{})

	got := waitMsg(t, ch)
	if got.Text != "[系统] 执行失败: failed 3 times (last error: 401)" {
		t.Fatalf("fallback text = %q, want last error", got.Text)
	}
	assertNoMessage(t, ch)
}

func TestOutboundFallbackRetryRecoveredWithText(t *testing.T) {
	mgr, ch, key := newTestOutboundManager(t)
	emitRecord(mgr, key, "req-2", api.Record{Type: api.RecError, Text: "transient 502"})
	emitRecord(mgr, key, "req-2", api.Record{
		Type: api.RecMessage,
		Msg:  &api.Message{Role: "assistant", Content: "final answer"},
	})
	emitTurnFinish(mgr, key, "req-2", api.TurnFinish{})

	got := waitMsg(t, ch)
	if got.Text != "final answer" {
		t.Fatalf("fallback text = %q, want final answer (not stale error)", got.Text)
	}
	assertNoMessage(t, ch)
}

func TestOutboundFallbackRetryRecoveredWithSendMessageSuppressesTrailingSummary(t *testing.T) {
	mgr, ch, key := newTestOutboundManager(t)
	emitRecord(mgr, key, "req-3", api.Record{Type: api.RecError, Text: "transient error"})
	res, err := mgr.Deliver(context.Background(), api.GatewayEvent{
		Type:       api.EventOutbound,
		SessionKey: key,
		RequestID:  "req-3",
		Outbound:   &api.OutboundMessage{Text: "tool reply"},
	})
	if err != nil || !res.Handled {
		t.Fatalf("Deliver = (%+v, %v)", res, err)
	}
	if first := waitMsg(t, ch); first.Text != "tool reply" {
		t.Fatalf("tool message = %q, want tool reply", first.Text)
	}
	emitRecord(mgr, key, "req-3", api.Record{
		Type: api.RecMessage,
		Msg:  &api.Message{Role: "assistant", Content: "sent!"},
	})
	emitTurnFinish(mgr, key, "req-3", api.TurnFinish{})

	assertNoMessage(t, ch)
}

func TestOutboundFallbackEarlySendMessageThenFailureSendsLastError(t *testing.T) {
	mgr, ch, key := newTestOutboundManager(t)
	res, err := mgr.Deliver(context.Background(), api.GatewayEvent{
		Type:       api.EventOutbound,
		SessionKey: key,
		RequestID:  "req-4",
		Outbound:   &api.OutboundMessage{Text: "working on it"},
	})
	if err != nil || !res.Handled {
		t.Fatalf("Deliver = (%+v, %v)", res, err)
	}
	if first := waitMsg(t, ch); first.Text != "working on it" {
		t.Fatalf("tool message = %q, want working on it", first.Text)
	}
	emitRecord(mgr, key, "req-4", api.Record{Type: api.RecError, Text: "boom #1"})
	emitRecord(mgr, key, "req-4", api.Record{Type: api.RecError, Text: "boom #2"})
	emitTurnFinish(mgr, key, "req-4", api.TurnFinish{})

	got := waitMsg(t, ch)
	if got.Text != "[系统] 执行失败: boom #2" {
		t.Fatalf("fallback text = %q, want last error after progress message", got.Text)
	}
	assertNoMessage(t, ch)
}

func TestOutboundFallbackSteerConsumedClearsEventsAndSentByTool(t *testing.T) {
	mgr, ch, key := newTestOutboundManager(t)
	emitRecord(mgr, key, "req-5", api.Record{Type: api.RecError, Text: "old error"})
	_, err := mgr.Deliver(context.Background(), api.GatewayEvent{
		Type:       api.EventOutbound,
		SessionKey: key,
		RequestID:  "req-5",
		Outbound:   &api.OutboundMessage{Text: "before steer"},
	})
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	_ = waitMsg(t, ch)

	mgr.handleEvent(context.Background(), api.GatewayEvent{
		Type:       api.EventSteerConsumed,
		SessionKey: key,
		RequestID:  "req-5",
	})
	// With no post-steer events, TurnFinish should send nothing because steer cleared Events.
	emitTurnFinish(mgr, key, "req-5", api.TurnFinish{})
	assertNoMessage(t, ch)

	// After steer, SentByTool is reset so a final assistant text is delivered.
	emitRecord(mgr, key, "req-6", api.Record{
		Type: api.RecMessage,
		Msg:  &api.Message{Role: "assistant", Content: "stale text"},
	})
	_, err = mgr.Deliver(context.Background(), api.GatewayEvent{
		Type:       api.EventOutbound,
		SessionKey: key,
		RequestID:  "req-6",
		Outbound:   &api.OutboundMessage{Text: "before steer 2"},
	})
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	_ = waitMsg(t, ch)
	mgr.handleEvent(context.Background(), api.GatewayEvent{
		Type:       api.EventSteerConsumed,
		SessionKey: key,
		RequestID:  "req-6",
	})
	emitRecord(mgr, key, "req-6", api.Record{
		Type: api.RecMessage,
		Msg:  &api.Message{Role: "assistant", Content: "after steer answer"},
	})
	emitTurnFinish(mgr, key, "req-6", api.TurnFinish{})

	got := waitMsg(t, ch)
	if got.Text != "after steer answer" {
		t.Fatalf("fallback text = %q, want after steer answer", got.Text)
	}
}

func TestOutboundFallbackCancelledSendsNothing(t *testing.T) {
	mgr, ch, key := newTestOutboundManager(t)
	emitRecord(mgr, key, "req-7", api.Record{Type: api.RecError, Text: "some error"})
	emitRecord(mgr, key, "req-7", api.Record{
		Type: api.RecMessage,
		Msg:  &api.Message{Role: "assistant", Content: "partial answer"},
	})
	emitTurnFinish(mgr, key, "req-7", api.TurnFinish{Cancelled: true, ErrText: "boom"})
	assertNoMessage(t, ch)
}

func TestOutboundFallbackRetryRecoveredWithSendMessageNoTrailingTextClearsPriorError(t *testing.T) {
	mgr, ch, key := newTestOutboundManager(t)
	emitRecord(mgr, key, "req-8", api.Record{Type: api.RecError, Text: "transient error"})
	res, err := mgr.Deliver(context.Background(), api.GatewayEvent{
		Type:       api.EventOutbound,
		SessionKey: key,
		RequestID:  "req-8",
		Outbound:   &api.OutboundMessage{Text: "tool reply"},
	})
	if err != nil || !res.Handled {
		t.Fatalf("Deliver = (%+v, %v)", res, err)
	}
	if first := waitMsg(t, ch); first.Text != "tool reply" {
		t.Fatalf("tool message = %q, want tool reply", first.Text)
	}
	emitTurnFinish(mgr, key, "req-8", api.TurnFinish{})
	assertNoMessage(t, ch)
}

func TestOutboundFallbackTurnFinishErrText(t *testing.T) {
	mgr, ch, key := newTestOutboundManager(t)
	emitTurnFinish(mgr, key, "req-9", api.TurnFinish{ErrText: "ensure agent failed"})

	got := waitMsg(t, ch)
	if got.Text != "[系统] 执行失败: ensure agent failed" {
		t.Fatalf("fallback text = %q, want ensure agent error", got.Text)
	}
	assertNoMessage(t, ch)
}
