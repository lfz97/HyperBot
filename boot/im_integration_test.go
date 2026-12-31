package boot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/adapter/httpapi"
	"HyperBot/service/adapter/im"
	"HyperBot/service/adapter/scheduler"
	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/gateway"
	"HyperBot/service/layout"
	"HyperBot/service/sqlitex"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

type stubGatewayEngine struct {
	mu           sync.Mutex
	sink         engine.EngineSink
	startInfo    engine.RuntimeInfo
	startedCfgs  []*config.Config
	goals        map[string]string
	runHandler   func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome
	cancelledIDs []string
	shutdowns    int
}

func newStubGatewayEngine() *stubGatewayEngine {
	return &stubGatewayEngine{
		goals: make(map[string]string),
		startInfo: engine.RuntimeInfo{
			Model:         "test-model",
			ContextWindow: 64000,
			Endpoint:      "api.example.com",
			WorkDir:       "/tmp/ws",
			Tools:         6,
		},
	}
}

func (f *stubGatewayEngine) SetSink(s engine.EngineSink) {
	f.mu.Lock()
	f.sink = s
	f.mu.Unlock()
}

func (f *stubGatewayEngine) Start(_ context.Context, cfg *config.Config) (engine.RuntimeInfo, []engine.Notice, error) {
	f.mu.Lock()
	f.startedCfgs = append(f.startedCfgs, cfg.Clone())
	info := f.startInfo
	f.mu.Unlock()
	return info, nil, nil
}

func (f *stubGatewayEngine) RunTurn(ctx context.Context, req engine.TurnRequest) engine.TurnOutcome {
	f.mu.Lock()
	handler := f.runHandler
	sink := f.sink
	f.mu.Unlock()
	if handler != nil {
		return handler(ctx, req, sink)
	}
	return engine.TurnOutcomeCompleted
}

func (f *stubGatewayEngine) Cancel(requestID string) bool {
	f.mu.Lock()
	f.cancelledIDs = append(f.cancelledIDs, requestID)
	f.mu.Unlock()
	return true
}

func (f *stubGatewayEngine) StartGoal(_ context.Context, userID, sessionID, objective string) error {
	f.mu.Lock()
	f.goals[userID+"|"+sessionID] = objective
	f.mu.Unlock()
	return nil
}

func (f *stubGatewayEngine) ListSessions(context.Context, string) ([]engine.SessionMeta, error) {
	return nil, nil
}

func (f *stubGatewayEngine) LoadSession(_ context.Context, _, id string) (*engine.SessionSnapshot, error) {
	return nil, errors.New("not found: " + id)
}

func (f *stubGatewayEngine) SkillItems() []engine.SkillItem { return nil }

func (f *stubGatewayEngine) ActiveTaskRuns(context.Context, string, string) []engine.TaskRunActive {
	return nil
}

func (f *stubGatewayEngine) ActiveGoal(_ context.Context, userID, sessionID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.goals[userID+"|"+sessionID]
}

func (f *stubGatewayEngine) Shutdown() {
	f.mu.Lock()
	f.shutdowns++
	f.mu.Unlock()
}

