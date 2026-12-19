package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/engine"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type fakeIMChannel struct {
	id       string
	platform string

	mu     sync.Mutex
	sent   []OutboundMessage
	typing int
	sendCh chan OutboundMessage
	emit   func(context.Context, InboundMessage)
	ready  chan struct{}
}

func newFakeIMChannel(id string) *fakeIMChannel {
	return &fakeIMChannel{
		id:       id,
		platform: "qq",
		sendCh:   make(chan OutboundMessage, 16),
		ready:    make(chan struct{}),
	}
}

func (f *fakeIMChannel) ID() string       { return f.id }
func (f *fakeIMChannel) Platform() string { return f.platform }

func (f *fakeIMChannel) Start(ctx context.Context, onMessage func(context.Context, InboundMessage)) error {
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

func (f *fakeIMChannel) Send(_ context.Context, msg OutboundMessage) (SendResult, error) {
	f.mu.Lock()
	f.sent = append(f.sent, msg)
	n := len(f.sent)
	f.mu.Unlock()
	f.sendCh <- msg
	return SendResult{MessageID: "out-" + string(rune('0'+n))}, nil
}

func (f *fakeIMChannel) NotifyTyping(_ context.Context, _, _ string, _ int) error {
	f.mu.Lock()
	f.typing++
	f.mu.Unlock()
	return nil
}

func (f *fakeIMChannel) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func (f *fakeIMChannel) typingCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.typing
}

