package im

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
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

func (f *fakeBareChannel) ID() string       { return f.id }
func (f *fakeBareChannel) Platform() string { return f.platform }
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
	hasAgentFn    func(string) bool
	runningFn     func(api.SessionKey) bool
	roomStatusFn  func(api.SessionKey) api.RoomBufferStatus
}

func (p *fakePort) HasAgent(agentID string) bool {
	if p.hasAgentFn != nil {
		return p.hasAgentFn(agentID)
	}
	return agentID == "main" || agentID == "ops" || agentID == "dev"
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
	port := &fakePort{submitted: make(chan string, 4)}
	tg := newFakeChannel("telegram:999001", "telegram")
	qq := newFakeChannel("qq:102000001", api.IMPlatformQQ)

	mgr, err := NewManager(ManagerOptions{
		Port: port,
		Bindings: []Binding{
			{Channel: tg, AgentID: "main", AllowUsers: nil},
			{Channel: qq, AgentID: "ops", AllowUsers: nil},
		},
		InboxDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx) }()

	// 1. Telegram 未授权回复应显示 user_id 而非 user_openid，并提示执行 /im。
	tg.push(InboundMessage{ChannelID: "telegram:999001", PeerID: "tg-42", SenderID: "tg-42", MessageID: "tg-m1", Text: "hello"})
	tgReject := waitMsg(t, tg)
	if !strings.Contains(tgReject.Text, "user_id") || strings.Contains(tgReject.Text, "user_openid") || !strings.Contains(tgReject.Text, "tg-42") || !strings.Contains(tgReject.Text, "/im") {
		t.Fatalf("telegram reject text = %q, want user_id, tg-42, and /im (no user_openid)", tgReject.Text)
	}

	// 2. QQ 未授权回复仍应显示 user_openid。
	qq.push(InboundMessage{ChannelID: "qq:102000001", PeerID: "qq-open-1", SenderID: "qq-open-1", MessageID: "qq-m1", Text: "hello"})
	qqReject := waitMsg(t, qq)
	if !strings.Contains(qqReject.Text, "user_openid") || !strings.Contains(qqReject.Text, "qq-open-1") {
		t.Fatalf("qq reject text = %q, want user_openid and qq-open-1", qqReject.Text)
	}

	// 3. 推送式热更新：归属 agentID 不一致时拒绝覆盖；一致时下一条消息立即放行。
	mgr.UpdateAllowUsers("telegram:999001", "ops", []string{"tg-42"})
	tg.push(InboundMessage{ChannelID: "telegram:999001", PeerID: "tg-42", SenderID: "tg-42", MessageID: "tg-m1b", Text: "still blocked"})
	tgReject2 := waitMsg(t, tg)
	if !strings.Contains(tgReject2.Text, "allow_users") {
		t.Fatalf("mismatched agentID UpdateAllowUsers must not allow tg-42, got %q", tgReject2.Text)
	}

	mgr.UpdateAllowUsers("telegram:999001", "main", []string{"tg-42"})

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

func TestManagerOneToOneBindingsAndLabels(t *testing.T) {
	inboxDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), layout.IMDBFile)

	port := &fakePort{submitted: make(chan string, 8)}
	qqDefault := newFakeChannel("qq:102000001", api.IMPlatformQQ)
	tgExtra := newFakeChannel("telegram:999001", api.IMPlatformTelegram)
	dtOps := &labeledFakeChannel{
		fakeGroupChannel: newFakeGroupChannel("dingtalk:ding-1", "dingtalk"),
		label:            "open_id",
	}

	mgr, err := NewManager(ManagerOptions{
		Port: port,
		Bindings: []Binding{
			// 严格 1:1：main -> QQ，dev -> Telegram，ops -> DingTalk。
			{Channel: qqDefault, AgentID: "main", AllowUsers: []string{"*"}},
			{Channel: tgExtra, AgentID: "dev", AllowUsers: []string{"*"}, SenderIDLabel: "custom_tg_id"},
			{Channel: dtOps, AgentID: "ops", AllowUsers: []string{"allowed-u"}},
		},
		DBPath:   dbPath,
		InboxDir: inboxDir,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx) }()

	// 1. SenderIDLabeler 接口生效（未传 Binding.SenderIDLabel 时回退到接口返回值）。
	dtOps.push(InboundMessage{ChannelID: "dingtalk:ding-1", PeerID: "u-bad", SenderID: "u-bad", MessageID: "dt-0", Text: "hi"})
	reject := waitMsg(t, dtOps.fakeChannel)
	if !strings.Contains(reject.Text, "open_id") || !strings.Contains(reject.Text, "u-bad") {
		t.Fatalf("SenderIDLabeler reject text = %q, want open_id and u-bad", reject.Text)
	}

	// 2. QQ 路由到 main，Telegram 路由到 dev，且 UserID 彼此隔离。
	qqDefault.push(InboundMessage{ChannelID: "qq:102000001", PeerID: "q1", SenderID: "q1", MessageID: "q-m1", Text: "from qq"})
	<-port.submitted
	qqKey := port.lastKey()
	tgExtra.push(InboundMessage{ChannelID: "telegram:999001", PeerID: "t1", SenderID: "t1", MessageID: "t-m1", Text: "from tg"})
	<-port.submitted
	tgKey := port.lastKey()
	if qqKey.AgentID != "main" || tgKey.AgentID != "dev" || qqKey.UserID == tgKey.UserID {
		t.Fatalf("1:1 channel keys = qq:%+v tg:%+v", qqKey, tgKey)
	}

	// 3. DingTalk 渠道的单聊与群聊全部归属 "ops"，且按 chat_type + peer 隔离 UserID。
	dtOps.push(InboundMessage{ChannelID: "dingtalk:ding-1", ChatType: ChatTypeC2C, PeerID: "p-c2c", SenderID: "allowed-u", MessageID: "dt-1", Text: "c2c ops"})
	<-port.submitted
	c2cKey := port.lastKey()
	dtOps.push(InboundMessage{ChannelID: "dingtalk:ding-1", ChatType: ChatTypeGroup, PeerID: "g-team", SenderID: "allowed-u", MessageID: "dt-2", Text: "group ops"})
	<-port.submitted
	groupKey := port.lastKey()

	if c2cKey.AgentID != "ops" || groupKey.AgentID != "ops" || c2cKey.UserID == groupKey.UserID {
		t.Fatalf("dingtalk ops keys mismatch: c2c=%+v group=%+v", c2cKey, groupKey)
	}

	// 4. Binding.SenderIDLabel 优先级高于平台默认。
	if got := mgr.channels["telegram:999001"].senderIDLabel; got != "custom_tg_id" {
		t.Fatalf("Binding.SenderIDLabel = %q, want custom_tg_id", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Manager.Run exit error: %v", err)
	}
	_ = mgr.Close()

	// 5. 重启恢复：绑定一致时保留会话。
	mgr2, err := NewManager(ManagerOptions{
		Port: &fakePort{submitted: make(chan string, 2)},
		Bindings: []Binding{
			{Channel: newFakeChannel("qq:102000001", api.IMPlatformQQ), AgentID: "main", AllowUsers: []string{"*"}},
			{Channel: newFakeChannel("telegram:999001", api.IMPlatformTelegram), AgentID: "dev", AllowUsers: []string{"*"}},
			{Channel: &labeledFakeChannel{fakeGroupChannel: newFakeGroupChannel("dingtalk:ding-1", "dingtalk"), label: "open_id"}, AgentID: "ops", AllowUsers: []string{"allowed-u"}},
		},
		DBPath:   dbPath,
		InboxDir: inboxDir,
	})
	if err != nil {
		t.Fatalf("NewManager restart: %v", err)
	}
	defer func() { _ = mgr2.Close() }()
	if !mgr2.CanDeliver(qqKey) || !mgr2.CanDeliver(tgKey) || !mgr2.CanDeliver(c2cKey) || !mgr2.CanDeliver(groupKey) {
		t.Fatalf("restart delivery check failed: qq=%v tg=%v c2c=%v group=%v",
			mgr2.CanDeliver(qqKey), mgr2.CanDeliver(tgKey), mgr2.CanDeliver(c2cKey), mgr2.CanDeliver(groupKey))
	}

	// 若渠道改绑到 main，重启后旧 ops 绑定不得恢复。
	mgr3, err := NewManager(ManagerOptions{
		Port: &fakePort{submitted: make(chan string, 2)},
		Bindings: []Binding{
			{Channel: &labeledFakeChannel{fakeGroupChannel: newFakeGroupChannel("dingtalk:ding-1", "dingtalk"), label: "open_id"}, AgentID: "main", AllowUsers: []string{"allowed-u"}},
		},
		DBPath:   dbPath,
		InboxDir: inboxDir,
	})
	if err != nil {
		t.Fatalf("NewManager rebound: %v", err)
	}
	defer func() { _ = mgr3.Close() }()
	if mgr3.CanDeliver(c2cKey) || mgr3.CanDeliver(groupKey) {
		t.Fatalf("stale ops keys must not be restored after channel rebound to main: c2c=%v group=%v",
			mgr3.CanDeliver(c2cKey), mgr3.CanDeliver(groupKey))
	}

	// 若渠道降级为仅支持单聊（未实现 GroupChannel），重启后历史群聊绑定不得恢复。
	mgr4, err := NewManager(ManagerOptions{
		Port: &fakePort{submitted: make(chan string, 2)},
		Bindings: []Binding{
			{Channel: newFakeChannel("dingtalk:ding-1", "dingtalk"), AgentID: "ops", AllowUsers: []string{"allowed-u"}},
		},
		DBPath:   dbPath,
		InboxDir: inboxDir,
	})
	if err != nil {
		t.Fatalf("NewManager c2c-only downgrade: %v", err)
	}
	defer func() { _ = mgr4.Close() }()
	if !mgr4.CanDeliver(c2cKey) || mgr4.CanDeliver(groupKey) {
		t.Fatalf("downgraded c2c-only channel delivery = (c2c:%v group:%v), want (true, false)",
			mgr4.CanDeliver(c2cKey), mgr4.CanDeliver(groupKey))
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

	// 2. 缺失 AgentID 的绑定启动即拒绝。
	if _, err := NewManager(ManagerOptions{
		Port:     port,
		Bindings: []Binding{{Channel: newFakeChannel("qq:1", api.IMPlatformQQ), AllowUsers: []string{"*"}}},
		InboxDir: t.TempDir(),
	}); err == nil || !strings.Contains(err.Error(), "agent id is required") {
		t.Fatalf("expected missing agent id error, got %v", err)
	}

	// 3. 引用未知 AgentID 的绑定启动即拒绝。
	if _, err := NewManager(ManagerOptions{
		Port:     port,
		Bindings: []Binding{{Channel: newFakeChannel("qq:2", api.IMPlatformQQ), AgentID: "ghost", AllowUsers: []string{"*"}}},
		InboxDir: t.TempDir(),
	}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected unknown agent error, got %v", err)
	}

	// 3b. 严格 1:1：两个渠道绑定到同一个 Agent 启动即拒绝。
	if _, err := NewManager(ManagerOptions{
		Port: port,
		Bindings: []Binding{
			{Channel: newFakeChannel("qq:dup1", api.IMPlatformQQ), AgentID: "main", AllowUsers: []string{"*"}},
			{Channel: newFakeChannel("telegram:dup2", api.IMPlatformTelegram), AgentID: "main", AllowUsers: []string{"*"}},
		},
		InboxDir: t.TempDir(),
	}); err == nil || !strings.Contains(err.Error(), "already bound") {
		t.Fatalf("expected duplicate agent binding error, got %v", err)
	}

	// 4. 验证双能力渠道按会话类型精准分发至 SendC2C / SendGroup，纯群渠道经 SendGroup 投递，单聊渠道静默丢弃意外入站的 group 消息。
	c2cOnly := newFakeChannel("qq:c2c", api.IMPlatformQQ)
	dual := newFakeGroupChannel("dingtalk:dual", api.IMPlatformDingTalk)
	groupOnly := newFakeGroupOnlyChannel("grp:only", "groupbot")

	mgr, err := NewManager(ManagerOptions{
		Port: port,
		Bindings: []Binding{
			{Channel: c2cOnly, AgentID: "main", AllowUsers: []string{"*"}},
			{Channel: dual, AgentID: "dev", AllowUsers: []string{"*"}},
			{Channel: groupOnly, AgentID: "ops", AllowUsers: []string{"*"}},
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
			{Channel: healthy, AgentID: "ops", AllowUsers: []string{"*"}},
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

func TestManagerDropsInboundWhenBoundAgentDeleted(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), layout.IMDBFile)
	var opsExists atomic.Bool
	opsExists.Store(true)
	port := &fakePort{
		submitted:  make(chan string, 4),
		hasAgentFn: func(id string) bool { return id == "ops" && opsExists.Load() },
	}
	ch := newFakeChannel("qq:ops-gone", api.IMPlatformQQ)

	mgr, err := NewManager(ManagerOptions{
		Port:     port,
		Bindings: []Binding{{Channel: ch, AgentID: "ops", AllowUsers: []string{"*"}}},
		DBPath:   dbPath,
		InboxDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx) }()

	// 运行期模拟 ops 被删除（未重启 serve）。
	opsExists.Store(false)

	for i, text := range []string{"hello", "/new"} {
		ch.push(InboundMessage{
			ChannelID: "qq:ops-gone",
			ChatType:  ChatTypeC2C,
			PeerID:    "u-1",
			SenderID:  "u-1",
			MessageID: "gone-" + string(rune('1'+i)),
			Text:      text,
		})
		reply := waitMsg(t, ch)
		if !strings.HasPrefix(reply.Text, SystemNoticePrefix+" ") || !strings.Contains(reply.Text, "不可用") {
			t.Fatalf("text=%q reply=%q, want prefixed unavailable notice", text, reply.Text)
		}
	}
	select {
	case got := <-port.submitted:
		t.Fatalf("expected dropped inbound, but submitted %q", got)
	default:
	}
	sessions, err := mgr.ownedStore.ListSessions()
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 0 {
		t.Fatalf("sessions must remain empty when bound agent is unavailable, got %+v", sessions)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Manager.Run exit error: %v", err)
	}
}

type readyFakeGroupChannel struct {
	id         string
	platform   string
	mu         sync.Mutex
	onReady    func()
	sendErr    map[string]error
	sendFn     func(ctx context.Context, msg OutboundMessage) (SendResult, error)
	sentC2C    []OutboundMessage
	sentGroup  []OutboundMessage
	notifyC2C  chan OutboundMessage
	disconnect chan error
	attempts   atomic.Int32
}

func newReadyFakeGroupChannel(id, platform string) *readyFakeGroupChannel {
	return &readyFakeGroupChannel{
		id:         id,
		platform:   platform,
		sendErr:    make(map[string]error),
		notifyC2C:  make(chan OutboundMessage, 16),
		disconnect: make(chan error, 4),
	}
}

func (f *readyFakeGroupChannel) ID() string       { return f.id }
func (f *readyFakeGroupChannel) Platform() string { return f.platform }

func (f *readyFakeGroupChannel) SetOnReady(fn func()) {
	f.mu.Lock()
	f.onReady = fn
	f.mu.Unlock()
}

func (f *readyFakeGroupChannel) Start(ctx context.Context, _ func(context.Context, InboundMessage)) error {
	f.attempts.Add(1)
	f.mu.Lock()
	fn := f.onReady
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-f.disconnect:
		return err
	}
}

func (f *readyFakeGroupChannel) SendC2C(ctx context.Context, msg OutboundMessage) (SendResult, error) {
	f.mu.Lock()
	customFn := f.sendFn
	err := f.sendErr[msg.PeerID]
	f.sentC2C = append(f.sentC2C, msg)
	f.mu.Unlock()
	if customFn != nil {
		return customFn(ctx, msg)
	}
	if err != nil {
		return SendResult{}, err
	}
	f.notifyC2C <- msg
	return SendResult{MessageID: "online-" + msg.PeerID}, nil
}

func (f *readyFakeGroupChannel) SendGroup(_ context.Context, msg OutboundMessage) (SendResult, error) {
	f.mu.Lock()
	f.sentGroup = append(f.sentGroup, msg)
	f.mu.Unlock()
	return SendResult{MessageID: "grp-1"}, nil
}

func TestManagerOnlineNoticeOnReadyAndReconnect(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), layout.IMDBFile)
	store, err := OpenStore(StoreOptions{DBPath: dbPath})
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	now := time.Now().UTC()
	seed := []SessionRecord{
		{ChannelID: "qq:online", ChatType: ChatTypeC2C, PeerID: "u1", AgentID: "main", UserID: "qq:online:c2c:u1", SessionID: "qq:online:c2c:u1:s1", UpdatedAt: now},
		{ChannelID: "qq:online", ChatType: ChatTypeC2C, PeerID: "u2", AgentID: "main", UserID: "qq:online:c2c:u2", SessionID: "qq:online:c2c:u2:s1", UpdatedAt: now},
		{ChannelID: "qq:online", ChatType: ChatTypeC2C, PeerID: "u-revoked", AgentID: "main", UserID: "qq:online:c2c:u-revoked", SessionID: "qq:online:c2c:u-revoked:s1", UpdatedAt: now},
		{ChannelID: "qq:online", ChatType: ChatTypeGroup, PeerID: "grp-1", AgentID: "main", UserID: "qq:online:group:grp-1", SessionID: "qq:online:group:grp-1:s1", UpdatedAt: now},
		{ChannelID: "qq:other", ChatType: ChatTypeC2C, PeerID: "u-other", AgentID: "ops", UserID: "qq:other:c2c:u-other", SessionID: "qq:other:c2c:u-other:s1", UpdatedAt: now},
	}
	for _, rec := range seed {
		if err := store.UpsertSession(rec); err != nil {
			t.Fatalf("UpsertSession(%s): %v", rec.PeerID, err)
		}
	}

	ch := newReadyFakeGroupChannel("qq:online", api.IMPlatformQQ)
	ch.sendErr["u1"] = errors.New("simulated transient failure")
	port := &fakePort{submitted: make(chan string, 4)}

	mgr, err := NewManager(ManagerOptions{
		Port:                    port,
		Bindings:                []Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"u1", "u2"}}},
		SessionStore:            store,
		InboxDir:                t.TempDir(),
		ChannelRestartInitDelay: 5 * time.Millisecond,
		ChannelRestartMaxDelay:  20 * time.Millisecond,
		ChannelStableRunMin:     250 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- mgr.Run(ctx) }()

	// 1. 首次上线：u1 发送失败不影响 u2；u-revoked 与 grp-1 被跳过；不触发 LLM Submit。
	select {
	case msg := <-ch.notifyC2C:
		if msg.PeerID != "u2" || msg.ReplyToMsgID != "" || !strings.HasPrefix(msg.Text, SystemNoticePrefix+" ") || !strings.Contains(msg.Text, "main") {
			t.Fatalf("unexpected initial online notice: %+v", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial online notice to u2")
	}

	// 等待首轮并发广播全部完成（u1 失败记录写入）。
	waitInitDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitInitDeadline) {
		ch.mu.Lock()
		n := len(ch.sentC2C)
		ch.mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	ch.mu.Lock()
	var initPeers []string
	for _, m := range ch.sentC2C {
		initPeers = append(initPeers, m.PeerID)
	}
	grpLen := len(ch.sentGroup)
	ch.mu.Unlock()
	slices.Sort(initPeers)
	if strings.Join(initPeers, ",") != "u1,u2" {
		t.Fatalf("initial attempted C2C peers = %v, want [u1 u2]", initPeers)
	}
	if grpLen != 0 {
		t.Fatalf("group chat must not receive online notice, got %d", grpLen)
	}
	select {
	case p := <-port.submitted:
		t.Fatalf("online notice must not submit to LLM port, got %q", p)
	default:
	}

	// 2. 短时断连（< stableRunMin）：监督重连后应抑制重复上线通知（防 crash-loop 刷屏）。
	ch.mu.Lock()
	ch.sentC2C = nil
	ch.mu.Unlock()
	ch.disconnect <- errors.New("short-lived disconnect")
	waitAttempt2 := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitAttempt2) && ch.attempts.Load() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	if ch.attempts.Load() < 2 {
		t.Fatalf("expected channel restart attempt >= 2, got %d", ch.attempts.Load())
	}
	time.Sleep(30 * time.Millisecond)
	ch.mu.Lock()
	flappingSent := len(ch.sentC2C)
	ch.mu.Unlock()
	if flappingSent != 0 {
		t.Fatalf("expected crash-loop reconnect to suppress online notice, got %d sends", flappingSent)
	}

	// 3. 稳定运行超过 stableRunMin 后，热更新 allow_users（仅保留 u1）并触发监督重连，验证再次推送且尊重最新白名单。
	time.Sleep(280 * time.Millisecond)
	ch.mu.Lock()
	delete(ch.sendErr, "u1")
	ch.sentC2C = nil
	ch.mu.Unlock()
	mgr.UpdateAllowUsers("qq:online", "main", []string{"u1"})
	ch.disconnect <- errors.New("disconnect after stable run")

	select {
	case msg := <-ch.notifyC2C:
		if msg.PeerID != "u1" || msg.ReplyToMsgID != "" || !strings.HasPrefix(msg.Text, SystemNoticePrefix+" ") || !strings.Contains(msg.Text, "main") {
			t.Fatalf("unexpected reconnect online notice: %+v", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reconnect online notice to u1")
	}

	// 等待短暂时间确认没有额外发送给 u2。
	time.Sleep(50 * time.Millisecond)
	ch.mu.Lock()
	var reconnectPeers []string
	for _, m := range ch.sentC2C {
		reconnectPeers = append(reconnectPeers, m.PeerID)
	}
	ch.mu.Unlock()
	if strings.Join(reconnectPeers, ",") != "u1" {
		t.Fatalf("reconnect attempted C2C peers = %v, want [u1]", reconnectPeers)
	}
	if ch.attempts.Load() < 3 {
		t.Fatalf("expected channel restart attempt >= 3, got %d", ch.attempts.Load())
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Manager.Run exit error: %v", err)
	}
}

func TestManagerOnlineNoticeSkipsUnavailableAgentAndHonorsCancel(t *testing.T) {
	t.Run("skips unavailable agent", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), layout.IMDBFile)
		store, err := OpenStore(StoreOptions{DBPath: dbPath})
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		defer func() { _ = store.Close() }()
		if err := store.UpsertSession(SessionRecord{
			ChannelID: "qq:gone",
			ChatType:  ChatTypeC2C,
			PeerID:    "u1",
			AgentID:   "ops",
			UserID:    "qq:gone:c2c:u1",
			SessionID: "qq:gone:c2c:u1:s1",
			UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		var opsExists atomic.Bool
		opsExists.Store(true)
		port := &fakePort{
			submitted:  make(chan string, 2),
			hasAgentFn: func(id string) bool { return id == "ops" && opsExists.Load() },
		}
		ch := newReadyFakeGroupChannel("qq:gone", api.IMPlatformQQ)
		mgr, err := NewManager(ManagerOptions{
			Port:         port,
			Bindings:     []Binding{{Channel: ch, AgentID: "ops", AllowUsers: []string{"*"}}},
			SessionStore: store,
			InboxDir:     t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		opsExists.Store(false)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- mgr.Run(ctx) }()

		time.Sleep(50 * time.Millisecond)
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Manager.Run exit error: %v", err)
		}
		ch.mu.Lock()
		n := len(ch.sentC2C)
		ch.mu.Unlock()
		if n != 0 {
			t.Fatalf("expected 0 online notices when agent unavailable, got %d", n)
		}
	})

	t.Run("honors ctx cancel while SendC2C blocks", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), layout.IMDBFile)
		store, err := OpenStore(StoreOptions{DBPath: dbPath})
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		defer func() { _ = store.Close() }()
		if err := store.UpsertSession(SessionRecord{
			ChannelID: "qq:block",
			ChatType:  ChatTypeC2C,
			PeerID:    "u1",
			AgentID:   "main",
			UserID:    "qq:block:c2c:u1",
			SessionID: "qq:block:c2c:u1:s1",
			UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		sending := make(chan struct{})
		ch := newReadyFakeGroupChannel("qq:block", api.IMPlatformQQ)
		ch.sendFn = func(ctx context.Context, _ OutboundMessage) (SendResult, error) {
			close(sending)
			<-ctx.Done()
			return SendResult{}, ctx.Err()
		}
		port := &fakePort{submitted: make(chan string, 2)}
		mgr, err := NewManager(ManagerOptions{
			Port:         port,
			Bindings:     []Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"*"}}},
			SessionStore: store,
			InboxDir:     t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- mgr.Run(ctx) }()

		select {
		case <-sending:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for SendC2C to start")
		}
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Manager.Run exit error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Manager.Run did not exit promptly on cancel while online notice blocked")
		}
	})
}

