package im

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/api"
	"HyperBot/service/layout"
)

type fakeChannel struct {
	id          string
	platform    string
	mu          sync.Mutex
	emit        func(context.Context, InboundMessage)
	ready       chan struct{}
	sendCh      chan OutboundMessage
	groupSendCh chan OutboundMessage
}

func newFakeChannel(id, platform string) *fakeChannel {
	return &fakeChannel{
		id:          id,
		platform:    platform,
		ready:       make(chan struct{}),
		sendCh:      make(chan OutboundMessage, 8),
		groupSendCh: make(chan OutboundMessage, 8),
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

func (f *fakeChannel) SendC2C(_ context.Context, msg OutboundMessage) (SendResult, error) {
	f.sendCh <- msg
	return SendResult{MessageID: "out-c2c-1"}, nil
}

func (f *fakeChannel) push(msg InboundMessage) {
	<-f.ready
	f.mu.Lock()
	emit := f.emit
	f.mu.Unlock()
	emit(context.Background(), msg)
}

type fakeGroupChannel struct {
	*fakeChannel
}

func newFakeGroupChannel(id, platform string) *fakeGroupChannel {
	return &fakeGroupChannel{fakeChannel: newFakeChannel(id, platform)}
}

func (f *fakeGroupChannel) SendGroup(_ context.Context, msg OutboundMessage) (SendResult, error) {
	f.groupSendCh <- msg
	return SendResult{MessageID: "out-grp-1"}, nil
}

type fakeBareChannel struct {
	id       string
	platform string
}

func (f *fakeBareChannel) ID() string                                          { return f.id }
func (f *fakeBareChannel) Platform() string                                    { return f.platform }
func (f *fakeBareChannel) Start(ctx context.Context, _ func(context.Context, InboundMessage)) error {
	<-ctx.Done()
	return nil
}

type fakeGroupOnlyChannel struct {
	id       string
	platform string
	mu       sync.Mutex
	emit     func(context.Context, InboundMessage)
	ready    chan struct{}
	sendCh   chan OutboundMessage
}

func newFakeGroupOnlyChannel(id, platform string) *fakeGroupOnlyChannel {
	return &fakeGroupOnlyChannel{
		id:       id,
		platform: platform,
		ready:    make(chan struct{}),
		sendCh:   make(chan OutboundMessage, 8),
	}
}

func (f *fakeGroupOnlyChannel) ID() string       { return f.id }
func (f *fakeGroupOnlyChannel) Platform() string { return f.platform }
func (f *fakeGroupOnlyChannel) Start(ctx context.Context, onMessage func(context.Context, InboundMessage)) error {
	f.mu.Lock()
	f.emit = onMessage
	f.mu.Unlock()
	close(f.ready)
	<-ctx.Done()
	return nil
}
func (f *fakeGroupOnlyChannel) SendGroup(_ context.Context, msg OutboundMessage) (SendResult, error) {
	f.sendCh <- msg
	return SendResult{MessageID: "out-grponly-1"}, nil
}
func (f *fakeGroupOnlyChannel) push(msg InboundMessage) {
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

func waitGroupMsg(t *testing.T, ch *fakeGroupChannel) OutboundMessage {
	t.Helper()
	select {
	case msg := <-ch.groupSendCh:
		return msg
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for outbound group message")
		return OutboundMessage{}
	}
}

type fakePort struct {
	submitted     chan string
	mu            sync.Mutex
	submittedKeys []api.SessionKey
	runningFn     func(api.SessionKey) bool
	roomStatusFn  func(api.SessionKey) api.RoomBufferStatus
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
func (p *fakePort) RoomStatus(key api.SessionKey) api.RoomBufferStatus {
	if p.roomStatusFn != nil {
		return p.roomStatusFn(key)
	}
	return api.RoomBufferStatus{SessionKey: key, QueuedMax: 3, WorkerMax: 16, DeferredMax: 16}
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
	cfgPath := filepath.Join(t.TempDir(), layout.AdaptersConfigFile)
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

type labeledFakeChannel struct {
	*fakeGroupChannel
	label string
}

func (l *labeledFakeChannel) SenderIDLabel() string { return l.label }

func TestManagerMultiChannelPerAgentRoutePrecedenceAndLabels(t *testing.T) {
	inboxDir := t.TempDir()
	bindingsPath := filepath.Join(inboxDir, layout.IMBindingsFile)
	cfgPath := filepath.Join(t.TempDir(), layout.AdaptersConfigFile)
	if err := os.WriteFile(cfgPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	port := &fakePort{submitted: make(chan string, 8)}
	qqDefault := newFakeChannel("qq:102000001", api.IMPlatformQQ)
	tgExtra := newFakeChannel("telegram:999001", api.IMPlatformTelegram)
	dtRouted := &labeledFakeChannel{
		fakeGroupChannel: newFakeGroupChannel("dingtalk:ding-1", "dingtalk"),
		label:            "open_id",
	}

	mgr, err := NewManager(ManagerOptions{
		Port: port,
		Bindings: []Binding{
			// 1 Agent ("main") 同时绑定 QQ 和 Telegram 两个渠道。
			{Channel: qqDefault, AgentID: "main", AllowUsers: []string{"*"}},
			{Channel: tgExtra, AgentID: "main", AllowUsers: []string{"*"}, SenderIDLabel: "custom_tg_id"},
			// 仅靠 Routes 分流的渠道，默认无绑定 AgentID。
			{Channel: dtRouted, AllowUsers: []string{"allowed-u"}},
		},
		Routes: []RouteRule{
			{ChannelID: "dingtalk:ding-1", AgentID: "main"},
			{ChannelID: "dingtalk:ding-1", ChatType: ChatTypeGroup, AgentID: "ops"},
			{ChannelID: "dingtalk:ding-1", ChatType: ChatTypeGroup, PeerID: "vip-g1", AgentID: "main"},
		},
		ConfigPath:   cfgPath,
		InboxDir:     inboxDir,
		BindingsPath: bindingsPath,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx) }()

	// 1. SenderIDLabeler 接口生效（未传 Binding.SenderIDLabel 时回退到接口返回值）。
	dtRouted.push(InboundMessage{ChannelID: "dingtalk:ding-1", PeerID: "u-bad", SenderID: "u-bad", MessageID: "dt-0", Text: "hi"})
	reject := waitMsg(t, dtRouted.fakeChannel)
	if !strings.Contains(reject.Text, "open_id") || !strings.Contains(reject.Text, "u-bad") {
		t.Fatalf("SenderIDLabeler reject text = %q, want open_id and u-bad", reject.Text)
	}

	// 2. 同一 Agent ("main") 收下 QQ 与 Telegram 两个渠道的消息。
	qqDefault.push(InboundMessage{ChannelID: "qq:102000001", PeerID: "q1", SenderID: "q1", MessageID: "q-m1", Text: "from qq"})
	<-port.submitted
	qqKey := port.lastKey()
	tgExtra.push(InboundMessage{ChannelID: "telegram:999001", PeerID: "t1", SenderID: "t1", MessageID: "t-m1", Text: "from tg"})
	<-port.submitted
	tgKey := port.lastKey()
	if qqKey.AgentID != "main" || tgKey.AgentID != "main" || qqKey.UserID == tgKey.UserID {
		t.Fatalf("multi-channel per agent keys = qq:%+v tg:%+v", qqKey, tgKey)
	}

	// 3. 路由优先级：精确 peer > chat_type > channel 默认。
	dtRouted.push(InboundMessage{ChannelID: "dingtalk:ding-1", ChatType: ChatTypeC2C, PeerID: "p-c2c", SenderID: "allowed-u", MessageID: "dt-1", Text: "c2c default"})
	<-port.submitted
	c2cKey := port.lastKey()
	dtRouted.push(InboundMessage{ChannelID: "dingtalk:ding-1", ChatType: ChatTypeGroup, PeerID: "g-normal", SenderID: "allowed-u", MessageID: "dt-2", Text: "group ops"})
	<-port.submitted
	groupOpsKey := port.lastKey()
	dtRouted.push(InboundMessage{ChannelID: "dingtalk:ding-1", ChatType: ChatTypeGroup, PeerID: "vip-g1", SenderID: "allowed-u", MessageID: "dt-3", Text: "vip group main"})
	<-port.submitted
	vipKey := port.lastKey()

	if c2cKey.AgentID != "main" || groupOpsKey.AgentID != "ops" || vipKey.AgentID != "main" {
		t.Fatalf("route precedence mismatch: c2c=%q group=%q vip=%q, want main/ops/main",
			c2cKey.AgentID, groupOpsKey.AgentID, vipKey.AgentID)
	}

	// 4. Binding.SenderIDLabel 优先级高于平台默认。
	if got := mgr.channels["telegram:999001"].senderIDLabel; got != "custom_tg_id" {
		t.Fatalf("Binding.SenderIDLabel = %q, want custom_tg_id", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Manager.Run exit error: %v", err)
	}

	// 5. 重启恢复时 router.Allows 校验保留合法的多 Agent 分流绑定，拒绝篡改后的路由。
	mgr2, err := NewManager(ManagerOptions{
		Port: &fakePort{submitted: make(chan string, 2)},
		Bindings: []Binding{
			{Channel: newFakeChannel("qq:102000001", api.IMPlatformQQ), AgentID: "main", AllowUsers: []string{"*"}},
			{Channel: newFakeChannel("telegram:999001", api.IMPlatformTelegram), AgentID: "main", AllowUsers: []string{"*"}},
			{Channel: &labeledFakeChannel{fakeGroupChannel: newFakeGroupChannel("dingtalk:ding-1", "dingtalk"), label: "open_id"}, AllowUsers: []string{"allowed-u"}},
		},
		Routes: []RouteRule{
			{ChannelID: "dingtalk:ding-1", AgentID: "main"},
			{ChannelID: "dingtalk:ding-1", ChatType: ChatTypeGroup, AgentID: "ops"},
			{ChannelID: "dingtalk:ding-1", ChatType: ChatTypeGroup, PeerID: "vip-g1", AgentID: "main"},
		},
		ConfigPath:   cfgPath,
		InboxDir:     inboxDir,
		BindingsPath: bindingsPath,
	})
	if err != nil {
		t.Fatalf("NewManager restart: %v", err)
	}
	if !mgr2.CanDeliver(c2cKey) || !mgr2.CanDeliver(groupOpsKey) || !mgr2.CanDeliver(vipKey) {
		t.Fatalf("restart delivery check failed: c2c=%v ops=%v vip=%v",
			mgr2.CanDeliver(c2cKey), mgr2.CanDeliver(groupOpsKey), mgr2.CanDeliver(vipKey))
	}

	// 若路由表变更（g-normal 改为 main），旧 ops 绑定重启后不得恢复。
	mgr3, err := NewManager(ManagerOptions{
		Port: &fakePort{submitted: make(chan string, 2)},
		Bindings: []Binding{
			{Channel: &labeledFakeChannel{fakeGroupChannel: newFakeGroupChannel("dingtalk:ding-1", "dingtalk"), label: "open_id"}, AllowUsers: []string{"allowed-u"}},
		},
		Routes: []RouteRule{
			{ChannelID: "dingtalk:ding-1", AgentID: "main"},
		},
		ConfigPath:   cfgPath,
		InboxDir:     inboxDir,
		BindingsPath: bindingsPath,
	})
	if err != nil {
		t.Fatalf("NewManager rerouted: %v", err)
	}
	if mgr3.CanDeliver(groupOpsKey) {
		t.Fatal("stale groupOpsKey must not be restored after route rule changed from ops to main")
	}

	// 若渠道降级为仅支持单聊（未实现 GroupChannel），重启后历史群聊绑定不得恢复。
	mgr4, err := NewManager(ManagerOptions{
		Port: &fakePort{submitted: make(chan string, 2)},
		Bindings: []Binding{
			{Channel: newFakeChannel("dingtalk:ding-1", "dingtalk"), AgentID: "main", AllowUsers: []string{"allowed-u"}},
		},
		ConfigPath:   cfgPath,
		InboxDir:     inboxDir,
		BindingsPath: bindingsPath,
	})
	if err != nil {
		t.Fatalf("NewManager c2c-only downgrade: %v", err)
	}
	if !mgr4.CanDeliver(c2cKey) || mgr4.CanDeliver(vipKey) {
		t.Fatalf("downgraded c2c-only channel delivery = (c2c:%v group:%v), want (true, false)",
			mgr4.CanDeliver(c2cKey), mgr4.CanDeliver(vipKey))
	}
}

func TestManagerChatTypeCapabilitiesAndDispatch(t *testing.T) {
	port := &fakePort{submitted: make(chan string, 8)}

	// 1. 既未实现 DirectChannel 也未实现 GroupChannel 的渠道启动即拒绝。
	if _, err := NewManager(ManagerOptions{
		Port:     port,
		Bindings: []Binding{{Channel: &fakeBareChannel{id: "bare:1", platform: "bare"}, AgentID: "main"}},
		InboxDir: t.TempDir(),
	}); err == nil || !strings.Contains(err.Error(), "DirectChannel or GroupChannel") {
		t.Fatalf("expected missing capability interface error, got %v", err)
	}

	// 2. 仅实现 DirectChannel 的渠道拒绝 group 路由规则。
	if _, err := NewManager(ManagerOptions{
		Port:     port,
		Bindings: []Binding{{Channel: newFakeChannel("qq:1", api.IMPlatformQQ), AllowUsers: []string{"*"}}},
		Routes:   []RouteRule{{ChannelID: "qq:1", ChatType: ChatTypeGroup, AgentID: "ops"}},
		InboxDir: t.TempDir(),
	}); err == nil || !strings.Contains(err.Error(), `does not support chat_type "group"`) {
		t.Fatalf("expected unsupported group route error, got %v", err)
	}

	// 3. 仅实现 GroupChannel 的渠道拒绝 c2c 路由规则。
	if _, err := NewManager(ManagerOptions{
		Port:     port,
		Bindings: []Binding{{Channel: newFakeGroupOnlyChannel("grp:1", "groupbot"), AllowUsers: []string{"*"}}},
		Routes:   []RouteRule{{ChannelID: "grp:1", ChatType: ChatTypeC2C, AgentID: "main"}},
		InboxDir: t.TempDir(),
	}); err == nil || !strings.Contains(err.Error(), `does not support chat_type "c2c"`) {
		t.Fatalf("expected unsupported c2c route error, got %v", err)
	}

	// 4. 验证双能力渠道按会话类型精准分发至 SendC2C / SendGroup，纯群渠道经 SendGroup 投递，单聊渠道静默丢弃意外入站的 group 消息。
	c2cOnly := newFakeChannel("qq:c2c", api.IMPlatformQQ)
	dual := newFakeGroupChannel("dingtalk:dual", api.IMPlatformDingTalk)
	groupOnly := newFakeGroupOnlyChannel("grp:only", "groupbot")

	mgr, err := NewManager(ManagerOptions{
		Port: port,
		Bindings: []Binding{
			{Channel: c2cOnly, AgentID: "main", AllowUsers: []string{"*"}},
			{Channel: dual, AgentID: "main", AllowUsers: []string{"*"}},
			{Channel: groupOnly, AllowUsers: []string{"*"}},
		},
		Routes: []RouteRule{
			{ChannelID: "grp:only", ChatType: ChatTypeGroup, AgentID: "ops"},
		},
		InboxDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx) }()

	// 单聊渠道收到异常 group 入站消息应被直接丢弃，不提交给 Port。
	c2cOnly.push(InboundMessage{ChannelID: "qq:c2c", ChatType: ChatTypeGroup, PeerID: "bad-grp", SenderID: "u1", MessageID: "bad-1", Text: "drop me"})
	c2cOnly.push(InboundMessage{ChannelID: "qq:c2c", ChatType: ChatTypeC2C, PeerID: "u1", SenderID: "u1", MessageID: "ok-1", Text: "keep me"})
	if got := <-port.submitted; !strings.Contains(got, "keep me") {
		t.Fatalf("expected group msg dropped and c2c msg delivered, got %q", got)
	}

	// 双能力渠道：单聊走 SendC2C，群聊走 SendGroup。
	dual.push(InboundMessage{ChannelID: "dingtalk:dual", ChatType: ChatTypeC2C, PeerID: "u-dm", SenderID: "u-dm", MessageID: "dm-1", Text: "hi dm"})
	<-port.submitted
	dmKey := port.lastKey()
	dual.push(InboundMessage{ChannelID: "dingtalk:dual", ChatType: ChatTypeGroup, PeerID: "g-team", SenderID: "u-dm", MessageID: "gp-1", Text: "hi team"})
	<-port.submitted
	grpKey := port.lastKey()

	if res, err := mgr.Deliver(ctx, api.GatewayEvent{Type: api.EventOutbound, SessionKey: dmKey, Outbound: &api.OutboundMessage{Text: "reply-dm"}}); err != nil || !res.Handled || res.MessageID != "out-c2c-1" {
		t.Fatalf("Deliver c2c = (%+v, %v)", res, err)
	}
	if dmOut := waitMsg(t, dual.fakeChannel); dmOut.PeerID != "u-dm" || dmOut.Text != "reply-dm" {
		t.Fatalf("SendC2C got %+v", dmOut)
	}
	if res, err := mgr.Deliver(ctx, api.GatewayEvent{Type: api.EventOutbound, SessionKey: grpKey, Outbound: &api.OutboundMessage{Text: "reply-grp"}}); err != nil || !res.Handled || res.MessageID != "out-grp-1" {
		t.Fatalf("Deliver group = (%+v, %v)", res, err)
	}
	if grpOut := waitGroupMsg(t, dual); grpOut.PeerID != "g-team" || grpOut.Text != "reply-grp" {
		t.Fatalf("SendGroup got %+v", grpOut)
	}

	// 纯群聊渠道：收到群消息并通过 SendGroup 投递。
	groupOnly.push(InboundMessage{ChannelID: "grp:only", ChatType: ChatTypeGroup, PeerID: "g-ops", SenderID: "u-ops", MessageID: "go-1", Text: "ops ping"})
	<-port.submitted
	opsKey := port.lastKey()
	if res, err := mgr.Deliver(ctx, api.GatewayEvent{Type: api.EventOutbound, SessionKey: opsKey, Outbound: &api.OutboundMessage{Text: "ops pong"}}); err != nil || !res.Handled || res.MessageID != "out-grponly-1" {
		t.Fatalf("Deliver group-only = (%+v, %v)", res, err)
	}
	select {
	case out := <-groupOnly.sendCh:
		if out.PeerID != "g-ops" || out.Text != "ops pong" {
			t.Fatalf("groupOnly SendGroup got %+v", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for group-only SendGroup")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Manager.Run exit error: %v", err)
	}
}

func TestIMStatusCommandReturnsMobileGraph(t *testing.T) {
	found := false
	for _, cmd := range builtinCommands {
		if cmd.Command == "/status" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("/status must be registered in IM builtinCommands")
	}

	ch := newFakeChannel("qq:bot-1", "qq")
	port := &fakePort{
		submitted: make(chan string, 4),
		roomStatusFn: func(key api.SessionKey) api.RoomBufferStatus {
			return api.RoomBufferStatus{
				SessionKey:     key,
				Running:        true,
				ActiveReqID:    "req-12345678",
				ActiveSource:   api.TurnSourceUser,
				ActiveTask:     "fix CI data race",
				ActiveElapsed:  "18s",
				ActivePhase:    api.TurnPhaseToolRunning,
				ActiveTools:    []string{"exec"},
				ActiveGoal:     "green pipeline",
				TodoProgress:   &api.RoomTodoProgress{Total: 4, Completed: 2, InProgress: "run race tests"},
				Queued:         []string{"user ping"},
				QueuedMax:      3,
				RunningWorkers: []api.RoomRunningWorker{{RunID: "wrk-11112222", AgentName: "Worker", Status: "running", Elapsed: "6s", Task: "inspect gateway locks"}},
				WorkerEvents:   []api.RoomWorkerEvent{{RunID: "wrk-33334444", AgentName: "Worker", Status: "completed", Elapsed: "4s"}},
				WorkerMax:      16,
				Deferred:       []string{"[Schedule] nightly"},
				DeferredMax:    16,
			}
		},
	}

	mgr, err := NewManager(ManagerOptions{
		Port:     port,
		Bindings: []Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"*"}}},
		InboxDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx) }()

	ch.push(InboundMessage{
		ChannelID: "qq:bot-1",
		ChatType:  ChatTypeC2C,
		PeerID:    "u-1",
		SenderID:  "u-1",
		MessageID: "m-status",
		Text:      "/status",
	})
	reply := waitMsg(t, ch)
	for _, want := range []string{
		"Room Status", "RUNNING", "tool_running (exec)", "18s",
		"task [user]: fix CI data race",
		"goal: green pipeline",
		"todo [2/4]: run race tests",
		"User Steer: 1 queued", "Worker Pool: 1 running", "inspect gateway locks",
		"Worker Done: 1 pending", "Scheduled: 1 queued", "user ping", "wrk-1111", "wrk-3333", "nightly",
	} {
		if !strings.Contains(reply.Text, want) {
			t.Fatalf("IM /status reply missing %q:\n%s", want, reply.Text)
		}
	}
	for _, forbidden := range []string{"Flow:", "├──", "└──", "│", "/3", "/16"} {
		if strings.Contains(reply.Text, forbidden) {
			t.Fatalf("IM /status reply must not contain %q:\n%s", forbidden, reply.Text)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Manager.Run exit error: %v", err)
	}
}

type flakyChannel struct {
	id        string
	attempts  atomic.Int32
	recovered chan struct{}
}

func (f *flakyChannel) ID() string       { return f.id }
func (f *flakyChannel) Platform() string { return "qq" }

func (f *flakyChannel) SendC2C(context.Context, OutboundMessage) (SendResult, error) {
	return SendResult{MessageID: "ok"}, nil
}

func (f *flakyChannel) Start(ctx context.Context, _ func(context.Context, InboundMessage)) error {
	switch f.attempts.Add(1) {
	case 1:
		return errors.New("simulated 401/disconnect failure")
	case 2:
		panic("simulated channel panic")
	default:
		close(f.recovered)
		<-ctx.Done()
		return nil
	}
}

type blockingAdapter struct{}

func (blockingAdapter) Name() string { return "healthy" }
func (blockingAdapter) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func TestManagerIsolatesChannelFailureAndAutoRecovers(t *testing.T) {
	bad := &flakyChannel{id: "qq:bad", recovered: make(chan struct{})}
	healthy := newFakeChannel("qq:healthy", "qq")
	port := &fakePort{submitted: make(chan string, 4)}

	mgr, err := NewManager(ManagerOptions{
		Port: port,
		Bindings: []Binding{
			{Channel: bad, AgentID: "main", AllowUsers: []string{"*"}},
			{Channel: healthy, AgentID: "main", AllowUsers: []string{"*"}},
		},
		InboxDir:                t.TempDir(),
		ChannelRestartInitDelay: 5 * time.Millisecond,
		ChannelRestartMaxDelay:  20 * time.Millisecond,
		ChannelStableRunMin:     1 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- adapter.RunAll(ctx, mgr, blockingAdapter{})
	}()

	// 故障渠道在错误和 panic 后必须自动重启恢复，不得取消共享 ctx 或杀掉 RunAll。
	select {
	case <-bad.recovered:
	case <-time.After(3 * time.Second):
		t.Fatalf("bad channel did not recover; attempts=%d", bad.attempts.Load())
	}
	if bad.attempts.Load() != 3 {
		t.Fatalf("bad channel attempts = %d, want 3", bad.attempts.Load())
	}

	// 健康渠道在整个故障恢复期间必须持续正常接收并分发入站消息。
	healthy.push(InboundMessage{
		ChannelID: "qq:healthy",
		ChatType:  ChatTypeC2C,
		PeerID:    "u-1",
		SenderID:  "u-1",
		MessageID: "m-ok",
		Text:      "still alive",
	})
	select {
	case got := <-port.submitted:
		if !strings.Contains(got, "still alive") {
			t.Fatalf("unexpected submitted prompt: %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("healthy channel did not deliver message while bad channel failed and recovered")
	}

	select {
	case err := <-runDone:
		t.Fatalf("RunAll exited prematurely with err=%v", err)
	default:
	}

	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("RunAll exit error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunAll did not shut down cleanly after cancel")
	}
}

