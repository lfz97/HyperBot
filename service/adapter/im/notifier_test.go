package im

import (
	"context"
	"strings"
	"testing"
	"time"

	"HyperBot/service/api"
)

func TestFormatSystemText(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "whitespace", in: "   \n\t ", want: ""},
		{name: "single line", in: "已开启新会话。", want: "[系统] 已开启新会话。"},
		{name: "multiline", in: "可用指令:\n/new - 开启新会话", want: "[系统] 可用指令:\n/new - 开启新会话"},
		{name: "already prefixed space", in: QueuedNoticeText, want: QueuedNoticeText},
		{name: "already prefixed newline", in: "[系统]\n内容", want: "[系统]\n内容"},
		{name: "prefix only", in: "[系统]", want: "[系统]"},
		{name: "bracket word without separator", in: "[系统]已上线", want: "[系统] [系统]已上线"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatSystemText(tc.in); got != tc.want {
				t.Fatalf("formatSystemText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestManagerNotifyChannelC2C(t *testing.T) {
	ch := newReadyFakeGroupChannel("qq:sys", api.IMPlatformQQ)
	port := &fakePort{submitted: make(chan string, 2)}
	mgr, err := NewManager(ManagerOptions{
		Port:     port,
		Bindings: []Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"u1"}}},
		InboxDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	now := time.Now().UTC()
	mgr.replyBindings.ResolveOrCreate("main", ConversationKey{ChannelID: "qq:sys", ChatType: ChatTypeC2C, PeerID: "u1"}, "m1", now)
	mgr.replyBindings.ResolveOrCreate("main", ConversationKey{ChannelID: "qq:sys", ChatType: ChatTypeC2C, PeerID: "u-revoked"}, "m2", now)
	mgr.replyBindings.ResolveOrCreate("main", ConversationKey{ChannelID: "qq:sys", ChatType: ChatTypeGroup, PeerID: "grp-1"}, "m3", now)

	// 1. 空白文本 / 未知渠道 / nil Manager 静默忽略。
	var nilMgr *Manager
	nilMgr.NotifyChannelC2C(context.Background(), "qq:sys", "ignored")
	mgr.NotifyChannelC2C(context.Background(), "qq:sys", "   \n\t ")
	mgr.NotifyChannelC2C(context.Background(), "qq:missing", "ignored")

	// 2. 普通文本自动打 [系统] 标签，支持 nil ctx，仅推送给允许的单聊用户，不群发。
	var nilCtx context.Context
	mgr.NotifyChannelC2C(nilCtx, " qq:sys ", "服务即将重启。")

	// 3. 已带 [系统] 前缀的文本保持幂等，不重复打标。
	mgr.NotifyChannelC2C(context.Background(), "qq:sys", "[系统] 维护完成。")

	ch.mu.Lock()
	gotC2C := append([]OutboundMessage(nil), ch.sentC2C...)
	gotGrp := len(ch.sentGroup)
	ch.mu.Unlock()

	if gotGrp != 0 {
		t.Fatalf("group chat must not receive system broadcast, got %d", gotGrp)
	}
	if len(gotC2C) != 2 {
		t.Fatalf("sentC2C count = %d, want 2: %+v", len(gotC2C), gotC2C)
	}
	if gotC2C[0].PeerID != "u1" || gotC2C[0].ReplyToMsgID != "" || gotC2C[0].Text != "[系统] 服务即将重启。" {
		t.Fatalf("gotC2C[0] = %+v", gotC2C[0])
	}
	if gotC2C[1].PeerID != "u1" || gotC2C[1].ReplyToMsgID != "" || gotC2C[1].Text != "[系统] 维护完成。" || strings.Count(gotC2C[1].Text, SystemNoticePrefix) != 1 {
		t.Fatalf("gotC2C[1] = %+v", gotC2C[1])
	}
}

func TestManagerNotifyChannelC2CConcurrencyAndPanicIsolation(t *testing.T) {
	ch := newReadyFakeGroupChannel("qq:conc", api.IMPlatformQQ)
	ch.sendFn = func(ctx context.Context, msg OutboundMessage) (SendResult, error) {
		switch msg.PeerID {
		case "u-block":
			<-ctx.Done()
			return SendResult{}, ctx.Err()
		case "u-panic":
			panic("simulated sdk panic")
		default:
			ch.notifyC2C <- msg
			return SendResult{MessageID: "ok-" + msg.PeerID}, nil
		}
	}
	port := &fakePort{submitted: make(chan string, 2)}
	mgr, err := NewManager(ManagerOptions{
		Port:     port,
		Bindings: []Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"*"}}},
		InboxDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	now := time.Now().UTC()
	mgr.replyBindings.ResolveOrCreate("main", ConversationKey{ChannelID: "qq:conc", ChatType: ChatTypeC2C, PeerID: "u-block"}, "m1", now)
	mgr.replyBindings.ResolveOrCreate("main", ConversationKey{ChannelID: "qq:conc", ChatType: ChatTypeC2C, PeerID: "u-panic"}, "m2", now)
	mgr.replyBindings.ResolveOrCreate("main", ConversationKey{ChannelID: "qq:conc", ChatType: ChatTypeC2C, PeerID: "u-ok"}, "m3", now)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.NotifyChannelC2C(ctx, "qq:conc", "并发测试消息")
	}()

	// u-ok 必须在 u-block 超时前就收到通知（且不受 u-panic 影响）。
	select {
	case msg := <-ch.notifyC2C:
		if msg.PeerID != "u-ok" || msg.Text != "[系统] 并发测试消息" {
			t.Fatalf("unexpected concurrent notice: %+v", msg)
		}
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("u-ok was blocked by u-block or killed by u-panic")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("NotifyChannelC2C did not finish promptly after ctx cancel")
	}
}