func newIntegrationGateway(
	t *testing.T,
	extraChannels map[string]adapter.IMChannelConfig,
	extraBindings map[string]string,
	engines map[string]*stubGatewayEngine,
) (*gateway.Gateway, *adapter.IMStore, string, string, map[string][]tool.Tool, map[string]tool.FilterFunc) {
	t.Helper()
	root := t.TempDir()
	homeDir := filepath.Join(root, layout.HomeFolder)
	home := layout.NewHome(homeDir)
	dbPath := home.GatewayDB()
	imDBPath := home.IMDB()
	outDir := home.CacheDir()
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	store := gateway.NewConfigStore(gateway.StoreOptions{
		DBPath:    dbPath,
		HomeDir:   homeDir,
		WorkDir:   filepath.Join(root, "ws"),
		OutputDir: outDir,
	})
	t.Cleanup(func() { _ = store.Close() })
	m := gateway.DefaultGatewayConfig().Models[gateway.DefaultModelPreset]
	m.APIKey = "sk-test"
	if _, err := store.SaveModel(gateway.DefaultModelPreset, m); err != nil {
		t.Fatal(err)
	}
	for id, ag := range map[string]gateway.AgentConfig{
		"main": {Name: "MainBot", Model: gateway.DefaultModelPreset},
		"ops":  {Name: "OpsBot", Model: gateway.DefaultModelPreset},
	} {
		if _, err := store.CreateAgent(id, ag, "", "", ""); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	seenTools := make(map[string][]tool.Tool)
	seenFilters := make(map[string]tool.FilterFunc)
	gw := gateway.New(gateway.Options{
		Store: store,
		EngineFactory: func(agentID string, opts gateway.EngineOptions) gateway.Engine {
			mu.Lock()
			seenTools[agentID] = opts.HostTools
			seenFilters[agentID] = opts.ToolFilter
			mu.Unlock()
			if eng := engines[agentID]; eng != nil {
				return eng
			}
			return newStubGatewayEngine()
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("gw.Init: %v", err)
	}
	imStore, err := adapter.OpenIMStore(adapter.IMStoreOptions{
		DBPath:   imDBPath,
		HasAgent: gw.HasAgent,
		OnNotice: gw.PublishNotice,
	})
	if err != nil {
		t.Fatalf("OpenIMStore: %v", err)
	}
	t.Cleanup(func() { _ = imStore.Close() })
	for name, ch := range extraChannels {
		fields := map[string]string{
			api.IMFieldType:       ch.Type,
			api.IMFieldEnabled:    strconv.FormatBool(ch.Enabled),
			api.IMFieldAllowUsers: strings.Join(ch.AllowUsers, ","),
		}
		for k, v := range ch.Options {
			fields[k] = v
		}
		if _, _, err := imStore.SaveIMChannelDetail("", name, fields, true); err != nil {
			t.Fatalf("seed channel %q: %v", name, err)
		}
	}
	for agentID, chName := range extraBindings {
		if err := imStore.BindIMChannel(agentID, chName); err != nil {
			t.Fatalf("seed binding %s -> %s: %v", agentID, chName, err)
		}
	}
	return gw, imStore, homeDir, filepath.Join(outDir, layout.IMInboxFolder), seenTools, seenFilters
}

type fakeIMChannel struct {
	id       string
	platform string

	mu     sync.Mutex
	sent   []im.OutboundMessage
	typing int
	sendCh chan im.OutboundMessage
	emit   func(context.Context, im.InboundMessage)
	ready  chan struct{}
}

func newFakeIMChannel(id string) *fakeIMChannel {
	return &fakeIMChannel{
		id:       id,
		platform: api.IMPlatformQQ,
		sendCh:   make(chan im.OutboundMessage, 16),
		ready:    make(chan struct{}),
	}
}

func (f *fakeIMChannel) ID() string       { return f.id }
func (f *fakeIMChannel) Platform() string { return f.platform }

func (f *fakeIMChannel) Start(ctx context.Context, onMessage func(context.Context, im.InboundMessage)) error {
	f.mu.Lock()
	f.emit = onMessage
	f.mu.Unlock()
	select {
	case <-f.ready:
	default:
		close(f.ready)
	}
	<-ctx.Done()
	return nil
}

var _ im.DirectChannel = (*fakeIMChannel)(nil)

func (f *fakeIMChannel) SendC2C(_ context.Context, msg im.OutboundMessage) (im.SendResult, error) {
	f.mu.Lock()
	f.sent = append(f.sent, msg)
	n := len(f.sent)
	f.mu.Unlock()
	f.sendCh <- msg
	seq := strconv.Itoa(n)
	res := im.SendResult{
		MessageID: "out-" + seq,
		RefID:     "ref-out-" + seq,
	}
	if strings.TrimSpace(msg.FilePath) != "" {
		res.MediaRefID = "ref-media-" + seq
	}
	return res, nil
}

func (f *fakeIMChannel) NotifyTyping(_ context.Context, _, _ string, _ int) error {
	f.mu.Lock()
	f.typing++
	f.mu.Unlock()
	return nil
}

func (f *fakeIMChannel) typingCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.typing
}

func (f *fakeIMChannel) pushInbound(t *testing.T, msg im.InboundMessage) {
	t.Helper()
	<-f.ready
	f.mu.Lock()
	emit := f.emit
	f.mu.Unlock()
	if emit == nil {
		t.Fatal("channel not started")
	}
	emit(context.Background(), msg)
}

func waitOutbound(t *testing.T, ch *fakeIMChannel) im.OutboundMessage {
	t.Helper()
	select {
	case msg := <-ch.sendCh:
		return msg
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for outbound IM message")
		return im.OutboundMessage{}
	}
}

func findTool(tools []tool.Tool, name string) (tool.Tool, bool) {
	for _, tl := range tools {
		if d := tl.Declaration(); d != nil && d.Name == name {
			return tl, true
		}
	}
	return nil, false
}

func startIMAdapter(t *testing.T, gw *gateway.Gateway, opts im.ManagerOptions) (*im.Manager, func() error) {
	t.Helper()
	opts.Port = gw
	mgr, err := im.NewManager(opts)
	if err != nil {
		t.Fatalf("im.NewManager: %v", err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- adapter.RunAll(runCtx, mgr)
	}()
	var once sync.Once
	var stopErr error
	stop := func() error {
		once.Do(func() {
			cancel()
			stopErr = <-done
		})
		return stopErr
	}
	t.Cleanup(func() { _ = stop() })
	return mgr, stop
}

func TestAdapterIMInboundRoutingSendMessageAndCommands(t *testing.T) {
	const attPayload = "hello-attachment"
	attHC := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: int64(len(attPayload)),
			Header:        http.Header{"Content-Type": []string{"image/png"}},
			Body:          io.NopCloser(strings.NewReader(attPayload)),
			Request:       r,
		}, nil
	})}

	mainEng := newStubGatewayEngine()
	opsEng := newStubGatewayEngine()
	gw, imStore, cfgDir, inboxDir, seenTools, seenFilters := newIntegrationGateway(t, nil, nil, map[string]*stubGatewayEngine{
		"main": mainEng,
		"ops":  opsEng,
	})

	ch := newFakeIMChannel("qq:102000001")
	_, stopIM := startIMAdapter(t, gw, im.ManagerOptions{
		Bindings:     []im.Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"owner-openid"}}},
		SessionStore: imStore,
		InboxDir:     inboxDir,
		HTTPClient:   attHC,
	})

	prompts := make(chan string, 16)
	modeMu := sync.Mutex{}
	mode := "fallback"
	var lastMainSessionID string
	mainEng.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		prompts <- req.Prompt
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		modeMu.Lock()
		lastMainSessionID = req.SessionID
		m := mode
		modeMu.Unlock()

		switch m {
		case "fallback":
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg: &model.Message{
					Role:      model.RoleAssistant,
					Content:   "checking...",
					ToolCalls: []model.ToolCall{{ID: "tc1"}},
				},
			})
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleTool, Content: `{"ok":true}`},
			})
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "final answer"},
			})
			return engine.TurnOutcomeCompleted

		case "tool_send":
			tl, ok := findTool(seenTools["main"], api.SendMessageToolName)
			if !ok {
				t.Errorf("%s tool missing", api.SendMessageToolName)
				return engine.TurnOutcomeFailed
			}
			inv := agent.NewInvocation(
				agent.WithInvocationSession(&session.Session{UserID: req.UserID, ID: req.SessionID}),
				agent.WithInvocationRunOptions(agent.RunOptions{RequestID: req.RequestID}),
			)
			args, _ := json.Marshal(map[string]string{"text": "sent via tool"})
			if _, err := tl.(tool.CallableTool).Call(agent.NewInvocationContext(ctx, inv), args); err != nil {
				t.Errorf("send_message failed: %v", err)
				return engine.TurnOutcomeFailed
			}
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "should not duplicate"},
			})
			return engine.TurnOutcomeCompleted

		case "fail":
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecError,
				Text: "upstream 401 unauthorized",
			})
			return engine.TurnOutcomeFailed

		case "block":
			<-ctx.Done()
			return engine.TurnOutcomeCancelled

		case "queue":
			if strings.Contains(req.Prompt, "q-first") {
				sink.OnRecord(scope, engine.Record{
					Type: engine.RecMessage,
					Msg:  &model.Message{Role: model.RoleAssistant, Content: "reply-first"},
				})
				time.Sleep(120 * time.Millisecond)
			} else {
				sink.OnRecord(scope, engine.Record{
					Type: engine.RecMessage,
					Msg:  &model.Message{Role: model.RoleAssistant, Content: "reply-second"},
				})
			}
			return engine.TurnOutcomeCompleted
		}
		return engine.TurnOutcomeCompleted
	}

	// 1. 白名单拦截 + 去重 + 兜底回复。
	ch.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000001", PeerID: "stranger", SenderID: "stranger", MessageID: "m-deny", Text: "hi"})
	denyOut := waitOutbound(t, ch)
	if denyOut.PeerID != "stranger" || denyOut.ReplyToMsgID != "m-deny" || !strings.Contains(denyOut.Text, "stranger") {
		t.Fatalf("unexpected allow_users rejection reply = %+v", denyOut)
	}
	if len(prompts) != 0 {
		t.Fatal("non-allowlisted sender must not invoke engine")
	}

	ch.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-1", Text: "hello"})
	ch.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-1", Text: "hello dup"})
	gotPrompt := <-prompts
	if !strings.HasPrefix(gotPrompt, "[IM ") || !strings.HasSuffix(gotPrompt, "] hello") {
		t.Fatalf("prompt = %q, want [IM <timestamp>] hello", gotPrompt)
	}
	if strings.Contains(mainEng.startedCfgs[0].AgentPrompt, "# IM Channel Context") {
		t.Fatal("gateway must remain channel-agnostic and not inject IM Channel Context")
	}
	out1 := waitOutbound(t, ch)
	if out1.Text != "final answer" || out1.ReplyToMsgID != "m-1" {
		t.Fatalf("fallback outbound = %+v", out1)
	}
	select {
	case extra := <-ch.sendCh:
		t.Fatalf("unexpected duplicate outbound: %+v", extra)
	case <-time.After(80 * time.Millisecond):
	}

	// 2. 渠道无关 send_message 发送成功后，IM 适配器认领并抑制兜底重复发送。
	modeMu.Lock()
	mode = "tool_send"
	modeMu.Unlock()
	ch.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-2", Text: "use tool"})
	<-prompts
	out2 := waitOutbound(t, ch)
	if out2.Text != "sent via tool" {
		t.Fatalf("tool outbound = %+v", out2)
	}
	select {
	case extra := <-ch.sendCh:
		t.Fatalf("fallback must be suppressed after send_message: %+v", extra)
	case <-time.After(80 * time.Millisecond):
	}

	// 3. TurnOutcomeFailed 错误兜底回发。
	modeMu.Lock()
	mode = "fail"
	modeMu.Unlock()
	ch.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-3", Text: "boom"})
	<-prompts
	out3 := waitOutbound(t, ch)
	if !strings.Contains(out3.Text, "upstream 401 unauthorized") {
		t.Fatalf("failure outbound = %+v", out3)
	}

	// 4. 附件下载 + 语音 ASR。
	modeMu.Lock()
	mode = "fallback"
	modeMu.Unlock()
	ch.pushInbound(t, im.InboundMessage{
		ChannelID: "qq:102000001",
		PeerID:    "owner-openid",
		SenderID:  "owner-openid",
		MessageID: "m-4",
		Text:      "look",
		Attachments: []im.InboundAttachment{
			{URL: "http://att.local/pic.png", Filename: "../pic.png", ContentType: "image/png"},
			{ASRReferText: "voice words"},
		},
	})
	attPrompt := <-prompts
	if !strings.Contains(attPrompt, "Attachment saved locally:") || !strings.Contains(attPrompt, "pic.png") || !strings.Contains(attPrompt, "[Voice transcript: voice words]") {
		t.Fatalf("unexpected attachment prompt: %q", attPrompt)
	}
	_ = waitOutbound(t, ch)

	// 5. 排队续跑。
	modeMu.Lock()
	mode = "queue"
	modeMu.Unlock()
	ch.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-5a", Text: "q-first"})
	<-prompts
	ch.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-5b", Text: "q-second"})
	qAck := waitOutbound(t, ch)
	if qAck.Text != im.QueuedNoticeText || qAck.ReplyToMsgID != "m-5b" {
		t.Fatalf("queued ack = %+v", qAck)
	}
	<-prompts
	qOut1 := waitOutbound(t, ch)
	qOut2 := waitOutbound(t, ch)
	if qOut1.Text != "reply-first" || qOut2.Text != "reply-second" {
		t.Fatalf("queued replies = %q, %q", qOut1.Text, qOut2.Text)
	}

	// 6. 内置指令：/help, /reload, /stop。
	ch.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-help", Text: "/help"})
	if help := waitOutbound(t, ch); !strings.Contains(help.Text, "/new") || !strings.Contains(help.Text, "/stop") || !strings.Contains(help.Text, "/reload") {
		t.Fatalf("help reply = %+v", help)
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "im_sessions.json")); !os.IsNotExist(err) {
		t.Fatalf("im_sessions.json must not be created, stat err=%v", err)
	}

	ch.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-reload", Text: "/reload"})
	if reloadReply := waitOutbound(t, ch); !strings.Contains(reloadReply.Text, "已重载") {
		t.Fatalf("/reload reply = %+v", reloadReply)
	}

	modeMu.Lock()
	mode = "block"
	modeMu.Unlock()
	ch.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-blk", Text: "wait"})
	<-prompts
	ch.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-stop", Text: "/stop"})
	if stopReply := waitOutbound(t, ch); !strings.Contains(stopReply.Text, "中断") {
		t.Fatalf("/stop reply = %+v", stopReply)
	}

	// 7. 非 IM 会话（如 TUI）：ToolFilter 隐藏 send_message（保留其他宿主工具），CanDeliver 为 false，直接调用报错且不落盘不误投。
	sendMsgTool, _ := findTool(seenTools["main"], api.SendMessageToolName)
	otherHostTool, ok := findTool(seenTools["main"], gateway.GatewayListAgentsToolName)
	if !ok {
		t.Fatalf("%s tool missing", gateway.GatewayListAgentsToolName)
	}
	modeMu.Lock()
	imSessionID := lastMainSessionID
	modeMu.Unlock()
	if !strings.HasPrefix(imSessionID, "qq:102000001:c2c:owner-openid:") {
		t.Fatalf("imSessionID = %q, want prefix qq:102000001:c2c:owner-openid:", imSessionID)
	}
	imKey := api.SessionKey{AgentID: "main", UserID: "qq:102000001:c2c:owner-openid", SessionID: imSessionID}
	imInv := agent.NewInvocation(agent.WithInvocationSession(&session.Session{UserID: imKey.UserID, ID: imKey.SessionID}))
	imInvCtx := agent.NewInvocationContext(context.Background(), imInv)
	tuiKey := api.SessionKey{AgentID: "main", UserID: "tui-user", SessionID: "tui-sess"}
	tuiInv := agent.NewInvocation(agent.WithInvocationSession(&session.Session{UserID: tuiKey.UserID, ID: tuiKey.SessionID}))
	tuiInvCtx := agent.NewInvocationContext(context.Background(), tuiInv)
	if seenFilters["main"] == nil {
		t.Fatal("main ToolFilter must be non-nil")
	}
	if seenFilters["main"](tuiInvCtx, sendMsgTool) {
		t.Fatal("ToolFilter must hide send_message for TUI session")
	}
	if !seenFilters["main"](tuiInvCtx, otherHostTool) {
		t.Fatal("ToolFilter must keep other host tools for TUI session")
	}
	if !seenFilters["main"](imInvCtx, sendMsgTool) {
		t.Fatal("ToolFilter must expose send_message for IM session")
	}
	if !gw.CanDeliver(imKey) {
		t.Fatalf("CanDeliver(%+v) = false, want true", imKey)
	}
	if gw.CanDeliver(tuiKey) {
		t.Fatalf("CanDeliver(%+v) = true, want false", tuiKey)
	}
	if _, err := sendMsgTool.(tool.CallableTool).Call(tuiInvCtx, []byte(`{"text":"tui message"}`)); err == nil {
		t.Fatal("send_message from unclaimed TUI session must fail")
	}
	if recs := gw.Records(tuiKey); len(recs) != 0 {
		t.Fatalf("tui records = %+v, want 0", recs)
	}
	select {
	case leaked := <-ch.sendCh:
		t.Fatalf("non-IM send_message leaked to IM channel: %+v", leaked)
	case <-time.After(60 * time.Millisecond):
	}

	if err := stopIM(); err != nil {
		t.Fatalf("RunAll exit error: %v", err)
	}
}