func TestManagerOnlineNoticeIsolatesPanicAndCancelsOnAttemptExit(t *testing.T) {
	t.Run("recovers panic in SendC2C without killing manager", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), layout.IMDBFile)
		store, err := OpenStore(StoreOptions{DBPath: dbPath})
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		defer func() { _ = store.Close() }()
		now := time.Now().UTC()
		for _, peer := range []string{"u-panic", "u-ok"} {
			if err := store.UpsertSession(SessionRecord{
				ChannelID: "qq:panic",
				ChatType:  ChatTypeC2C,
				PeerID:    peer,
				AgentID:   "main",
				UserID:    "qq:panic:c2c:" + peer,
				SessionID: "qq:panic:c2c:" + peer + ":s1",
				UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
		}

		ch := newReadyFakeGroupChannel("qq:panic", api.IMPlatformQQ)
		ch.sendFn = func(_ context.Context, msg OutboundMessage) (SendResult, error) {
			if msg.PeerID == "u-panic" {
				panic("boom in SendC2C")
			}
			ch.notifyC2C <- msg
			return SendResult{MessageID: "ok"}, nil
		}
		port := &fakePort{submitted: make(chan string, 2)}
		mgr, err := NewManager(ManagerOptions{
			Port:         port,
			Bindings:     []Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"*"}}},
			SessionStore: store,
			InboxDir:     t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- mgr.Run(ctx) }()

		select {
		case msg := <-ch.notifyC2C:
			if msg.PeerID != "u-ok" {
				t.Fatalf("unexpected peer = %+v", msg)
			}
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("timed out waiting for u-ok after u-panic")
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Manager.Run exit error: %v", err)
		}
	})

	t.Run("cancels in-flight broadcast when channel attempt exits", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), layout.IMDBFile)
		store, err := OpenStore(StoreOptions{DBPath: dbPath})
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		defer func() { _ = store.Close() }()
		if err := store.UpsertSession(SessionRecord{
			ChannelID: "qq:attempt",
			ChatType:  ChatTypeC2C,
			PeerID:    "u1",
			AgentID:   "main",
			UserID:    "qq:attempt:c2c:u1",
			SessionID: "qq:attempt:c2c:u1:s1",
			UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		sending := make(chan struct{})
		sendCancelled := make(chan struct{})
		ch := newReadyFakeGroupChannel("qq:attempt", api.IMPlatformQQ)
		ch.sendFn = func(ctx context.Context, _ OutboundMessage) (SendResult, error) {
			close(sending)
			<-ctx.Done()
			close(sendCancelled)
			return SendResult{}, ctx.Err()
		}
		port := &fakePort{submitted: make(chan string, 2)}
		mgr, err := NewManager(ManagerOptions{
			Port:                    port,
			Bindings:                []Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"*"}}},
			SessionStore:            store,
			InboxDir:                t.TempDir(),
			ChannelRestartInitDelay: 5 * time.Millisecond,
			ChannelRestartMaxDelay:  20 * time.Millisecond,
			ChannelStableRunMin:     1 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- mgr.Run(ctx) }()

		select {
		case <-sending:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("timed out waiting for SendC2C to start")
		}

		// 单次 Start 退出（父 ctx 未取消）时，当轮 BroadcastC2C 必须立即被 attemptCtx 取消并顺利进入下一轮尝试。
		ch.disconnect <- errors.New("attempt exited")
		select {
		case <-sendCancelled:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("in-flight online notice was not cancelled when attempt exited")
		}

		waitRestart := time.Now().Add(2 * time.Second)
		for time.Now().Before(waitRestart) && ch.attempts.Load() < 2 {
			time.Sleep(5 * time.Millisecond)
		}
		if ch.attempts.Load() < 2 {
			cancel()
			t.Fatalf("expected restart attempt >= 2, got %d", ch.attempts.Load())
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Manager.Run exit error: %v", err)
		}
	})
}
