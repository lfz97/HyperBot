package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	"HyperBot/service/api"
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
	seq := strconv.Itoa(n)
	res := SendResult{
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
			if strings.Contains(req.Prompt, "q-first") {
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
	if !strings.HasPrefix(gotPrompt, "[IM ") || !strings.HasSuffix(gotPrompt, "] hello") {
		t.Fatalf("prompt = %q, want [IM <timestamp>] hello", gotPrompt)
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
	cfg.Channels = map[string]IMChannelConfig{
		"qq-hot": {
			Type:      api.IMPlatformQQ,
			Enabled:   true,
			AppID:     "102000009",
			AppSecret: "sec-hot",
		},
	}
	cfg.IMBindings = map[string]string{
		"main": "qq-hot",
	}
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
		entry := next.Channels["qq-hot"]
		entry.AllowUsers = allow
		next.Channels["qq-hot"] = entry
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
	if got := <-called; !strings.HasPrefix(got, "[IM ") || !strings.HasSuffix(got, "] second") {
		t.Fatalf("prompt after hot-reload = %q, want [IM <timestamp>] second", got)
	}
	if out := waitOutbound(t, ch); !strings.HasPrefix(out.Text, "ack:[IM ") || !strings.HasSuffix(out.Text, "] second") {
		t.Fatalf("reply after hot-reload = %+v", out)
	}

	// 3. 配置临时写坏时保留上次有效白名单，仍放行
	if err := os.WriteFile(cfgPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000009", PeerID: "user-hot", SenderID: "user-hot", MessageID: "m-h3", Text: "third"})
	if got := <-called; !strings.HasPrefix(got, "[IM ") || !strings.HasSuffix(got, "] third") {
		t.Fatalf("prompt with corrupt json = %q, want [IM <timestamp>] third", got)
	}
	if out := waitOutbound(t, ch); !strings.HasPrefix(out.Text, "ack:[IM ") || !strings.HasSuffix(out.Text, "] third") {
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
	opsEng := newFakeEngine()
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
			switch agentID {
			case "main":
				return mainEng
			case "ops":
				return opsEng
			default:
				return newFakeEngine()
			}
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if _, err := gw.ensureAgent(context.Background(), "ops"); err != nil {
		t.Fatalf("ensureAgent ops: %v", err)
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

	// 1. SyncCommands 异步调用，包含全部内置命令（不含 /reload all），即使返回错误也不应中断 RunChannels
	select {
	case got := <-ch.syncCh:
		want := []string{"/goal", "/stop", "/reload", "/help"}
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

	// 2. "/" 与 "/?" 返回统一帮助文本（不含 /reload all），不触发 Agent
	for i, text := range []string{"/", "/?"} {
		ch.pushInbound(t, InboundMessage{
			ChannelID: "qq:102000010",
			PeerID:    "owner-cmd",
			SenderID:  "owner-cmd",
			MessageID: "m-help-" + string(rune('a'+i)),
			Text:      text,
		})
		out := waitOutbound(t, ch.fakeIMChannel)
		for _, want := range []string{"/goal", "/stop", "/reload", "/help"} {
			if !strings.Contains(out.Text, want) {
				t.Fatalf("help reply for %q missing %q: %+v", text, want, out)
			}
		}
		if strings.Contains(out.Text, "/reload all") {
			t.Fatalf("help reply for %q must not advertise /reload all: %+v", text, out)
		}
		if len(called) != 0 {
			t.Fatalf("help alias %q must not invoke agent", text)
		}
	}

	// 3. IM 端显式拒绝 /reload all 且不影响其他 Agent（ops）
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:102000010",
		PeerID:    "owner-cmd",
		SenderID:  "owner-cmd",
		MessageID: "m-reload-all",
		Text:      "/reload all",
	})
	reloadAllReply := waitOutbound(t, ch.fakeIMChannel)
	if !strings.Contains(reloadAllReply.Text, "仅支持重载当前 Agent") {
		t.Fatalf("/reload all reply = %+v", reloadAllReply)
	}
	if len(called) != 0 {
		t.Fatal("/reload all must not invoke agent")
	}
	if gw.engineFor("ops") == nil {
		t.Fatal("/reload all must not evict sibling agent ops")
	}

	// 4. Unix 路径文本不应被帮助指令拦截，正常透传给 Agent
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:102000010",
		PeerID:    "owner-cmd",
		SenderID:  "owner-cmd",
		MessageID: "m-path",
		Text:      "/home/user/report.txt",
	})
	select {
	case got := <-called:
		if !strings.HasPrefix(got, "[IM ") || !strings.HasSuffix(got, "] /home/user/report.txt") {
			t.Fatalf("agent prompt = %q, want [IM <timestamp>] /home/user/report.txt", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for path message to reach agent")
	}
	if out := waitOutbound(t, ch.fakeIMChannel); !strings.HasPrefix(out.Text, "agent:[IM ") || !strings.HasSuffix(out.Text, "] /home/user/report.txt") {
		t.Fatalf("path reply = %+v", out)
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("RunChannels exit error: %v", err)
	}
}

func TestIMPromptTimestampAndQueuedAck(t *testing.T) {
	cfg := multiAgentIMTestConfig()
	store, _ := newTestConfigStore(t, cfg)
	mainEng := newFakeEngine()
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

	ch := newFakeIMChannel("qq:102000011")
	if err := gw.AttachChannels([]ChannelBinding{{
		Channel:    ch,
		AgentID:    "main",
		AllowUsers: []string{"owner-ts"},
	}}); err != nil {
		t.Fatalf("AttachChannels: %v", err)
	}
	fixedNow := time.Date(2026, 12, 19, 17, 38, 5, 0, time.Local)
	gw.imManager().now = func() time.Time { return fixedNow }

	started := make(chan string, 2)
	release := make(chan struct{})
	mainEng.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		started <- req.Prompt
		if strings.Contains(req.Prompt, "check status") {
			<-release
		}
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		sink.OnRecord(scope, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "done:" + req.Prompt},
		})
		return engine.TurnOutcomeCompleted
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

	// 1. 首条入站消息带固定本地接收时间戳，且注入提示词包含时间戳与 60s 进度说明
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000011", PeerID: "owner-ts", SenderID: "owner-ts", MessageID: "m-t1", Text: "check status"})
	select {
	case got := <-started:
		want := "[IM 2026-12-19 17:38:05] check status"
		if got != want {
			t.Fatalf("prompt = %q, want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for turn start")
	}
	agentPrompt := mainEng.startedCfgs[0].AgentPrompt
	for _, needle := range []string{"[IM YYYY-MM-DD HH:MM:SS]", "TIMENOW", "60 seconds"} {
		if !strings.Contains(agentPrompt, needle) {
			t.Fatalf("AgentPrompt missing %q: %s", needle, agentPrompt)
		}
	}

	waitTypingAtLeast(1)
	if got := ch.typingCount(); got != 1 {
		t.Fatalf("typingCount after first turn = %d, want 1", got)
	}

	// 2. 运行中追加/Steer 消息：立即回复入队提示且不重复触发 NotifyTyping
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:102000011", PeerID: "owner-ts", SenderID: "owner-ts", MessageID: "m-t2", Text: "follow up"})
	if qAck := waitOutbound(t, ch); qAck.Text != imQueuedNoticeText || qAck.ReplyToMsgID != "m-t2" {
		t.Fatalf("queued ack = %+v", qAck)
	}
	time.Sleep(20 * time.Millisecond)
	if got := ch.typingCount(); got != 1 {
		t.Fatalf("queued message must not call NotifyTyping: got %d, want 1", got)
	}

	close(release)
	if out1 := waitOutbound(t, ch); out1.Text != "done:[IM 2026-12-19 17:38:05] check status" {
		t.Fatalf("first reply = %+v", out1)
	}
	if got2 := <-started; got2 != "[IM 2026-12-19 17:38:05] follow up" {
		t.Fatalf("queued prompt = %q", got2)
	}
	if out2 := waitOutbound(t, ch); out2.Text != "done:[IM 2026-12-19 17:38:05] follow up" {
		t.Fatalf("second reply = %+v", out2)
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("RunChannels exit error: %v", err)
	}
}

func TestIMGoalSlashCommand(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("fake-png-bytes"))
	}))
	t.Cleanup(srv.Close)

	cfg := multiAgentIMTestConfig()
	store, _ := newTestConfigStore(t, cfg)
	mainEng := newFakeEngine()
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

	ch := newFakeIMChannel("qq:102000012")
	if err := gw.AttachChannels([]ChannelBinding{{
		Channel:    ch,
		AgentID:    "main",
		AllowUsers: []string{"owner-goal"},
	}}); err != nil {
		t.Fatalf("AttachChannels: %v", err)
	}
	fixedNow := time.Date(2026, 12, 19, 18, 0, 0, 0, time.Local)
	gw.imManager().now = func() time.Time { return fixedNow }

	started := make(chan string, 4)
	releaseBusy := make(chan struct{})
	mainEng.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		started <- req.Prompt
		if strings.Contains(req.Prompt, "hold-turn") {
			<-releaseBusy
		}
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		sink.OnRecord(scope, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "ok:" + req.Prompt},
		})
		return engine.TurnOutcomeCompleted
	}

	goalFor := func(userKey string) string {
		mainEng.mu.Lock()
		defer mainEng.mu.Unlock()
		return mainEng.goals[userKey]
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

	const sessionKey = "qq:102000012:owner-goal|qq:102000012:owner-goal"

	// 1. 单独发 /goal 返回用法提示，不触发 StartGoal 与模型。
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:102000012",
		PeerID:    "owner-goal",
		SenderID:  "owner-goal",
		MessageID: "m-g0",
		Text:      "/goal",
	})
	if out := waitOutbound(t, ch); out.Text != "用法: /goal <目标>" {
		t.Fatalf("empty /goal reply = %+v", out)
	}
	if got := goalFor(sessionKey); got != "" {
		t.Fatalf("empty /goal must not set goal, got %q", got)
	}
	if len(started) != 0 {
		t.Fatal("empty /goal must not invoke engine")
	}

	// 2. 多行 /goal：写入纯净目标到 StartGoal，正文带时间戳提交，触发 NotifyTyping，不额外多发 ack。
	const multiObj = "investigate 10.0.0.1\ncheck logs"
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:102000012",
		PeerID:    "owner-goal",
		SenderID:  "owner-goal",
		MessageID: "m-g1",
		Text:      "/goal " + multiObj,
	})
	select {
	case got := <-started:
		want := "[IM 2026-12-19 18:00:00] " + multiObj
		if got != want {
			t.Fatalf("multiline /goal prompt = %q, want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for /goal turn start")
	}
	if got := goalFor(sessionKey); got != multiObj {
		t.Fatalf("stored goal = %q, want %q", got, multiObj)
	}
	waitTypingAtLeast(1)
	if out := waitOutbound(t, ch); out.Text != "ok:[IM 2026-12-19 18:00:00] "+multiObj {
		t.Fatalf("multiline /goal reply = %+v", out)
	}

	// 3. 带附件的 /goal：目标文本写入 StartGoal，正文与附件路径一起提交。
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:102000012",
		PeerID:    "owner-goal",
		SenderID:  "owner-goal",
		MessageID: "m-g2",
		Text:      "/goal analyze screenshot",
		Attachments: []InboundAttachment{{
			URL:         srv.URL + "/shot.png",
			Filename:    "shot.png",
			ContentType: "image/png",
		}},
	})
	select {
	case got := <-started:
		if !strings.HasPrefix(got, "[IM 2026-12-19 18:00:00] analyze screenshot\n[Attachment saved locally: ") {
			t.Fatalf("/goal with attachment prompt = %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for /goal attachment turn")
	}
	if got := goalFor(sessionKey); got != "analyze screenshot" {
		t.Fatalf("stored attachment goal = %q, want analyze screenshot", got)
	}
	if out := waitOutbound(t, ch); !strings.HasPrefix(out.Text, "ok:[IM 2026-12-19 18:00:00] analyze screenshot") {
		t.Fatalf("attachment /goal reply = %+v", out)
	}

	// 4. 运行中发 /goal：直接拒绝并提示 /stop，不入队也不覆盖当前目标。
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:102000012",
		PeerID:    "owner-goal",
		SenderID:  "owner-goal",
		MessageID: "m-g-hold",
		Text:      "hold-turn",
	})
	<-started
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:102000012",
		PeerID:    "owner-goal",
		SenderID:  "owner-goal",
		MessageID: "m-g-busy",
		Text:      "/goal overwrite while busy",
	})
	if out := waitOutbound(t, ch); !strings.Contains(out.Text, "/stop") {
		t.Fatalf("busy /goal reply = %+v, want hint mentioning /stop", out)
	}
	if got := goalFor(sessionKey); got != "analyze screenshot" {
		t.Fatalf("busy /goal must not overwrite stored goal, got %q", got)
	}
	close(releaseBusy)
	if out := waitOutbound(t, ch); out.Text != "ok:[IM 2026-12-19 18:00:00] hold-turn" {
		t.Fatalf("hold turn reply = %+v", out)
	}
	select {
	case extra := <-started:
		t.Fatalf("busy /goal must not queue prompt, got %q", extra)
	case <-time.After(80 * time.Millisecond):
	}

	// 5. /goalkeeper 不应被误判为 /goal，原样透传给 Agent 且不改动目标。
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:102000012",
		PeerID:    "owner-goal",
		SenderID:  "owner-goal",
		MessageID: "m-g-prefix",
		Text:      "/goalkeeper",
	})
	select {
	case got := <-started:
		if got != "[IM 2026-12-19 18:00:00] /goalkeeper" {
			t.Fatalf("/goalkeeper prompt = %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for /goalkeeper passthrough")
	}
	if got := goalFor(sessionKey); got != "analyze screenshot" {
		t.Fatalf("/goalkeeper must not touch stored goal, got %q", got)
	}
	if out := waitOutbound(t, ch); out.Text != "ok:[IM 2026-12-19 18:00:00] /goalkeeper" {
		t.Fatalf("/goalkeeper reply = %+v", out)
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("RunChannels exit error: %v", err)
	}
}

