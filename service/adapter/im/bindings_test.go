package im

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"HyperBot/service/api"
)

func TestReplyBindingsPersistenceAndProactiveDeliveryAfterRestart(t *testing.T) {
	inboxDir := t.TempDir()
	bindingsPath := filepath.Join(inboxDir, DefaultBindingsFile)
	cfgPath := filepath.Join(t.TempDir(), "adapters.json")
	if err := os.WriteFile(cfgPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. 第一代运行期：收到入站消息后建立并持久化路由（不含 ReplyToMsgID）。
	port1 := &fakePort{submitted: make(chan string, 4)}
	ch1 := newFakeChannel("qq:102000099", api.IMPlatformQQ)
	mgr1, err := NewManager(ManagerOptions{
		Port: port1,
		Bindings: []Binding{
			{Channel: ch1, AgentID: "main", AllowUsers: []string{"u1"}},
		},
		ConfigPath: cfgPath,
		InboxDir:   inboxDir,
	})
	if err != nil {
		t.Fatalf("NewManager 1: %v", err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- mgr1.Run(ctx1) }()

	ch1.push(InboundMessage{
		ChannelID: "qq:102000099",
		ChatType:  ChatTypeC2C,
		PeerID:    "peer-u1",
		SenderID:  "u1",
		MessageID: "msg-yesterday",
		Text:      "remind me tomorrow",
	})
	<-port1.submitted

	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("mgr1 exit: %v", err)
	}

	raw, err := os.ReadFile(bindingsPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", bindingsPath, err)
	}
	if strings.Contains(string(raw), "msg-yesterday") {
		t.Fatalf("persisted reply_bindings must NOT store ReplyToMsgID: %s", raw)
	}

	// 向文件额外写入一条已删除渠道的脏条目和一条 Agent 不匹配的条目，验证重启恢复会安全过滤。
	var doc persistedBindingsFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Bindings = append(doc.Bindings,
		persistedBinding{
			AgentID:   "main",
			UserID:    "qq:deleted:u2",
			SessionID: "qq:deleted:u2",
			ChannelID: "qq:deleted",
			ChatType:  ChatTypeC2C,
			PeerID:    "u2",
			UpdatedAt: time.Now().UTC(),
		},
		persistedBinding{
			AgentID:   "ops",
			UserID:    "qq:102000099:u3",
			SessionID: "qq:102000099:u3",
			ChannelID: "qq:102000099",
			ChatType:  ChatTypeC2C,
			PeerID:    "u3",
			UpdatedAt: time.Now().UTC(),
		},
	)
	patched, _ := json.MarshalIndent(doc, "", "  ")
	if err := os.WriteFile(bindingsPath, patched, 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. 第二代重启后：未收到任何新入站消息，直接触发出站推送与兜底回复。
	port2 := &fakePort{submitted: make(chan string, 4)}
	ch2 := newFakeChannel("qq:102000099", api.IMPlatformQQ)
	mgr2, err := NewManager(ManagerOptions{
		Port: port2,
		Bindings: []Binding{
			{Channel: ch2, AgentID: "main", AllowUsers: []string{"u1"}},
		},
		ConfigPath: cfgPath,
		InboxDir:   inboxDir,
	})
	if err != nil {
		t.Fatalf("NewManager 2: %v", err)
	}

	restoredKey := api.SessionKey{
		AgentID:   "main",
		UserID:    "qq:102000099:u1",
		SessionID: "qq:102000099:peer-u1",
	}
	staleKey := api.SessionKey{
		AgentID:   "main",
		UserID:    "qq:deleted:u2",
		SessionID: "qq:deleted:u2",
	}

	// 仅合法有效绑定被恢复，且 ReplyToMsgID 为空。
	mgr2.mu.Lock()
	gotRestored, hasRestored := mgr2.replyBindings[restoredKey]
	_, hasDeleted := mgr2.replyBindings[staleKey]
	mgr2.mu.Unlock()
	if !hasRestored || gotRestored.ReplyToMsgID != "" || gotRestored.PeerID != "peer-u1" {
		t.Fatalf("restored binding = (%+v, %v), want ReplyToMsgID empty", gotRestored, hasRestored)
	}
	if hasDeleted {
		t.Fatal("stale binding for removed channel must not be restored")
	}
	if !mgr2.CanDeliver(restoredKey) {
		t.Fatalf("CanDeliver(%+v) = false, want true", restoredKey)
	}
	if mgr2.CanDeliver(staleKey) {
		t.Fatalf("CanDeliver(%+v) = true, want false", staleKey)
	}
	if mgr2.CanDeliver(api.SessionKey{AgentID: "main", UserID: "tui", SessionID: "s1"}) {
		t.Fatal("CanDeliver(unmatched tui key) = true, want false")
	}

	// 2a. 主动 send_message (EventOutbound) 命中恢复的绑定，主动发送且不携带过期 ReplyToMsgID。
	res, err := mgr2.Deliver(context.Background(), api.GatewayEvent{
		Type:       api.EventOutbound,
		SessionKey: restoredKey,
		RequestID:  "sched-req-1",
		Outbound:   &api.OutboundMessage{Text: "morning reminder"},
	})
	if err != nil || !res.Handled || res.Channel != "qq:102000099" {
		t.Fatalf("proactive Deliver = (%+v, %v)", res, err)
	}
	out1 := waitMsg(t, ch2)
	if out1.Text != "morning reminder" || out1.PeerID != "peer-u1" || out1.ReplyToMsgID != "" {
		t.Fatalf("proactive outbound message = %+v", out1)
	}

	// 2b. 主动轮次走常规助手文本兜底 (EventRecord + EventTurnFinish) 也能命中恢复的绑定并主动发出。
	mgr2.handleEvent(context.Background(), api.GatewayEvent{
		Type:       api.EventRecord,
		SessionKey: restoredKey,
		RequestID:  "sched-req-2",
		Record: &api.Record{
			Type: api.RecMessage,
			Msg:  &api.Message{Role: "assistant", Content: "scheduled summary"},
		},
	})
	mgr2.handleEvent(context.Background(), api.GatewayEvent{
		Type:       api.EventTurnFinish,
		SessionKey: restoredKey,
		RequestID:  "sched-req-2",
		TurnFinish: &api.TurnFinish{},
	})
	out2 := waitMsg(t, ch2)
	if out2.Text != "scheduled summary" || out2.PeerID != "peer-u1" || out2.ReplyToMsgID != "" {
		t.Fatalf("proactive fallback message = %+v", out2)
	}
}