func (f *fakeIMChannel) pushInbound(t *testing.T, msg InboundMessage) {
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

func waitOutbound(t *testing.T, ch *fakeIMChannel) OutboundMessage {
	t.Helper()
	select {
	case msg := <-ch.sendCh:
		return msg
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for outbound IM message")
		return OutboundMessage{}
	}
}

func hasTool(tools []tool.Tool, name string) (tool.Tool, bool) {
	for _, tl := range tools {
		if d := tl.Declaration(); d != nil && d.Name == name {
			return tl, true
		}
	}
	return nil, false
}

func multiAgentIMTestConfig() *GatewayConfig {
	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.APIKey = "sk-test"
	cfg.Models[DefaultModelPreset] = m
	cfg.Agents["ops"] = AgentConfig{Name: "OpsBot", Model: DefaultModelPreset}
	return cfg
}

func TestIMDynamicToolAndPromptScoping(t *testing.T) {
	// 1. TUI 模式（未 AttachChannels）：绝不下发 im_send，也不注入 IM 提示词。
	t.Run("tui_mode_clean", func(t *testing.T) {
		engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
		gw, seenOpts := newHostToolGateway(t, multiAgentIMTestConfig(), engines)
		if _, err := gw.ensureAgent(context.Background(), "main"); err != nil {
			t.Fatalf("ensureAgent main: %v", err)
		}
		if _, ok := hasTool(seenOpts["main"].HostTools, IMSendToolName); ok {
			t.Fatal("TUI mode must not inject im_send tool")
		}
		if strings.Contains(engines["main"].startedCfgs[0].AgentPrompt, "# IM Channel Context") {
			t.Fatal("TUI mode must not inject IM Channel Context prompt")
		}
	})

	// 2. 监听模式（AttachChannels）：仅绑定 Agent 获得 im_send 与提示词，未绑定 Agent 保持干净。
	t.Run("listen_mode_scoped_to_bound_agent", func(t *testing.T) {
		engines := map[string]*fakeEngine{"main": newFakeEngine(), "ops": newFakeEngine()}
		gw, seenOpts := newHostToolGateway(t, multiAgentIMTestConfig(), engines)
		ch := newFakeIMChannel("qq:bot1")
		if err := gw.AttachChannels([]ChannelBinding{{Channel: ch, AgentID: "main", AllowUsers: []string{"u1"}}}); err != nil {
			t.Fatalf("AttachChannels: %v", err)
		}
		if _, err := gw.ensureAgent(context.Background(), "main"); err != nil {
			t.Fatalf("ensureAgent main: %v", err)
		}
		if _, err := gw.ensureAgent(context.Background(), "ops"); err != nil {
			t.Fatalf("ensureAgent ops: %v", err)
		}
		if _, ok := hasTool(seenOpts["main"].HostTools, IMSendToolName); !ok {
			t.Fatal("bound agent main must receive im_send tool")
		}
		if !strings.Contains(engines["main"].startedCfgs[0].AgentPrompt, "# IM Channel Context") {
			t.Fatal("bound agent main must receive IM Channel Context prompt")
		}
		if _, ok := hasTool(seenOpts["ops"].HostTools, IMSendToolName); ok {
			t.Fatal("unbound agent ops must NOT receive im_send tool")
		}
		if strings.Contains(engines["ops"].startedCfgs[0].AgentPrompt, "# IM Channel Context") {
			t.Fatal("unbound agent ops must NOT receive IM Channel Context prompt")
		}
	})
}

func TestIMInboundRoutingFallbackToolAndCommands(t *testing.T) {
	attServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("hello-attachment"))
	}))
	defer attServer.Close()

	cfg := multiAgentIMTestConfig()
	store, cfgPath := newTestConfigStore(t, cfg)
	cfgDir := filepath.Dir(cfgPath)
	mainEng := newFakeEngine()
	var seenTools []tool.Tool
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, opts EngineOptions) Engine {
			if agentID == "main" {
				seenTools = opts.HostTools
				return mainEng
			}
			return newFakeEngine()
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	ch := newFakeIMChannel("qq:102000001")
	if err := gw.AttachChannels([]ChannelBinding{{
		Channel:    ch,
		AgentID:    "main",
		AllowUsers: []string{"owner-openid"},
	}}); err != nil {
		t.Fatalf("AttachChannels: %v", err)
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() {
		runDone <- gw.RunChannels(runCtx)
	}()

	prompts := make(chan string, 16)
	modeMu := sync.Mutex{}
	mode := "fallback"
	mainEng.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		if req.UserID != "qq:102000001:owner-openid" || req.SessionID != "qq:102000001:owner-openid" {
			t.Errorf("unexpected deterministic session keys: user=%q session=%q", req.UserID, req.SessionID)
		}
		prompts <- req.Prompt
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		modeMu.Lock()
		m := mode
		modeMu.Unlock()

		switch m {
		case "fallback":
			// 发出中间 tool call 消息、role=tool 回执与最终定稿回复；仅最终回复可兜底发回。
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
			tl, ok := hasTool(seenTools, IMSendToolName)
			if !ok {
				t.Error("im_send tool missing")
				return engine.TurnOutcomeFailed
			}
			inv := agent.NewInvocation(
				agent.WithInvocationSession(&session.Session{UserID: req.UserID, ID: req.SessionID}),
				agent.WithInvocationRunOptions(agent.RunOptions{RequestID: req.RequestID}),
			)
			callCtx := agent.NewInvocationContext(ctx, inv)
			args, _ := json.Marshal(map[string]string{"text": "sent via tool"})
			if _, err := tl.(tool.CallableTool).Call(callCtx, args); err != nil {
				t.Errorf("im_send failed: %v", err)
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
			if strings.HasPrefix(req.Prompt, "q-first") {
				sink.OnRecord(scope, engine.Record{
					Type: engine.RecMessage,
					Msg:  &model.Message{Role: model.RoleAssistant, Content: "reply-first"},
				})
				time.Sleep(150 * time.Millisecond)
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

	// 1. 白名单拦截（直接回复 user_openid）+ 去重 + 兜底回复
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000001", PeerID: "stranger", SenderID: "stranger", MessageID: "m-deny", Text: "hi"})
	denyOut := waitOutbound(t, ch)
	if denyOut.PeerID != "stranger" || denyOut.ReplyToMsgID != "m-deny" || !strings.Contains(denyOut.Text, "stranger") {
		t.Fatalf("unexpected allow_users rejection reply = %+v", denyOut)
	}
	if len(prompts) != 0 {
		t.Fatal("non-allowlisted sender must not invoke engine")
	}

	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-1", Text: "hello"})
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-1", Text: "hello dup"})
	gotPrompt := <-prompts
	if gotPrompt != "hello" {
		t.Fatalf("prompt = %q, want hello", gotPrompt)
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

	// 2. im_send 工具发送成功后不重复兜底
	modeMu.Lock()
	mode = "tool_send"
	modeMu.Unlock()
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-2", Text: "use tool"})
	<-prompts
	out2 := waitOutbound(t, ch)
	if out2.Text != "sent via tool" {
		t.Fatalf("tool outbound = %+v", out2)
	}
	select {
	case extra := <-ch.sendCh:
		t.Fatalf("fallback must be suppressed after im_send: %+v", extra)
	case <-time.After(100 * time.Millisecond):
	}

	// 3. TurnOutcomeFailed 时错误兜底回发
	modeMu.Lock()
	mode = "fail"
	modeMu.Unlock()
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-3", Text: "boom"})
	<-prompts
	out3 := waitOutbound(t, ch)
	if !strings.Contains(out3.Text, "upstream 401 unauthorized") {
		t.Fatalf("failure outbound = %+v", out3)
	}

	// 4. 附件下载 + 语音 ASR 注释
	modeMu.Lock()
	mode = "fallback"
	modeMu.Unlock()
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:102000001",
		PeerID:    "owner-openid",
		SenderID:  "owner-openid",
		MessageID: "m-4",
		Text:      "look",
		Attachments: []InboundAttachment{
			{URL: attServer.URL + "/pic.png", Filename: "../pic.png", ContentType: "image/png"},
			{ASRReferText: "voice words"},
		},
	})
	attPrompt := <-prompts
	if !strings.Contains(attPrompt, "Attachment saved locally:") || !strings.Contains(attPrompt, "pic.png") || !strings.Contains(attPrompt, "[Voice transcript: voice words]") {
		t.Fatalf("unexpected attachment prompt: %q", attPrompt)
	}
	_ = waitOutbound(t, ch)

	// 5. 排队续跑轮次也能收到兜底回复
	modeMu.Lock()
	mode = "queue"
	modeMu.Unlock()
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-5a", Text: "q-first"})
	<-prompts
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-5b", Text: "q-second"})
	qAck := waitOutbound(t, ch)
	if qAck.Text != imQueuedNoticeText || qAck.ReplyToMsgID != "m-5b" {
		t.Fatalf("queued ack = %+v, want %q replying to m-5b", qAck, imQueuedNoticeText)
	}
	<-prompts
	qOut1 := waitOutbound(t, ch)
	qOut2 := waitOutbound(t, ch)
	if qOut1.Text != "reply-first" || qOut2.Text != "reply-second" {
		t.Fatalf("queued replies = %q, %q", qOut1.Text, qOut2.Text)
	}

	// 6. 内置指令：/help（不含 /new）、/reload、/stop；不再生成 im_sessions.json
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-help", Text: "/help"})
	if help := waitOutbound(t, ch); strings.Contains(help.Text, "/new") || !strings.Contains(help.Text, "/stop") || !strings.Contains(help.Text, "/reload") {
		t.Fatalf("help reply = %+v", help)
	}

	if _, err := os.Stat(filepath.Join(cfgDir, "im_sessions.json")); !os.IsNotExist(err) {
		t.Fatalf("im_sessions.json must not be created, stat err=%v", err)
	}

	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-reload", Text: "/reload"})
	if reloadReply := waitOutbound(t, ch); !strings.Contains(reloadReply.Text, "已重载") {
		t.Fatalf("/reload reply = %+v", reloadReply)
	}

	modeMu.Lock()
	mode = "block"
	modeMu.Unlock()
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-blk", Text: "wait"})
	<-prompts
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000001", PeerID: "owner-openid", SenderID: "owner-openid", MessageID: "m-stop", Text: "/stop"})
	if stopReply := waitOutbound(t, ch); !strings.Contains(stopReply.Text, "中断") {
		t.Fatalf("/stop reply = %+v", stopReply)
	}

	// 验证非 IM 会话调 im_send 被安全拒绝
	tl, _ := hasTool(seenTools, IMSendToolName)
	nonIMInv := agent.NewInvocation(agent.WithInvocationSession(&session.Session{UserID: "tui-user", ID: "tui-sess"}))
	if _, err := tl.(tool.CallableTool).Call(agent.NewInvocationContext(context.Background(), nonIMInv), []byte(`{"text":"x"}`)); err == nil {
		t.Fatal("im_send from non-IM session must return error")
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("RunChannels exit error: %v", err)
	}
}

func TestIMSteerConsumedResetsToolSentFallback(t *testing.T) {
	cfg := multiAgentIMTestConfig()
	store, _ := newTestConfigStore(t, cfg)
	mainEng := newFakeEngine()
	var seenTools []tool.Tool
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, opts EngineOptions) Engine {
			if agentID == "main" {
				seenTools = opts.HostTools
				return mainEng
			}
			return newFakeEngine()
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	ch := newFakeIMChannel("qq:main")
	if err := gw.AttachChannels([]ChannelBinding{{
		Channel:    ch,
		AgentID:    "main",
		AllowUsers: []string{"owner-openid"},
	}}); err != nil {
		t.Fatalf("AttachChannels: %v", err)
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() {
		runDone <- gw.RunChannels(runCtx)
	}()

	mainEng.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		tl, ok := hasTool(seenTools, IMSendToolName)
		if !ok {
			t.Error("im_send tool missing")
			return engine.TurnOutcomeFailed
		}
		inv := agent.NewInvocation(
			agent.WithInvocationSession(&session.Session{UserID: req.UserID, ID: req.SessionID}),
			agent.WithInvocationRunOptions(agent.RunOptions{RequestID: req.RequestID}),
		)
		callCtx := agent.NewInvocationContext(ctx, inv)
		args, _ := json.Marshal(map[string]string{"text": "interim update"})
		if _, err := tl.(tool.CallableTool).Call(callCtx, args); err != nil {
			t.Errorf("im_send failed: %v", err)
			return engine.TurnOutcomeFailed
		}
		sink.OnRecord(scope, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "old answer before steer"},
		})

		steerSink, ok := sink.(engine.SteerSink)
		if !ok {
			t.Error("engine sink must implement SteerSink")
			return engine.TurnOutcomeFailed
		}
		steerSink.OnSteerConsumed(scope)

		sink.OnRecord(scope, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "follow-up answer"},
		})
		return engine.TurnOutcomeCompleted
	}

	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:main",
		PeerID:    "owner-openid",
		SenderID:  "owner-openid",
		MessageID: "m-steer",
		Text:      "start task",
	})

	out1 := waitOutbound(t, ch)
	out2 := waitOutbound(t, ch)
	if out1.Text != "interim update" || out2.Text != "follow-up answer" {
		t.Fatalf("unexpected outbound sequence: first=%q second=%q", out1.Text, out2.Text)
	}
	select {
	case extra := <-ch.sendCh:
		t.Fatalf("unexpected extra outbound: %+v", extra)
	case <-time.After(80 * time.Millisecond):
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("RunChannels exit error: %v", err)
	}
}

