package im

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/api"
)

type fakeChannel struct {
	id       string
	platform string
	mu       sync.Mutex
	emit     func(context.Context, InboundMessage)
	ready    chan struct{}
	sendCh   chan OutboundMessage
}

func newFakeChannel(id, platform string) *fakeChannel {
	return &fakeChannel{
		id:       id,
		platform: platform,
		ready:    make(chan struct{}),
		sendCh:   make(chan OutboundMessage, 8),
	}
}

func (f *fakeChannel) ID() string       { return f.id }
func (f *fakeChannel) Platform() string { return f.platform }

func (f *fakeChannel) Start(ctx context.Context, onMessage func(context.Context, InboundMessage)) error {
	f.mu.Lock()
	f.emit = onMessage
	f.mu.Unlock()
	close(f.ready)
	<-ctx.Done()
	return nil
}

func (f *fakeChannel) Send(_ context.Context, msg OutboundMessage) (SendResult, error) {
	f.sendCh <- msg
	return SendResult{MessageID: "out-1"}, nil
}

func (f *fakeChannel) push(msg InboundMessage) {
	<-f.ready
	f.mu.Lock()
	emit := f.emit
	f.mu.Unlock()
	emit(context.Background(), msg)
}

func waitMsg(t *testing.T, ch *fakeChannel) OutboundMessage {
	t.Helper()
	select {
	case msg := <-ch.sendCh:
		return msg
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for outbound message")
		return OutboundMessage{}
	}
}

type fakePort struct {
	submitted     chan string
	mu            sync.Mutex
	submittedKeys []api.SessionKey
	runningFn     func(api.SessionKey) bool
}

func (p *fakePort) HasAgent(agentID string) bool {
	return agentID == "main" || agentID == "ops"
}

func (p *fakePort) Submit(key api.SessionKey, prompt string) (string, bool, bool) {
	p.mu.Lock()
	p.submittedKeys = append(p.submittedKeys, key)
	p.mu.Unlock()
	p.submitted <- prompt
	return "req-1", false, true
}

func (p *fakePort) SubmitDeferred(api.SessionKey, string) (string, bool, bool) {
	return "", false, false
}

func (p *fakePort) StartGoal(api.SessionKey, string) error { return nil }
func (p *fakePort) RunState(key api.SessionKey) api.RunState {
	if p.runningFn != nil {
		return api.RunState{Running: p.runningFn(key)}
	}
	return api.RunState{}
}
func (p *fakePort) InterruptAndDrainQueued(api.SessionKey) ([]string, bool) {
	return nil, false
}
func (p *fakePort) Reload(string) error { return nil }
func (p *fakePort) SubscribeEvents(func(context.Context, api.GatewayEvent)) func() {
	return func() {}
}
func (p *fakePort) RegisterOutboundHandler(api.OutboundHandler) func() {
	return func() {}
}

func (p *fakePort) lastKey() api.SessionKey {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.submittedKeys) == 0 {
		return api.SessionKey{}
	}
	return p.submittedKeys[len(p.submittedKeys)-1]
}

func TestManagerMultiPlatformRejectLabelAndGenericAllowUsersHotReload(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), adapter.DefaultConfigFile)
	initial := []byte(`{"im":{"channels":{"tg-main":{"type":"telegram","enabled":true,"bot_token":"999001:secret"}}}}`)
	if err := os.WriteFile(cfgPath, initial, 0o600); err != nil {
		t.Fatal(err)
	}

	port := &fakePort{submitted: make(chan string, 4)}
	tg := newFakeChannel("telegram:999001", "telegram")
	qq := newFakeChannel("qq:102000001", api.IMPlatformQQ)

	mgr, err := NewManager(ManagerOptions{
		Port: port,
		Bindings: []Binding{
			{Channel: tg, AgentID: "main", AllowUsers: nil},
			{Channel: qq, AgentID: "ops", AllowUsers: nil},
		},
		ConfigPath: cfgPath,
		InboxDir:   t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx) }()

	// 1. Telegram 未授权回复应显示 user_id 而非 user_openid，并提示修改 adapters.json。
	tg.push(InboundMessage{ChannelID: "telegram:999001", PeerID: "tg-42", SenderID: "tg-42", MessageID: "tg-m1", Text: "hello"})
	tgReject := waitMsg(t, tg)
	if !strings.Contains(tgReject.Text, "user_id") || strings.Contains(tgReject.Text, "user_openid") || !strings.Contains(tgReject.Text, "tg-42") || !strings.Contains(tgReject.Text, "adapters.json") {
		t.Fatalf("telegram reject text = %q, want user_id, tg-42, and adapters.json (no user_openid)", tgReject.Text)
	}

	// 2. QQ 未授权回复仍应显示 user_openid。
	qq.push(InboundMessage{ChannelID: "qq:102000001", PeerID: "qq-open-1", SenderID: "qq-open-1", MessageID: "qq-m1", Text: "hello"})
	qqReject := waitMsg(t, qq)
	if !strings.Contains(qqReject.Text, "user_openid") || !strings.Contains(qqReject.Text, "qq-open-1") {
		t.Fatalf("qq reject text = %q, want user_openid and qq-open-1", qqReject.Text)
	}

	// 3. 热更新 adapters.json 中 Telegram allow_users（确保触发 mtime/size 变化）后下一条消息立即放行。
	updated := []byte(`{"im":{"channels":{"tg-main":{"type":"telegram","enabled":true,"bot_token":"999001:secret","allow_users":["tg-42"]}}}}`)
	if err := os.WriteFile(cfgPath, updated, 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(cfgPath, future, future)

	tg.push(InboundMessage{ChannelID: "telegram:999001", PeerID: "tg-42", SenderID: "tg-42", MessageID: "tg-m2", Text: "hi again"})
	select {
	case prompt := <-port.submitted:
		if !strings.Contains(prompt, "hi again") {
			t.Fatalf("unexpected submitted prompt: %q", prompt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected hot-reloaded telegram user tg-42 to be allowed")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Manager.Run exit error: %v", err)
	}
}