func TestAttachChannelsRejectsDuplicateAgent(t *testing.T) {
	cfg := multiAgentIMTestConfig()
	store, _ := newTestConfigStore(t, cfg)
	gw := New(Options{
		Store: store,
		EngineFactory: func(_ string, _ EngineOptions) Engine {
			return newFakeEngine()
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	err := gw.AttachChannels([]ChannelBinding{
		{Channel: newFakeIMChannel("qq:102000101"), AgentID: "main", AllowUsers: []string{"u1"}},
		{Channel: newFakeIMChannel("qq:102000102"), AgentID: "main", AllowUsers: []string{"u2"}},
	})
	if err == nil || !strings.Contains(err.Error(), "already bound") {
		t.Fatalf("AttachChannels duplicate agent err = %v, want already bound error", err)
	}
}

func TestIMQuoteCacheReuseAndHistoricalBackfill(t *testing.T) {
	var inboundHits, historyHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/inbound.png":
			inboundHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("png-data-cached"))
		case "/history.log":
			historyHits.Add(1)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("history-log-body"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	cfg := multiAgentIMTestConfig()
	store, _ := newTestConfigStore(t, cfg)
	mainEng := newFakeEngine()
	prompts := make(chan string, 8)
	mainEng.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		prompts <- req.Prompt
		sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "ok"},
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
	ch := newFakeIMChannel("qq:quote-cache")
	if err := gw.AttachChannels([]ChannelBinding{{Channel: ch, AgentID: "main", AllowUsers: []string{"u1"}}}); err != nil {
		t.Fatalf("AttachChannels: %v", err)
	}
	inboxDir := gw.imManager().inboxDir

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- gw.RunChannels(runCtx) }()

	// 1. 入站附件落入 refs/<hash>/，后续引用同一 RefID 直接命中本地磁盘且零额外 HTTP 请求。
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:quote-cache",
		PeerID:    "u1",
		SenderID:  "u1",
		MessageID: "m-in-1",
		RefID:     "ref-in-1",
		Text:      "original image",
		Attachments: []InboundAttachment{{
			URL:         srv.URL + "/inbound.png",
			Filename:    "inbound.png",
			ContentType: "image/png",
		}},
	})
	p1 := <-prompts
	_ = waitOutbound(t, ch)
	wantDir := refDirPath(inboxDir, "qq:quote-cache", "ref-in-1")
	wantFile := filepath.Join(wantDir, "01-inbound.png")
	if abs, err := filepath.Abs(wantFile); err == nil {
		wantFile = abs
	}
	if !strings.Contains(p1, wantFile) {
		t.Fatalf("inbound attachment not saved under refs dir: prompt=%q want=%q", p1, wantFile)
	}
	if got := inboundHits.Load(); got != 1 {
		t.Fatalf("inboundHits = %d, want 1", got)
	}

	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:quote-cache",
		PeerID:    "u1",
		SenderID:  "u1",
		MessageID: "m-q-1",
		RefID:     "ref-q-1",
		Text:      "check again",
		Quote: &InboundQuote{
			RefID: "ref-in-1",
			Text:  "original image",
			Attachments: []InboundAttachment{{
				URL:          srv.URL + "/inbound.png",
				Filename:     "inbound.png",
				ContentType:  "image/png",
				ASRReferText: "quoted voice",
			}},
		},
	})
	p2 := <-prompts
	_ = waitOutbound(t, ch)
	if got := inboundHits.Load(); got != 1 {
		t.Fatalf("quoting cached inbound attachment must not re-download: hits=%d", got)
	}
	if !strings.Contains(p2, "[Quoted: original image]") ||
		!strings.Contains(p2, "[Quoted attachment (local): "+wantFile) ||
		!strings.Contains(p2, "[Quoted voice transcript: quoted voice]") {
		t.Fatalf("unexpected cached quote prompt: %q", p2)
	}

	// 2. 引用历史未缓存消息：首次下载到 refs/<hash>/，第二次引用直接命中本地。
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:quote-cache",
		PeerID:    "u1",
		SenderID:  "u1",
		MessageID: "m-q-hist-1",
		RefID:     "ref-q-hist-1",
		Text:      "first quote",
		Quote: &InboundQuote{
			RefID: "ref-hist-1",
			Text:  "old log",
			Attachments: []InboundAttachment{{
				URL:         srv.URL + "/history.log",
				Filename:    "history.log",
				ContentType: "text/plain",
			}},
		},
	})
	p3 := <-prompts
	_ = waitOutbound(t, ch)
	histFile := filepath.Join(refDirPath(inboxDir, "qq:quote-cache", "ref-hist-1"), "01-history.log")
	if abs, err := filepath.Abs(histFile); err == nil {
		histFile = abs
	}
	if got := historyHits.Load(); got != 1 {
		t.Fatalf("historyHits after first quote = %d, want 1", got)
	}
	if !strings.Contains(p3, "[Quoted attachment saved locally: "+histFile) {
		t.Fatalf("unexpected historical quote prompt: %q", p3)
	}

	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:quote-cache",
		PeerID:    "u1",
		SenderID:  "u1",
		MessageID: "m-q-hist-2",
		RefID:     "ref-q-hist-2",
		Text:      "second quote",
		Quote: &InboundQuote{
			RefID: "ref-hist-1",
			Text:  "old log",
			Attachments: []InboundAttachment{{
				URL:         srv.URL + "/history.log",
				Filename:    "history.log",
				ContentType: "text/plain",
			}},
		},
	})
	p4 := <-prompts
	_ = waitOutbound(t, ch)
	if got := historyHits.Load(); got != 1 {
		t.Fatalf("second quote of historical message must hit local cache: hits=%d", got)
	}
	if !strings.Contains(p4, "[Quoted attachment (local): "+histFile) {
		t.Fatalf("unexpected second historical quote prompt: %q", p4)
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("RunChannels exit error: %v", err)
	}
}