func TestAdapterIMSteerAllowUsersGoalAndQuoteFlows(t *testing.T) {
	// 1. EventSteerConsumed 重置 SentByTool + NotifyTyping + 时间戳。
	mainEng := newStubGatewayEngine()
	gw, imStore, _, inboxDir, seenTools, _ := newIntegrationGateway(t, nil, nil, map[string]*stubGatewayEngine{"main": mainEng})

	ch := newFakeIMChannel("qq:main")
	mgr, stopIM := startIMAdapter(t, gw, im.ManagerOptions{
		Bindings:     []im.Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"owner-openid"}}},
		SessionStore: imStore,
		InboxDir:     inboxDir,
		Now:          func() time.Time { return time.Date(2026, 12, 19, 17, 38, 5, 0, time.Local) },
	})
	_ = mgr

	mainEng.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		if req.Prompt != "[IM 2026-12-19 17:38:05] start task" {
			t.Errorf("prompt = %q", req.Prompt)
		}
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		tl, _ := findTool(seenTools["main"], api.SendMessageToolName)
		inv := agent.NewInvocation(
			agent.WithInvocationSession(&session.Session{UserID: req.UserID, ID: req.SessionID}),
			agent.WithInvocationRunOptions(agent.RunOptions{RequestID: req.RequestID}),
		)
		_, _ = tl.(tool.CallableTool).Call(agent.NewInvocationContext(ctx, inv), []byte(`{"text":"interim update"}`))
		sink.OnRecord(scope, engine.Record{Type: engine.RecMessage, Msg: &model.Message{Role: model.RoleAssistant, Content: "old answer"}})
		sink.(engine.SteerSink).OnSteerConsumed(scope)
		sink.OnRecord(scope, engine.Record{Type: engine.RecMessage, Msg: &model.Message{Role: model.RoleAssistant, Content: "follow-up answer"}})
		return engine.TurnOutcomeCompleted
	}

	ch.pushInbound(t, im.InboundMessage{ChannelID: "qq:main", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-steer", Text: "start task"})
	out1 := waitOutbound(t, ch)
	out2 := waitOutbound(t, ch)
	if out1.Text != "interim update" || out2.Text != "follow-up answer" {
		t.Fatalf("unexpected outbound sequence: first=%q second=%q", out1.Text, out2.Text)
	}
	if ch.typingCount() == 0 {
		// NotifyTyping runs in a goroutine; wait briefly if needed.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) && ch.typingCount() == 0 {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if ch.typingCount() != 1 {
		t.Fatalf("typingCount = %d, want 1", ch.typingCount())
	}
	if err := stopIM(); err != nil {
		t.Fatalf("RunAll exit: %v", err)
	}

	// 2. Quote 缓存复用 + 出站 origin.txt 指针 + /goal 附件命令（全内存 HTTP 客户端，无 TCP 依赖）。
	const quotePayload = "redownloaded-report"
	var hits atomic.Int32
	quoteHC := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: int64(len(quotePayload)),
			Header:        http.Header{"Content-Type": []string{"text/plain"}},
			Body:          io.NopCloser(strings.NewReader(quotePayload)),
			Request:       r,
		}, nil
	})}
	origPath := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(origPath, []byte("original-report"), 0o600); err != nil {
		t.Fatal(err)
	}

	qEng := newStubGatewayEngine()
	qGW, qIMStore, _, qInboxDir, qTools, _ := newIntegrationGateway(t, nil, nil, map[string]*stubGatewayEngine{"main": qEng})
	qCh := newFakeIMChannel("qq:origin-ref")
	_, stopQ := startIMAdapter(t, qGW, im.ManagerOptions{
		Bindings:     []im.Binding{{Channel: qCh, AgentID: "main", AllowUsers: []string{"u1"}}},
		SessionStore: qIMStore,
		InboxDir:     qInboxDir,
		HTTPClient:   quoteHC,
		Now:          func() time.Time { return time.Date(2026, 12, 19, 18, 0, 0, 0, time.Local) },
	})

	qPrompts := make(chan string, 8)
	var qSessMu sync.Mutex
	var lastQSessionID string
	qEng.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		qSessMu.Lock()
		lastQSessionID = req.SessionID
		qSessMu.Unlock()
		qPrompts <- req.Prompt
		if strings.Contains(req.Prompt, "send report") {
			tl, _ := findTool(qTools["main"], api.SendMessageToolName)
			inv := agent.NewInvocation(
				agent.WithInvocationSession(&session.Session{UserID: req.UserID, ID: req.SessionID}),
				agent.WithInvocationRunOptions(agent.RunOptions{RequestID: req.RequestID}),
			)
			args, _ := json.Marshal(map[string]string{"text": "here is report", "file_path": origPath})
			_, _ = tl.(tool.CallableTool).Call(agent.NewInvocationContext(ctx, inv), args)
			return engine.TurnOutcomeCompleted
		}
		sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "ack"},
		})
		return engine.TurnOutcomeCompleted
	}

	qCh.pushInbound(t, im.InboundMessage{
		ChannelID: "qq:origin-ref", PeerID: "u1", SenderID: "u1", MessageID: "m-send-1", RefID: "ref-send-1", Text: "send report",
	})
	<-qPrompts
	sent := waitOutbound(t, qCh)
	if sent.FilePath != origPath {
		t.Fatalf("sent outbound = %+v, want %q", sent, origPath)
	}
	qSessMu.Lock()
	qSessionID := lastQSessionID
	qSessMu.Unlock()
	if !strings.HasPrefix(qSessionID, "qq:origin-ref:c2c:u1:") {
		t.Fatalf("qSessionID = %q, want prefix qq:origin-ref:c2c:u1:", qSessionID)
	}
	qKey := api.SessionKey{AgentID: "main", UserID: "qq:origin-ref:c2c:u1", SessionID: qSessionID}
	deadline := time.Now().Add(2 * time.Second)
	for qGW.RunState(qKey).Running && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// 引用 MediaRefID 零 HTTP 下载。
	qCh.pushInbound(t, im.InboundMessage{
		ChannelID: "qq:origin-ref", PeerID: "u1", SenderID: "u1", MessageID: "m-q-orig", Text: "/goal check report",
		Quote: &im.InboundQuote{
			RefID:       "ref-media-1",
			Attachments: []im.InboundAttachment{{URL: "http://att.local/report.txt", Filename: "report.txt", ContentType: "text/plain"}},
		},
	})
	qPrompt1 := <-qPrompts
	_ = waitOutbound(t, qCh)
	if hits.Load() != 0 || !strings.Contains(qPrompt1, "[Quoted attachment (local): "+origPath) {
		t.Fatalf("origin pointer quote hits=%d prompt=%q", hits.Load(), qPrompt1)
	}
	qEng.mu.Lock()
	goalObj := qEng.goals["qq:origin-ref:c2c:u1|"+qSessionID]
	qEng.mu.Unlock()
	if goalObj != "check report" {
		t.Fatalf("goal = %q, want check report", goalObj)
	}

	// 删除原文件后引用 -> 自动回退到 HTTP 下载。
	_ = os.Remove(origPath)
	qCh.pushInbound(t, im.InboundMessage{
		ChannelID: "qq:origin-ref", PeerID: "u1", SenderID: "u1", MessageID: "m-q-del", Text: "recheck",
		Quote: &im.InboundQuote{
			RefID:       "ref-media-1",
			Attachments: []im.InboundAttachment{{URL: "http://att.local/report.txt", Filename: "report.txt", ContentType: "text/plain"}},
		},
	})
	qPrompt2 := <-qPrompts
	_ = waitOutbound(t, qCh)
	if hits.Load() != 1 || !strings.Contains(qPrompt2, "[Quoted attachment saved locally: ") {
		t.Fatalf("deleted origin fallback hits=%d prompt=%q", hits.Load(), qPrompt2)
	}

	if err := stopQ(); err != nil {
		t.Fatalf("qDone exit: %v", err)
	}

	// 3. 验证经 IMStore.SaveIMChannel 推送的 allow_users 热更新无需重启即可立即放行。
	hotEng := newStubGatewayEngine()
	hotPrompts := make(chan string, 2)
	hotEng.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		hotPrompts <- req.Prompt
		sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "welcome"},
		})
		return engine.TurnOutcomeCompleted
	}
	hotGW, hotIMStore, _, hotInboxDir, _, _ := newIntegrationGateway(t, nil, nil, map[string]*stubGatewayEngine{"main": hotEng})
	if err := hotIMStore.SaveIMChannel("main", "qq-hot", map[string]string{
		api.IMFieldType:       api.IMPlatformQQ,
		api.IMFieldEnabled:    "true",
		api.IMFieldAppID:      "102000888",
		api.IMFieldAppSecret:  "sec-hot",
		api.IMFieldAllowUsers: "owner-1",
	}, true); err != nil {
		t.Fatalf("seed hot IM channel: %v", err)
	}
	hotCh := newFakeIMChannel("qq:102000888")
	hotMgr, stopHot := startIMAdapter(t, hotGW, im.ManagerOptions{
		Bindings:     []im.Binding{{Channel: hotCh, AgentID: "main", AllowUsers: []string{"owner-1"}}},
		SessionStore: hotIMStore,
		InboxDir:     hotInboxDir,
	})
	hotIMStore.SetOnAllowUsersChanged(hotMgr.UpdateAllowUsers)

	hotCh.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000888", PeerID: "new-u", SenderID: "new-u", MessageID: "m-rej", Text: "blocked"})
	if rej := waitOutbound(t, hotCh); !strings.Contains(rej.Text, "allow_users") || !strings.Contains(rej.Text, "/im") {
		t.Fatalf("expected reject with /im hint, got %q", rej.Text)
	}

	if err := hotIMStore.SaveIMChannel("main", "qq-hot", map[string]string{
		api.IMFieldType:       api.IMPlatformQQ,
		api.IMFieldEnabled:    "true",
		api.IMFieldAppID:      "102000888",
		api.IMFieldAppSecret:  "sec-hot",
		api.IMFieldAllowUsers: "owner-1, new-u",
	}, false); err != nil {
		t.Fatalf("update hot IM channel allow_users: %v", err)
	}
	hotCh.pushInbound(t, im.InboundMessage{ChannelID: "qq:102000888", PeerID: "new-u", SenderID: "new-u", MessageID: "m-ok", Text: "allowed now"})
	select {
	case got := <-hotPrompts:
		if !strings.Contains(got, "allowed now") {
			t.Fatalf("unexpected hot prompt: %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected pushed allow_users update to allow new-u immediately")
	}
	_ = waitOutbound(t, hotCh)
	if err := stopHot(); err != nil {
		t.Fatalf("stopHot: %v", err)
	}
}