func TestIMEmptyAllowUsersRepliesOpenIDAndWildcardAllows(t *testing.T) {
	t.Run("empty_allow_users_fail_closed_and_replies_openid", func(t *testing.T) {
		cfg := multiAgentIMTestConfig()
		store, _ := newTestConfigStore(t, cfg)
		mainEng := newFakeEngine()
		called := make(chan string, 1)
		mainEng.runHandler = func(_ context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
			called <- req.Prompt
			return engine.TurnOutcomeCompleted
		}
		gw := New(Options{
			Store: store,
			EngineFactory: func(agentID string, _ EngineOptions) Engine {
				if agentID == "main" {
					return mainEng
				}
				return newFakeEngine()
			},
		})
		t.Cleanup(gw.Close)
		if err := gw.Init(); err != nil {
			t.Fatalf("Init: %v", err)
		}

		ch := newFakeIMChannel("qq:102000002")
		if err := gw.AttachChannels([]ChannelBinding{{
			Channel:    ch,
			AgentID:    "main",
			AllowUsers: nil,
		}}); err != nil {
			t.Fatalf("AttachChannels: %v", err)
		}

		runCtx, cancelRun := context.WithCancel(context.Background())
		defer cancelRun()
		runDone := make(chan error, 1)
		go func() { runDone <- gw.RunChannels(runCtx) }()

		ch.pushInbound(t, InboundMessage{
			ChannelID: "qq:102000002",
			PeerID:    "openid-new-user",
			SenderID:  "openid-new-user",
			MessageID: "m-empty-allow",
			Text:      "hi",
		})
		out := waitOutbound(t, ch)
		if out.PeerID != "openid-new-user" || out.ReplyToMsgID != "m-empty-allow" || !strings.Contains(out.Text, "openid-new-user") {
			t.Fatalf("unexpected rejection reply = %+v", out)
		}
		select {
		case p := <-called:
			t.Fatalf("engine must not run when allow_users is empty, got prompt %q", p)
		case <-time.After(80 * time.Millisecond):
		}

		cancelRun()
		if err := <-runDone; err != nil {
			t.Fatalf("RunChannels exit error: %v", err)
		}
	})

	t.Run("wildcard_allows_any_sender", func(t *testing.T) {
		cfg := multiAgentIMTestConfig()
		store, _ := newTestConfigStore(t, cfg)
		mainEng := newFakeEngine()
		called := make(chan string, 1)
		mainEng.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
			called <- req.UserID
			sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "welcome"},
			})
			return engine.TurnOutcomeCompleted
		}
		gw := New(Options{
			Store: store,
			EngineFactory: func(agentID string, _ EngineOptions) Engine {
				if agentID == "main" {
					return mainEng
				}
				return newFakeEngine()
			},
		})
		t.Cleanup(gw.Close)
		if err := gw.Init(); err != nil {
			t.Fatalf("Init: %v", err)
		}

		ch := newFakeIMChannel("qq:102000003")
		if err := gw.AttachChannels([]ChannelBinding{{
			Channel:    ch,
			AgentID:    "main",
			AllowUsers: []string{"*"},
		}}); err != nil {
			t.Fatalf("AttachChannels: %v", err)
		}

		runCtx, cancelRun := context.WithCancel(context.Background())
		defer cancelRun()
		runDone := make(chan error, 1)
		go func() { runDone <- gw.RunChannels(runCtx) }()

		ch.pushInbound(t, InboundMessage{
			ChannelID: "qq:102000003",
			PeerID:    "any-user",
			SenderID:  "any-user",
			MessageID: "m-wildcard",
			Text:      "hi",
		})
		select {
		case gotUser := <-called:
			if gotUser != "qq:102000003:any-user" {
				t.Fatalf("gotUser = %q, want qq:102000003:any-user", gotUser)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for wildcard sender to invoke engine")
		}
		if out := waitOutbound(t, ch); out.Text != "welcome" {
			t.Fatalf("outbound = %+v, want welcome", out)
		}

		cancelRun()
		if err := <-runDone; err != nil {
			t.Fatalf("RunChannels exit error: %v", err)
		}
	})
}