func TestIMOutboundOriginPointerReuseAndFallback(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("redownloaded-report"))
	}))
	t.Cleanup(srv.Close)

	origPath := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(origPath, []byte("original-report"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := multiAgentIMTestConfig()
	store, _ := newTestConfigStore(t, cfg)
	mainEng := newFakeEngine()
	var seenTools []tool.Tool
	prompts := make(chan string, 4)
	sendDone := make(chan struct{}, 1)
	mainEng.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		prompts <- req.Prompt
		if strings.Contains(req.Prompt, "send report") {
			tl, ok := hasTool(seenTools, IMSendToolName)
			if !ok {
				t.Error("im_send tool missing")
				return engine.TurnOutcomeFailed
			}
			inv := agent.NewInvocation(
				agent.WithInvocationSession(&session.Session{UserID: req.UserID, ID: req.SessionID}),
				agent.WithInvocationRunOptions(agent.RunOptions{RequestID: req.RequestID}),
			)
			args, _ := json.Marshal(map[string]string{
				"text":      "here is report",
				"file_path": origPath,
			})
			if _, err := tl.(tool.CallableTool).Call(agent.NewInvocationContext(ctx, inv), args); err != nil {
				t.Errorf("im_send file failed: %v", err)
				return engine.TurnOutcomeFailed
			}
			sendDone <- struct{}{}
			return engine.TurnOutcomeCompleted
		}
		sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "ack"},
		})
		return engine.TurnOutcomeCompleted
	}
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
	ch := newFakeIMChannel("qq:origin-ref")
	if err := gw.AttachChannels([]ChannelBinding{{Channel: ch, AgentID: "main", AllowUsers: []string{"u1"}}}); err != nil {
		t.Fatalf("AttachChannels: %v", err)
	}
	inboxDir := gw.imManager().inboxDir

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- gw.RunChannels(runCtx) }()

	// 1. 出站发送本地文件 -> 记录 origin.txt 指针而非拷贝文件。
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:origin-ref",
		PeerID:    "u1",
		SenderID:  "u1",
		MessageID: "m-send-1",
		RefID:     "ref-send-1",
		Text:      "send report",
	})
	<-prompts
	sent := waitOutbound(t, ch)
	<-sendDone
	if sent.FilePath != origPath {
		t.Fatalf("sent outbound = %+v, want FilePath=%q", sent, origPath)
	}
	// fakeIMChannel returns MediaRefID = "ref-media-1" for the first outbound message with FilePath.
	refDir := refDirPath(inboxDir, "qq:origin-ref", "ref-media-1")
	entries, err := os.ReadDir(refDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", refDir, err)
	}
	if len(entries) != 1 || entries[0].Name() != imOriginPointerFile {
		t.Fatalf("ref dir entries = %v, want only %s (no file copy)", entries, imOriginPointerFile)
	}
	pointerBytes, err := os.ReadFile(filepath.Join(refDir, imOriginPointerFile))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(pointerBytes)); got != origPath {
		t.Fatalf("origin.txt = %q, want %q", got, origPath)
	}

	// 2. 引用 MediaRefID -> 零 HTTP 下载，直接解析到原文件路径。
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:origin-ref",
		PeerID:    "u1",
		SenderID:  "u1",
		MessageID: "m-q-orig",
		Text:      "summarize it",
		Quote: &InboundQuote{
			RefID: "ref-media-1",
			Attachments: []InboundAttachment{{
				URL:         srv.URL + "/report.txt",
				Filename:    "report.txt",
				ContentType: "text/plain",
			}},
		},
	})
	qPrompt1 := <-prompts
	_ = waitOutbound(t, ch)
	if got := hits.Load(); got != 0 {
		t.Fatalf("quoting existing origin file must not hit HTTP: hits=%d", got)
	}
	if !strings.Contains(qPrompt1, "[Quoted attachment (local): "+origPath) {
		t.Fatalf("expected original path in quote prompt, got %q", qPrompt1)
	}

	// 3. 删除原文件后再引用 -> 干净回退到 HTTP 下载。
	if err := os.Remove(origPath); err != nil {
		t.Fatal(err)
	}
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:origin-ref",
		PeerID:    "u1",
		SenderID:  "u1",
		MessageID: "m-q-deleted",
		Text:      "summarize again",
		Quote: &InboundQuote{
			RefID: "ref-media-1",
			Attachments: []InboundAttachment{{
				URL:         srv.URL + "/report.txt",
				Filename:    "report.txt",
				ContentType: "text/plain",
			}},
		},
	})
	qPrompt2 := <-prompts
	_ = waitOutbound(t, ch)
	if got := hits.Load(); got != 1 {
		t.Fatalf("deleted origin file must fall back to HTTP download: hits=%d", got)
	}
	fallbackFile := filepath.Join(refDir, "01-report.txt")
	if !strings.Contains(qPrompt2, "[Quoted attachment saved locally: "+fallbackFile) {
		t.Fatalf("expected fallback downloaded path in prompt, got %q", qPrompt2)
	}
	gotData, err := os.ReadFile(fallbackFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotData) != "redownloaded-report" {
		t.Fatalf("fallback file contents = %q, want redownloaded-report", gotData)
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("RunChannels exit error: %v", err)
	}
}