type fakeSSEResponseWriter struct {
	header      http.Header
	status      int
	pw          *io.PipeWriter
	headerOnce  sync.Once
	headerReady chan struct{}
}

func (w *fakeSSEResponseWriter) Header() http.Header { return w.header }
func (w *fakeSSEResponseWriter) WriteHeader(code int) {
	w.headerOnce.Do(func() {
		w.status = code
		close(w.headerReady)
	})
}
func (w *fakeSSEResponseWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.pw.Write(p)
}
func (w *fakeSSEResponseWriter) Flush() { w.WriteHeader(http.StatusOK) }

func newHandlerHTTPClient(h http.Handler) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/events" {
			pr, pw := io.Pipe()
			w := &fakeSSEResponseWriter{
				header:      make(http.Header),
				status:      http.StatusOK,
				pw:          pw,
				headerReady: make(chan struct{}),
			}
			go func() {
				defer pw.Close()
				h.ServeHTTP(w, r)
			}()
			go func() {
				<-r.Context().Done()
				_ = pr.Close()
				_ = pw.Close()
			}()
			select {
			case <-w.headerReady:
				return &http.Response{
					StatusCode: w.status,
					Status:     http.StatusText(w.status),
					Header:     w.header.Clone(),
					Body:       pr,
					Request:    r,
				}, nil
			case <-r.Context().Done():
				_ = pr.Close()
				return nil, r.Context().Err()
			}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		res := rec.Result()
		res.Request = r
		return res, nil
	})}
}