func TestIMAllowUsersHotReloadFromGatewayJSON(t *testing.T) {
	cfg := multiAgentIMTestConfig()
	cfg.Channels.QQ = []QQChannelConfig{{
		Enabled:   true,
		AppID:     "102000009",
		AppSecret: "sec-hot",
		Agent:     "main",
	}}
	store, cfgPath := newTestConfigStore(t, cfg)
	mainEng := newFakeEngine()
	called := make(chan string, 4)
	mainEng.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		called <- req.Prompt
		sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "ack:" + req.Prompt},
		})
		return engine.TurnOutcomeCompleted
	}

	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, _ EngineOptions) Engine {
			if agentID == "main" {
				return mainEng
			}
			return newFakeEngine()
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	ch := newFakeIMChannel("qq:102000009")
	if err := gw.AttachChannels([]ChannelBinding{{
		Channel:    ch,
		AgentID:    "main",
		AllowUsers: nil,
	}}); err != nil {
		t.Fatalf("AttachChannels: %v", err)
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- gw.RunChannels(runCtx) }()

	writeCfg := func(allow []string) {
		t.Helper()
		next := cfg.Clone()
		next.Channels.QQ[0].AllowUsers = allow
		data, err := json.MarshalIndent(next, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. 初始空 allow_users：拒绝并回复 user_openid
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000009", PeerID: "user-hot", SenderID: "user-hot", MessageID: "m-h1", Text: "first"})
	if out := waitOutbound(t, ch); !strings.Contains(out.Text, "user-hot") {
		t.Fatalf("initial reject = %+v", out)
	}
	if len(called) != 0 {
		t.Fatal("engine must not run before allow_users update")
	}

	// 2. 写入白名单后无需重启即刻放行
	writeCfg([]string{"user-hot"})
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000009", PeerID: "user-hot", SenderID: "user-hot", MessageID: "m-h2", Text: "second"})
	if got := <-called; got != "second" {
		t.Fatalf("prompt after hot-reload = %q, want second", got)
	}
	if out := waitOutbound(t, ch); out.Text != "ack:second" {
		t.Fatalf("reply after hot-reload = %+v", out)
	}

	// 3. 配置临时写坏时保留上次有效白名单，仍放行
	if err := os.WriteFile(cfgPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000009", PeerID: "user-hot", SenderID: "user-hot", MessageID: "m-h3", Text: "third"})
	if got := <-called; got != "third" {
		t.Fatalf("prompt with corrupt json = %q, want third", got)
	}
	if out := waitOutbound(t, ch); out.Text != "ack:third" {
		t.Fatalf("reply with corrupt json = %+v", out)
	}

	// 4. 恢复合法 JSON 并清空 allow_users：立即收回权限并再次回复 user_openid
	writeCfg(nil)
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000009", PeerID: "user-hot", SenderID: "user-hot", MessageID: "m-h4", Text: "fourth"})
	if out := waitOutbound(t, ch); !strings.Contains(out.Text, "user-hot") {
		t.Fatalf("revoked reject = %+v", out)
	}
	if len(called) != 0 {
		t.Fatal("engine must not run after allow_users revoked")
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("RunChannels exit error: %v", err)
	}
}

type fakeCommandRegistrarChannel struct {
	*fakeIMChannel
	syncCh  chan []IMCommand
	syncErr error
}

func (f *fakeCommandRegistrarChannel) SyncCommands(_ context.Context, cmds []IMCommand) error {
	f.syncCh <- cmds
	return f.syncErr
}

func TestIMCommandSyncAndHelpAliases(t *testing.T) {
	cfg := multiAgentIMTestConfig()
	store, _ := newTestConfigStore(t, cfg)
	mainEng := newFakeEngine()
	called := make(chan string, 4)
	mainEng.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		called <- req.Prompt
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		sink.OnRecord(scope, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "agent:" + req.Prompt},
		})
		return engine.TurnOutcomeCompleted
	}

	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, _ EngineOptions) Engine {
			if agentID == "main" {
				return mainEng
			}
			return newFakeEngine()
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	ch := &fakeCommandRegistrarChannel{
		fakeIMChannel: newFakeIMChannel("qq:102000010"),
		syncCh:        make(chan []IMCommand, 1),
		syncErr:       errors.New("sync temporarily unavailable"),
	}
	if err := gw.AttachChannels([]ChannelBinding{{
		Channel:    ch,
		AgentID:    "main",
		AllowUsers: []string{"owner-cmd"},
	}}); err != nil {
		t.Fatalf("AttachChannels: %v", err)
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- gw.RunChannels(runCtx) }()

	// 1. SyncCommands 异步调用，包含全部内置命令，即使返回错误也不应中断 RunChannels
	select {
	case got := <-ch.syncCh:
		want := []string{"/stop", "/reload", "/reload all", "/help"}
		if len(got) != len(want) {
			t.Fatalf("synced commands = %+v, want %v", got, want)
		}
		for i, w := range want {
			if got[i].Command != w || strings.TrimSpace(got[i].Description) == "" {
				t.Fatalf("synced command[%d] = %+v, want %q with description", i, got[i], w)
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SyncCommands")
	}

	// 2. "/" 与 "/?" 返回统一帮助文本，不触发 Agent
	for i, text := range []string{"/", "/?"} {
		ch.pushInbound(t, InboundMessage{
			ChannelID: "qq:102000010",
			PeerID:    "owner-cmd",
			SenderID:  "owner-cmd",
			MessageID: "m-help-" + string(rune('a'+i)),
			Text:      text,
		})
		out := waitOutbound(t, ch.fakeIMChannel)
		for _, want := range []string{"/stop", "/reload", "/reload all", "/help"} {
			if !strings.Contains(out.Text, want) {
				t.Fatalf("help reply for %q missing %q: %+v", text, want, out)
			}
		}
		if len(called) != 0 {
			t.Fatalf("help alias %q must not invoke agent", text)
		}
	}

	// 3. Unix 路径文本不应被帮助指令拦截，正常透传给 Agent
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:102000010",
		PeerID:    "owner-cmd",
		SenderID:  "owner-cmd",
		MessageID: "m-path",
		Text:      "/home/user/report.txt",
	})
	select {
	case got := <-called:
		if got != "/home/user/report.txt" {
			t.Fatalf("agent prompt = %q, want /home/user/report.txt", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for path message to reach agent")
	}
	if out := waitOutbound(t, ch.fakeIMChannel); out.Text != "agent:/home/user/report.txt" {
		t.Fatalf("path reply = %+v", out)
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("RunChannels exit error: %v", err)
	}
}

func TestIMProgressNoticeAndQueuedAck(t *testing.T) {
	cfg := multiAgentIMTestConfig()
	store, _ := newTestConfigStore(t, cfg)
	mainEng := newFakeEngine()
	var seenTools []tool.Tool
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, opts EngineOptions) Engine {
			if agentID == "main" {
				seenTools = opts.HostTools
				return mainEng
			}
			return newFakeEngine()
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}

	ch := newFakeIMChannel("qq:102000011")
	if err := gw.AttachChannels([]ChannelBinding{{
		Channel:    ch,
		AgentID:    "main",
		AllowUsers: []string{"owner-prog"},
	}}); err != nil {
		t.Fatalf("AttachChannels: %v", err)
	}
	const delay = 40 * time.Millisecond
	gw.imManager().progressDelay = delay

	var mu sync.Mutex
	mode := "slow"
	releaseSlow := make(chan struct{})
	toolDone := make(chan struct{})
	steerStarted := make(chan struct{}, 1)
	triggerSteer := make(chan struct{})
	finishSteer := make(chan struct{})

	mainEng.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		mu.Lock()
		m := mode
		mu.Unlock()

		switch m {
		case "slow":
			<-releaseSlow
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "slow-done"},
			})
			return engine.TurnOutcomeCompleted

		case "fast":
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "fast-done"},
			})
			return engine.TurnOutcomeCompleted

		case "tool_early":
			defer close(toolDone)
			tl, ok := hasTool(seenTools, IMSendToolName)
			if !ok {
				t.Error("im_send tool missing")
				return engine.TurnOutcomeFailed
			}
			inv := agent.NewInvocation(
				agent.WithInvocationSession(&session.Session{UserID: req.UserID, ID: req.SessionID}),
				agent.WithInvocationRunOptions(agent.RunOptions{RequestID: req.RequestID}),
			)
			callCtx := agent.NewInvocationContext(ctx, inv)
			args, _ := json.Marshal(map[string]string{"text": "tool-sent"})
			if _, err := tl.(tool.CallableTool).Call(callCtx, args); err != nil {
				t.Errorf("im_send failed: %v", err)
				return engine.TurnOutcomeFailed
			}
			time.Sleep(110 * time.Millisecond)
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "ignored-after-tool"},
			})
			return engine.TurnOutcomeCompleted

		case "steer":
			steerStarted <- struct{}{}
			<-triggerSteer
			steerSink, ok := sink.(engine.SteerSink)
			if !ok {
				t.Error("engine sink must implement SteerSink")
				return engine.TurnOutcomeFailed
			}
			_ = steerSink.DrainSteer(scope)
			steerSink.OnSteerConsumed(scope)
			<-finishSteer
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "steer-done"},
			})
			return engine.TurnOutcomeCompleted
		}
		return engine.TurnOutcomeCompleted
	}

	assertNoExtraOutbound := func(label string, wait time.Duration) {
		t.Helper()
		select {
		case extra := <-ch.sendCh:
			t.Fatalf("%s: unexpected extra outbound: %+v", label, extra)
		case <-time.After(wait):
		}
	}

	waitTypingAtLeast := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if ch.typingCount() >= want {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for typingCount >= %d (got %d)", want, ch.typingCount())
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- gw.RunChannels(runCtx) }()

	// 1. 慢轮次且未调用 im_send：超时后仅推送一次“正在处理中，请稍等…”，随后发出最终回复
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000011", PeerID: "owner-prog", SenderID: "owner-prog", MessageID: "m-slow", Text: "slow"})
	if prog := waitOutbound(t, ch); prog.Text != imProgressNoticeText || prog.ReplyToMsgID != "m-slow" {
		t.Fatalf("slow progress notice = %+v", prog)
	}
	assertNoExtraOutbound("slow turn repeat guard", 120*time.Millisecond)
	close(releaseSlow)
	if out := waitOutbound(t, ch); out.Text != "slow-done" {
		t.Fatalf("slow final reply = %+v", out)
	}

	// 2. 快轮次在超时前结束：不发进度提示
	mu.Lock()
	mode = "fast"
	mu.Unlock()
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000011", PeerID: "owner-prog", SenderID: "owner-prog", MessageID: "m-fast", Text: "fast"})
	if out := waitOutbound(t, ch); out.Text != "fast-done" {
		t.Fatalf("fast final reply = %+v", out)
	}
	assertNoExtraOutbound("fast turn no progress notice", 100*time.Millisecond)

	// 3. 慢轮次在超时前成功调用 im_send：取消进度定时器，不补发进度提示或兜底文本
	mu.Lock()
	mode = "tool_early"
	mu.Unlock()
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000011", PeerID: "owner-prog", SenderID: "owner-prog", MessageID: "m-tool", Text: "tool"})
	if out := waitOutbound(t, ch); out.Text != "tool-sent" {
		t.Fatalf("tool outbound = %+v", out)
	}
	select {
	case <-toolDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tool_early turn completion")
	}
	assertNoExtraOutbound("tool_early no progress or fallback", 100*time.Millisecond)

	// 4. 运行中收到追加/Steer 消息：立即回复入队提示且不重复触发 NotifyTyping；消费后重新计时并在静默超时后提示
	typingBefore := ch.typingCount()
	mu.Lock()
	mode = "steer"
	mu.Unlock()
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000011", PeerID: "owner-prog", SenderID: "owner-prog", MessageID: "m-q1", Text: "start"})
	select {
	case <-steerStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for steer turn start")
	}
	waitTypingAtLeast(typingBefore + 1)
	typingAfterFirst := ch.typingCount()
	if typingAfterFirst != typingBefore+1 {
		t.Fatalf("typingCount after first turn = %d, want %d", typingAfterFirst, typingBefore+1)
	}

	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000011", PeerID: "owner-prog", SenderID: "owner-prog", MessageID: "m-q2", Text: "steer-in"})
	if qAck := waitOutbound(t, ch); qAck.Text != imQueuedNoticeText || qAck.ReplyToMsgID != "m-q2" {
		t.Fatalf("steer queued ack = %+v", qAck)
	}
	time.Sleep(20 * time.Millisecond)
	if got := ch.typingCount(); got != typingAfterFirst {
		t.Fatalf("queued message must not call NotifyTyping: got %d, want %d", got, typingAfterFirst)
	}

	close(triggerSteer)
	if prog := waitOutbound(t, ch); prog.Text != imProgressNoticeText {
		t.Fatalf("progress notice after steer consumed = %+v", prog)
	}
	close(finishSteer)
	if out := waitOutbound(t, ch); out.Text != "steer-done" {
		t.Fatalf("steer final reply = %+v", out)
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("RunChannels exit error: %v", err)
	}
}