func TestIMQuoteWithGoalSlashCommand(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("error trace line"))
	}))
	t.Cleanup(srv.Close)

	cfg := multiAgentIMTestConfig()
	store, _ := newTestConfigStore(t, cfg)
	mainEng := newFakeEngine()
	prompts := make(chan string, 4)
	mainEng.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		prompts <- req.Prompt
		sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "started"},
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
	ch := newFakeIMChannel("qq:quote-goal")
	if err := gw.AttachChannels([]ChannelBinding{{Channel: ch, AgentID: "main", AllowUsers: []string{"u1"}}}); err != nil {
		t.Fatalf("AttachChannels: %v", err)
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- gw.RunChannels(runCtx) }()

	// 先缓存一条带附件的入站消息
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:quote-goal",
		PeerID:    "u1",
		SenderID:  "u1",
		MessageID: "m-log-1",
		RefID:     "ref-log-1",
		Text:      "server crash log",
		Attachments: []InboundAttachment{{
			URL:         srv.URL + "/crash.log",
			Filename:    "crash.log",
			ContentType: "text/plain",
		}},
	})
	<-prompts
	_ = waitOutbound(t, ch)

	// 引用消息并回复 /goal 分析日志
	ch.pushInbound(t, InboundMessage{
		ChannelID: "qq:quote-goal",
		PeerID:    "u1",
		SenderID:  "u1",
		MessageID: "m-goal-q",
		RefID:     "ref-goal-q",
		Text:      "/goal 分析日志",
		Quote: &InboundQuote{
			RefID: "ref-log-1",
			Text:  "server crash log",
			Attachments: []InboundAttachment{{
				URL:         srv.URL + "/crash.log",
				Filename:    "crash.log",
				ContentType: "text/plain",
			}},
		},
	})
	gotPrompt := <-prompts
	_ = waitOutbound(t, ch)

	const sessionKey = "qq:quote-goal:u1|qq:quote-goal:u1"
	mainEng.mu.Lock()
	gotGoal := mainEng.goals[sessionKey]
	mainEng.mu.Unlock()
	if gotGoal != "分析日志" {
		t.Fatalf("goal objective = %q, want %q", gotGoal, "分析日志")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("quoted attachment should reuse local cache: hits=%d", got)
	}
	if !strings.Contains(gotPrompt, "[Quoted: server crash log]") ||
		!strings.Contains(gotPrompt, "[Quoted attachment (local): ") ||
		!strings.HasSuffix(gotPrompt, "\n分析日志") {
		t.Fatalf("unexpected /goal quote prompt: %q", gotPrompt)
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("RunChannels exit error: %v", err)
	}
}