func TestDaemonGatewayEndToEndMultiTerminalAndOutbound(t *testing.T) {
	mainEng := newStubGatewayEngine()
	gw, imStore, _, _, _, _ := newIntegrationGateway(t, nil, nil, map[string]*stubGatewayEngine{"main": mainEng})

	mainEng.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		sink.OnTodoSnapshot(scope, []todo.Item{{Content: "run check", Status: todo.StatusInProgress}})
		sink.OnRecord(scope, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "done: " + req.Prompt},
		})
		return engine.TurnOutcomeCompleted
	}

	const token = "e2e-token"
	srv := httpapi.NewServer(&daemonBackend{Gateway: gw, IMStore: imStore}, token)
	hc := newHandlerHTTPClient(srv.Handler())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 额外建立一条原始 SSE 探针连接（?userId=tui-user），验证线级隔离：其他用户（如 IM）事件绝不下发，全局事件正常送达。
	sseReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:18789/v1/events?userId=tui-user", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.Header.Set("Authorization", "Bearer "+token)
	sseResp, err := hc.Do(sseReq)
	if err != nil {
		t.Fatalf("raw SSE connect: %v", err)
	}
	defer sseResp.Body.Close()

	var sseMu sync.Mutex
	var rawEvents []api.GatewayEvent
	sseDone := make(chan struct{})
	defer func() {
		_ = sseResp.Body.Close()
		<-sseDone
	}()
	go func() {
		defer close(sseDone)
		buf := make([]byte, 0, 4096)
		tmp := make([]byte, 1024)
		for {
			n, rerr := sseResp.Body.Read(tmp)
			if n > 0 {
				buf = append(buf, tmp[:n]...)
				for {
					idx := strings.Index(string(buf), "\n\n")
					if idx < 0 {
						break
					}
					frame := string(buf[:idx])
					buf = buf[idx+2:]
					for _, line := range strings.Split(frame, "\n") {
						if strings.HasPrefix(line, "data:") {
							var ev api.GatewayEvent
							if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &ev); err == nil {
								sseMu.Lock()
								rawEvents = append(rawEvents, ev)
								sseMu.Unlock()
							}
						}
					}
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	term1 := httpapi.NewRemoteClient("127.0.0.1:18789", token, httpapi.WithHTTPClient(hc), httpapi.WithUserID("tui-user"))
	term2 := httpapi.NewRemoteClient("127.0.0.1:18789", token, httpapi.WithHTTPClient(hc), httpapi.WithUserID("tui-user"))
	term1.Start(ctx)
	term2.Start(ctx)
	defer term1.Close()
	defer term2.Close()

	if err := term1.WaitStreamReady(ctx); err != nil {
		t.Fatal(err)
	}
	if err := term2.WaitStreamReady(ctx); err != nil {
		t.Fatal(err)
	}

	key := api.SessionKey{AgentID: "main", UserID: "tui-user", SessionID: "shared-term"}
	_ = term2.Records(key) // 提前水合 term2 房间，模拟双终端同时观察同一会话。

	// 先在后台跑一轮其他用户（如 IM）会话，消耗若干全局 Seq，验证不会泄漏给 tui-user 且不干扰非连续 Seq 同步。
	imKey := api.SessionKey{AgentID: "main", UserID: "qq:1001:other", SessionID: "qq:1001:other"}
	if _, _, ok := gw.Submit(imKey, "hello from im"); !ok {
		t.Fatal("im Submit failed")
	}
	imDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(imDeadline) {
		if len(gw.Records(imKey)) == 2 && !gw.RunState(imKey).Running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(gw.Records(imKey)) != 2 || gw.RunState(imKey).Running {
		t.Fatalf("IM turn did not finish cleanly: recs=%+v running=%v", gw.Records(imKey), gw.RunState(imKey).Running)
	}

	if !term1.SubmitInput(key, "hello daemon") {
		t.Fatal("term1 SubmitInput failed")
	}

	deadline := time.Now().Add(3 * time.Second)
	synced := false
	for time.Now().Before(deadline) {
		r1 := term1.Records(key)
		r2 := term2.Records(key)
		todos := term2.Todo(key)
		if len(r1) == 2 && len(r2) == 2 && !term2.RunState(key).Running && len(todos) == 1 {
			if r2[0].Type != api.RecUser || r2[1].Type != api.RecMessage || r2[1].Msg.Content != "done: hello daemon" {
				t.Fatalf("unexpected mirrored records in term2: %+v", r2)
			}
			synced = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !synced {
		t.Fatalf("timed out waiting for dual terminal sync: r1=%+v r2=%+v running=%v",
			term1.Records(key), term2.Records(key), term2.RunState(key).Running)
	}

	// 全局 EventCatalog（如 Reload）仍必须送达带 userId 的 SSE 连接。
	if err := gw.Reload("main"); err != nil {
		t.Fatalf("gw.Reload: %v", err)
	}
	catDeadline := time.Now().Add(2 * time.Second)
	sawCatalog := false
	for time.Now().Before(catDeadline) {
		sseMu.Lock()
		for _, ev := range rawEvents {
			if ev.Type == api.EventCatalog {
				sawCatalog = true
				break
			}
		}
		sseMu.Unlock()
		if sawCatalog {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sawCatalog {
		t.Fatal("expected filtered SSE stream to still receive global EventCatalog")
	}

	// IM 配置由 daemonBackend 路由至 adapter.IMStore（写 adapters/im/im.db），并通过 Gateway.PublishNotice 广播全局 EventNotice。
	if err := term1.SaveIMChannel("main", "qq_main", map[string]string{
		"type":       api.IMPlatformQQ,
		"app_id":     "102000001",
		"app_secret": "sec-demo",
		"sandbox":    "false",
	}, true); err != nil {
		t.Fatalf("term1.SaveIMChannel: %v", err)
	}
	channels := term2.IMChannels("main")
	if len(channels) != 1 || channels[0].Name != "qq_main" || channels[0].Account != "102000001" {
		t.Fatalf("term2.IMChannels = %+v, want single qq_main", channels)
	}
	noticeDeadline := time.Now().Add(2 * time.Second)
	sawIMNotice := false
	for time.Now().Before(noticeDeadline) {
		sseMu.Lock()
		for _, ev := range rawEvents {
			if ev.Type == api.EventNotice && ev.Notice != nil && ev.Notice.Code == api.NoticeCodeIMAdded && ev.Notice.Params["name"] == "qq_main" && ev.Notice.Params[api.NoticeParamAgentID] == "main" {
				sawIMNotice = true
				break
			}
		}
		sseMu.Unlock()
		if sawIMNotice {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sawIMNotice {
		t.Fatal("expected global EventNotice from adapter.IMStore on filtered SSE stream")
	}

	// 端到端验证 SaveIMRoute -> IMRoutes -> DeleteIMRoute -> UnbindIMChannel -> DeleteIMChannel。
	if err := term1.SaveIMRoute(api.IMRoute{Channel: "qq_main", ChatType: "c2c", PeerID: "vip-u1", AgentID: "ops"}); err != nil {
		t.Fatalf("term1.SaveIMRoute: %v", err)
	}
	routes := term2.IMRoutes()
	if len(routes) != 2 {
		t.Fatalf("term2.IMRoutes = %+v, want 2 routes (default + c2c:vip-u1)", routes)
	}
	if err := term1.DeleteIMRoute("qq_main", "c2c", "vip-u1"); err != nil {
		t.Fatalf("term1.DeleteIMRoute: %v", err)
	}
	if routes := term2.IMRoutes(); len(routes) != 1 {
		t.Fatalf("term2.IMRoutes after delete = %+v, want 1 default route", routes)
	}
	if err := term1.UnbindIMChannel("main"); err != nil {
		t.Fatalf("term1.UnbindIMChannel: %v", err)
	}
	if err := term1.DeleteIMChannel("qq_main"); err != nil {
		t.Fatalf("term1.DeleteIMChannel: %v", err)
	}

	sseMu.Lock()
	defer sseMu.Unlock()
	var sawTUI bool
	for _, ev := range rawEvents {
		if ev.SessionKey.UserID == imKey.UserID {
			t.Fatalf("other user's event leaked into tui-user SSE stream: %+v", ev)
		}
		if ev.SessionKey.UserID == key.UserID {
			sawTUI = true
		}
	}
	if !sawTUI {
		t.Fatalf("expected tui-user events in SSE stream, got %+v", rawEvents)
	}
}

func TestIMNewSessionRotatesAndMigratesSchedules(t *testing.T) {
	eng := newStubGatewayEngine()
	gw, imStore, _, inboxDir, _, _ := newIntegrationGateway(t, nil, nil, map[string]*stubGatewayEngine{"main": eng})

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	setNow := func(next time.Time) {
		clockMu.Lock()
		now = next
		clockMu.Unlock()
	}

	schedPath := filepath.Join(t.TempDir(), layout.SchedulerDBFile)
	schedMgr, err := scheduler.NewManager(scheduler.Options{
		Port:            gw,
		StorePath:       schedPath,
		TickInterval:    10 * time.Millisecond,
		MinCronInterval: time.Minute,
		SubmitRetryBase: 10 * time.Millisecond,
		Now:             getNow,
	})
	if err != nil {
		t.Fatalf("scheduler.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = schedMgr.Close() })
	gw.SetScheduleService(schedMgr)

	ch := newFakeIMChannel("qq:102000777")
	imMgr, err := im.NewManager(im.ManagerOptions{
		Port:            gw,
		Bindings:        []im.Binding{{Channel: ch, AgentID: "main", AllowUsers: []string{"owner-1"}}},
		SessionStore:    imStore,
		InboxDir:        inboxDir,
		OnSessionRotate: schedMgr.RebindSession,
	})
	if err != nil {
		t.Fatalf("im.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = imMgr.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- adapter.RunAll(ctx, imMgr, schedMgr)
	}()
	defer func() {
		cancel()
		if err := <-runDone; err != nil {
			t.Errorf("RunAll exit error: %v", err)
		}
	}()

	var (
		modeMu sync.Mutex
		mode   = "reply"
		turns  = make(chan engine.TurnRequest, 8)
	)
	eng.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		turns <- req
		modeMu.Lock()
		m := mode
		modeMu.Unlock()
		if m == "block" {
			<-ctx.Done()
			return engine.TurnOutcomeCancelled
		}
		sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "echo:" + req.SessionID},
		})
		return engine.TurnOutcomeCompleted
	}

	// 1. 首次入站建立老会话。
	ch.pushInbound(t, im.InboundMessage{
		ChannelID: "qq:102000777", PeerID: "owner-1", SenderID: "owner-1", MessageID: "m1", Text: "hello",
	})
	firstTurn := <-turns
	_ = waitOutbound(t, ch)
	oldKey := api.SessionKey{AgentID: "main", UserID: firstTurn.UserID, SessionID: firstTurn.SessionID}

	// 2. 在老会话上创建一条一次性计划任务（5 分钟后触发）。
	name := "ping-later"
	runAfter := "5m"
	prompt := "scheduled check"
	job, err := schedMgr.Upsert(api.SchedulePatch{
		AgentID:   "main",
		TargetKey: oldKey,
		Name:      &name,
		RunAfter:  &runAfter,
		Prompt:    &prompt,
	})
	if err != nil {
		t.Fatalf("schedMgr.Upsert: %v", err)
	}

	// 3. 启动阻塞轮次 -> 发 /new 应被拒绝并提示先 /stop。
	modeMu.Lock()
	mode = "block"
	modeMu.Unlock()
	ch.pushInbound(t, im.InboundMessage{
		ChannelID: "qq:102000777", PeerID: "owner-1", SenderID: "owner-1", MessageID: "m-blk", Text: "hold",
	})
	<-turns
	ch.pushInbound(t, im.InboundMessage{
		ChannelID: "qq:102000777", PeerID: "owner-1", SenderID: "owner-1", MessageID: "m-new-busy", Text: "/new",
	})
	if reply := waitOutbound(t, ch); !strings.Contains(reply.Text, "/stop") {
		t.Fatalf("busy /new reply = %+v, want /stop hint", reply)
	}

	// 4. 发 /stop 并等待旧轮次退出空闲。
	ch.pushInbound(t, im.InboundMessage{
		ChannelID: "qq:102000777", PeerID: "owner-1", SenderID: "owner-1", MessageID: "m-stop", Text: "/stop",
	})
	if reply := waitOutbound(t, ch); !strings.Contains(reply.Text, "中断") {
		t.Fatalf("/stop reply = %+v", reply)
	}
	deadline := time.Now().Add(2 * time.Second)
	for gw.RunState(oldKey).Running && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if gw.RunState(oldKey).Running {
		t.Fatal("old session still running after /stop")
	}

	// 5. 空闲发 /new -> 切换会话并迁移 1 个计划任务。
	modeMu.Lock()
	mode = "reply"
	modeMu.Unlock()
	ch.pushInbound(t, im.InboundMessage{
		ChannelID: "qq:102000777", PeerID: "owner-1", SenderID: "owner-1", MessageID: "m-new", Text: "/new",
	})
	newReply := waitOutbound(t, ch)
	if !strings.Contains(newReply.Text, "已开启新会话") || !strings.Contains(newReply.Text, "1 个计划任务") {
		t.Fatalf("idle /new reply = %+v", newReply)
	}

	jobs := schedMgr.List("main")
	if len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatalf("unexpected jobs after /new: %+v", jobs)
	}
	newKey := jobs[0].TargetKey
	if newKey.SessionID == oldKey.SessionID || newKey.UserID != oldKey.UserID || newKey.AgentID != oldKey.AgentID {
		t.Fatalf("migrated TargetKey = %+v, old = %+v", newKey, oldKey)
	}

	// 6. 推进时钟触发计划任务，确认投递进新会话并成功推回 IM。
	setNow(now.Add(6 * time.Minute))
	select {
	case schedTurn := <-turns:
		if schedTurn.SessionID != newKey.SessionID || schedTurn.UserID != newKey.UserID {
			t.Fatalf("scheduled turn routed to (%q, %q), want (%q, %q)",
				schedTurn.UserID, schedTurn.SessionID, newKey.UserID, newKey.SessionID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for migrated scheduled turn")
	}
	pushed := waitOutbound(t, ch)
	if pushed.Text != "echo:"+newKey.SessionID {
		t.Fatalf("scheduled IM push = %+v, want echo:%s", pushed, newKey.SessionID)
	}
}

func TestRemoteClientDeleteModelAndAgentWithIMRouteHook(t *testing.T) {
	gw, imStore, _, _, _, _ := newIntegrationGateway(t, nil, nil, nil)
	gw.SetBeforeAgentDelete(func(agentID string) error {
		routeCount := 0
		for _, r := range imStore.IMRoutes() {
			if r.AgentID == agentID {
				routeCount++
			}
		}
		if routeCount > 0 {
			return errors.New("agent is referenced by active IM route")
		}
		return nil
	})

	srv := httpapi.NewServer(&daemonBackend{Gateway: gw, IMStore: imStore}, "tok-e2e")
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, r)
		res := rec.Result()
		res.Request = r
		return res, nil
	})}
	client := httpapi.NewRemoteClient("127.0.0.1:19999", "tok-e2e", httpapi.WithHTTPClient(hc))

	// 1. 模型预设删除：被引用时拒绝，新增未引用预设后可删除。
	if err := client.DeleteModelPreset(gateway.DefaultModelPreset); err == nil {
		t.Fatal("expected DeleteModelPreset on referenced default preset to fail")
	}
	if err := client.SaveModelPreset("", "spare", map[string]string{
		api.ModelFieldModel:   "gpt-4o-mini",
		api.ModelFieldBaseURL: "https://api.example.com/v1",
		api.ModelFieldAPIKey:  "sk-spare",
		api.ModelFieldAPIType: config.APITypeOpenAI,
	}, true); err != nil {
		t.Fatalf("SaveModelPreset(spare): %v", err)
	}
	if err := client.DeleteModelPreset("spare"); err != nil {
		t.Fatalf("DeleteModelPreset(spare): %v", err)
	}
	if _, found := client.ModelPresetFields("spare"); found {
		t.Fatal("expected spare model preset to be deleted")
	}

	// 2. Agent 删除：有 IM 路由指向 ops 时被 BeforeAgentDelete 拦截；删除路由后可删除 ops。
	if err := imStore.SaveIMChannel("", "qq-ops", map[string]string{
		api.IMFieldType:      api.IMPlatformQQ,
		api.IMFieldAppID:     "102000999",
		api.IMFieldAppSecret: "sec-ops",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel(qq-ops): %v", err)
	}
	if err := imStore.SaveIMRoute(api.IMRoute{
		Channel:  "qq-ops",
		ChatType: "c2c",
		PeerID:   "u-ops",
		AgentID:  "ops",
	}); err != nil {
		t.Fatalf("SaveIMRoute: %v", err)
	}
	if err := client.DeleteAgent("ops"); err == nil || !strings.Contains(err.Error(), "IM route") {
		t.Fatalf("expected DeleteAgent(ops) blocked by IM route hook, got %v", err)
	}
	if err := client.DeleteIMRoute("qq-ops", "c2c", "u-ops"); err != nil {
		t.Fatalf("DeleteIMRoute: %v", err)
	}
	if err := client.DeleteAgent("ops"); err != nil {
		t.Fatalf("DeleteAgent(ops) after route removal: %v", err)
	}
	if bs := client.Bootstrap(); len(bs.Agents) != 1 || bs.Agents[0].ID != "main" {
		t.Fatalf("agents after DeleteAgent(ops) = %+v, want [main]", bs.Agents)
	}
	if err := client.DeleteAgent("main"); err == nil {
		t.Fatal("expected DeleteAgent(main) on last remaining agent to fail")
	}
}

func TestServeFailsOnCorruptIMDBJSON(t *testing.T) {
	home := filepath.Join(t.TempDir(), "hb-serve-corrupt-im")
	imDBPath := layout.NewHome(home).IMDB()
	imStore, err := adapter.OpenIMStore(adapter.IMStoreOptions{DBPath: imDBPath})
	if err != nil {
		t.Fatalf("OpenIMStore: %v", err)
	}
	if err := imStore.SaveIMChannel("", "qq-bad", map[string]string{
		api.IMFieldType:      api.IMPlatformQQ,
		api.IMFieldAppID:     "100003",
		api.IMFieldAppSecret: "sec",
	}, true); err != nil {
		t.Fatalf("SaveIMChannel: %v", err)
	}
	if err := imStore.Close(); err != nil {
		t.Fatal(err)
	}
	rawDB, err := sqlitex.Open(imDBPath)
	if err != nil {
		t.Fatalf("sqlitex.Open: %v", err)
	}
	if err := rawDB.Exec("UPDATE channels SET allow_users_json = '{bad-json' WHERE name = 'qq-bad'").Error; err != nil {
		_ = sqlitex.Close(rawDB)
		t.Fatalf("corrupt allow_users_json: %v", err)
	}
	if err := sqlitex.Close(rawDB); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = serveWithContext(ctx, ServeOptions{
		EnvOptions: EnvOptions{HomeDir: home},
		Addr:       "127.0.0.1:0",
		Token:      "tok-test",
	}, cancel)
	if err == nil || !strings.Contains(err.Error(), "load IM config") {
		t.Fatalf("serveWithContext on corrupt im.db JSON = %v, want load IM config error", err)
	}
}

func TestBeforeAgentDeleteFailsClosedOnIMStoreError(t *testing.T) {
	gw, imStore, _, _, _, _ := newIntegrationGateway(t, nil, nil, nil)
	gw.SetBeforeAgentDelete(func(agentID string) error {
		routes, err := imStore.IMRoutesE()
		if err != nil {
			return errors.New("im store error: " + err.Error())
		}
		for _, r := range routes {
			if r.AgentID == agentID {
				return errors.New("referenced")
			}
		}
		return nil
	})
	if err := imStore.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.DeleteAgent("ops"); err == nil || !strings.Contains(err.Error(), "im store error") {
		t.Fatalf("DeleteAgent(ops) with closed imStore = %v, want fail-closed error", err)
	}
	if !gw.HasAgent("ops") {
		t.Fatal("ops must remain in gateway catalog when BeforeAgentDelete fails closed")
	}
}