func TestIMStreamingDownloadRetriesAndLargePayload(t *testing.T) {
	inboxDir := t.TempDir()
	refDir := refDirPath(inboxDir, "qq:dl", "ref-tmp")
	if err := os.MkdirAll(refDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refDir, ".tmp-incomplete"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if files := lookupLocalRefFiles(inboxDir, "qq:dl", "ref-tmp"); len(files) != 0 {
		t.Fatalf("lookupLocalRefFiles must ignore .tmp-* files, got %+v", files)
	}

	var err500Hits, shortHits, err404Hits atomic.Int32
	const largeSize = 21 * 1024 * 1024
	chunk := bytes.Repeat([]byte("A"), 64*1024)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flaky500":
			if err500Hits.Add(1) <= 2 {
				http.Error(w, "temporary", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte("recovered-500"))
		case "/shortread":
			if shortHits.Add(1) == 1 {
				hj, ok := w.(http.Hijacker)
				if !ok {
					t.Error("ResponseWriter does not support Hijacker")
					return
				}
				conn, buf, err := hj.Hijack()
				if err != nil {
					t.Errorf("Hijack: %v", err)
					return
				}
				_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 100\r\nContent-Type: application/octet-stream\r\n\r\n")
				_, _ = buf.Write(bytes.Repeat([]byte("x"), 40))
				_ = buf.Flush()
				_ = conn.Close()
				return
			}
			body := bytes.Repeat([]byte("y"), 100)
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write(body)
		case "/notfound":
			err404Hits.Add(1)
			http.NotFound(w, r)
		case "/large21mb":
			w.Header().Set("Content-Length", fmt.Sprintf("%d", largeSize))
			remaining := largeSize
			for remaining > 0 {
				n := len(chunk)
				if remaining < n {
					n = remaining
				}
				if _, err := w.Write(chunk[:n]); err != nil {
					return
				}
				remaining -= n
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	client := newIMDownloadHTTPClient()
	ctx := context.Background()

	// 1. HTTP 500 重试恢复
	p500, n500, err := downloadAttachmentStreaming(ctx, client, InboundAttachment{URL: srv.URL + "/flaky500", Filename: "ok.txt"}, 0, t.TempDir(), "01-ok.txt", time.Millisecond)
	if err != nil || n500 != int64(len("recovered-500")) {
		t.Fatalf("flaky500 download = (%q, %d, %v)", p500, n500, err)
	}
	if got := err500Hits.Load(); got != 3 {
		t.Fatalf("flaky500 hits = %d, want 3", got)
	}

	// 2. Content-Length 短读重试恢复
	shortDir := t.TempDir()
	pShort, nShort, err := downloadAttachmentStreaming(ctx, client, InboundAttachment{URL: srv.URL + "/shortread", Filename: "s.bin"}, 0, shortDir, "01-s.bin", time.Millisecond)
	if err != nil || nShort != 100 {
		t.Fatalf("shortread download = (%q, %d, %v)", pShort, nShort, err)
	}
	if got := shortHits.Load(); got != 2 {
		t.Fatalf("shortread hits = %d, want 2", got)
	}

	// 3. HTTP 404 不重试
	if _, _, err := downloadAttachmentStreaming(ctx, client, InboundAttachment{URL: srv.URL + "/notfound", Filename: "miss.txt"}, 0, t.TempDir(), "01-miss.txt", time.Millisecond); err == nil {
		t.Fatal("expected error for HTTP 404")
	}
	if got := err404Hits.Load(); got != 1 {
		t.Fatalf("404 must not retry: hits=%d, want 1", got)
	}

	// 4. 21 MB 流式下载（突破旧 20 MB 上限）且无残留 .tmp-* 文件
	largeDir := t.TempDir()
	pLarge, nLarge, err := downloadAttachmentStreaming(ctx, client, InboundAttachment{URL: srv.URL + "/large21mb", Filename: "big.bin"}, 0, largeDir, "01-big.bin", time.Millisecond)
	if err != nil {
		t.Fatalf("large21mb download failed: %v", err)
	}
	if nLarge != largeSize {
		t.Fatalf("large21mb size = %d, want %d", nLarge, largeSize)
	}
	info, err := os.Stat(pLarge)
	if err != nil || info.Size() != largeSize {
		t.Fatalf("large21mb stat = (%v, %v), want size %d", info, err, largeSize)
	}
	entries, err := os.ReadDir(largeDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "01-big.bin" {
		t.Fatalf("unexpected files in largeDir (leftover tmp?): %v", entries)
	}
}

func TestIMPerTurnReplyToRefIDAndQueuedIsolation(t *testing.T) {
	cfg := multiAgentIMTestConfig()
	store, _ := newTestConfigStore(t, cfg)
	mainEng := newFakeEngine()
	var seenTools []tool.Tool
	turn1Entered := make(chan struct{})
	turn1Release := make(chan struct{})
	turn2Entered := make(chan struct{})
	turn2Release := make(chan struct{})

	mainEng.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		switch {
		case strings.Contains(req.Prompt, "multi-tool-A"):
			tl, ok := hasTool(seenTools, IMSendToolName)
			if !ok {
				t.Error("im_send missing")
				return engine.TurnOutcomeFailed
			}
			inv := agent.NewInvocation(
				agent.WithInvocationSession(&session.Session{UserID: req.UserID, ID: req.SessionID}),
				agent.WithInvocationRunOptions(agent.RunOptions{RequestID: req.RequestID}),
			)
			callCtx := agent.NewInvocationContext(ctx, inv)
			args1, _ := json.Marshal(map[string]string{"text": "A-step-1"})
			if _, err := tl.(tool.CallableTool).Call(callCtx, args1); err != nil {
				t.Errorf("im_send #1 failed: %v", err)
				return engine.TurnOutcomeFailed
			}
			close(turn1Entered)
			<-turn1Release
			args2, _ := json.Marshal(map[string]string{"text": "A-step-2"})
			if _, err := tl.(tool.CallableTool).Call(callCtx, args2); err != nil {
				t.Errorf("im_send #2 failed: %v", err)
				return engine.TurnOutcomeFailed
			}
			return engine.TurnOutcomeCompleted

		case strings.Contains(req.Prompt, "queued-B2"):
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "B2-fallback"},
			})
			return engine.TurnOutcomeCompleted

		case strings.Contains(req.Prompt, "queued-B"):
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "B-reply"},
			})
			return engine.TurnOutcomeCompleted

		case strings.Contains(req.Prompt, "fallback-A2"):
			close(turn2Entered)
			<-turn2Release
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "A2-fallback"},
			})
			return engine.TurnOutcomeCompleted
		}
		return engine.TurnOutcomeCompleted
	}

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
	ch := newFakeIMChannel("qq:ref-turn")
	if err := gw.AttachChannels([]ChannelBinding{{Channel: ch, AgentID: "main", AllowUsers: []string{"u1"}}}); err != nil {
		t.Fatalf("AttachChannels: %v", err)
	}

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	runDone := make(chan error, 1)
	go func() { runDone <- gw.RunChannels(runCtx) }()

	// 1. 同一轮内第一次 im_send 带 ref-A，第二次 im_send 不再重复引用。
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:ref-turn", PeerID: "u1", SenderID: "u1", MessageID: "m-A", RefID: "ref-A", Text: "multi-tool-A"})
	outA1 := waitOutbound(t, ch)
	if outA1.Text != "A-step-1" || outA1.ReplyToRefID != "ref-A" {
		t.Fatalf("first im_send = %+v, want Text=A-step-1 ReplyToRefID=ref-A", outA1)
	}
	<-turn1Entered

	// 排队消息 B 立即获得引用 ref-B 的入队回执。
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:ref-turn", PeerID: "u1", SenderID: "u1", MessageID: "m-B", RefID: "ref-B", Text: "queued-B"})
	ackB := waitOutbound(t, ch)
	if ackB.Text != imQueuedNoticeText || ackB.ReplyToMsgID != "m-B" || ackB.ReplyToRefID != "ref-B" {
		t.Fatalf("queued ack B = %+v, want ReplyToRefID=ref-B", ackB)
	}
	close(turn1Release)

	outA2 := waitOutbound(t, ch)
	if outA2.Text != "A-step-2" || outA2.ReplyToRefID != "" {
		t.Fatalf("second im_send in same turn = %+v, want empty ReplyToRefID", outA2)
	}
	outB := waitOutbound(t, ch)
	if outB.Text != "B-reply" || outB.ReplyToRefID != "ref-B" {
		t.Fatalf("turn B reply = %+v, want Text=B-reply ReplyToRefID=ref-B", outB)
	}

	// 2. 兜底回复隔离：运行中的轮次 A2 尚未发任何消息时 B2 入队，A2 完成仍引用 ref-A2，随后 B2 引用 ref-B2。
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:ref-turn", PeerID: "u1", SenderID: "u1", MessageID: "m-A2", RefID: "ref-A2", Text: "fallback-A2"})
	<-turn2Entered
	ch.pushInbound(t, InboundMessage{ChannelID: "qq:ref-turn", PeerID: "u1", SenderID: "u1", MessageID: "m-B2", RefID: "ref-B2", Text: "queued-B2"})
	ackB2 := waitOutbound(t, ch)
	if ackB2.Text != imQueuedNoticeText || ackB2.ReplyToRefID != "ref-B2" {
		t.Fatalf("queued ack B2 = %+v, want ReplyToRefID=ref-B2", ackB2)
	}
	close(turn2Release)

	outA2Fallback := waitOutbound(t, ch)
	if outA2Fallback.Text != "A2-fallback" || outA2Fallback.ReplyToRefID != "ref-A2" {
		t.Fatalf("turn A2 fallback = %+v, want Text=A2-fallback ReplyToRefID=ref-A2", outA2Fallback)
	}
	outB2Fallback := waitOutbound(t, ch)
	if outB2Fallback.Text != "B2-fallback" || outB2Fallback.ReplyToRefID != "ref-B2" {
		t.Fatalf("turn B2 fallback = %+v, want Text=B2-fallback ReplyToRefID=ref-B2", outB2Fallback)
	}

	cancelRun()
	if err := <-runDone; err != nil {
		t.Fatalf("RunChannels exit error: %v", err)
	}
}
