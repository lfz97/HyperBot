package engine

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/functions"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

type steerRecordingSink struct {
	recordingSink
	steerMu      sync.Mutex
	queued       []string
	inflight     []string
	drainCalls   int
	consumeCalls int
	restoreCalls int
}

func (s *steerRecordingSink) setQueued(items ...string) {
	s.steerMu.Lock()
	defer s.steerMu.Unlock()
	s.queued = append([]string(nil), items...)
}

func (s *steerRecordingSink) DrainSteer(EventScope) []string {
	s.steerMu.Lock()
	defer s.steerMu.Unlock()
	s.drainCalls++
	if len(s.queued) == 0 {
		return nil
	}
	out := append([]string(nil), s.queued...)
	s.inflight = append(s.inflight, out...)
	s.queued = nil
	return out
}

func (s *steerRecordingSink) OnSteerConsumed(EventScope) {
	s.steerMu.Lock()
	defer s.steerMu.Unlock()
	s.consumeCalls++
	s.inflight = nil
}

func (s *steerRecordingSink) RestoreSteer(EventScope) {
	s.steerMu.Lock()
	defer s.steerMu.Unlock()
	s.restoreCalls++
	if len(s.inflight) == 0 {
		return
	}
	restored := make([]string, 0, len(s.inflight)+len(s.queued))
	restored = append(restored, s.inflight...)
	restored = append(restored, s.queued...)
	s.queued = restored
	s.inflight = nil
}

func (s *steerRecordingSink) steerSnapshot() (queued, inflight []string, drains, consumes, restores int) {
	s.steerMu.Lock()
	defer s.steerMu.Unlock()
	return append([]string(nil), s.queued...), append([]string(nil), s.inflight...), s.drainCalls, s.consumeCalls, s.restoreCalls
}

type steerScriptedModel struct {
	mu        sync.Mutex
	requests  []*model.Request
	responses []*model.Response
	step      int
}

func (m *steerScriptedModel) Info() model.Info {
	return model.Info{Name: "steer-scripted-model", ContextWindow: 32768}
}

func (m *steerScriptedModel) GenerateContent(_ context.Context, req *model.Request) (<-chan *model.Response, error) {
	m.mu.Lock()
	reqCopy := &model.Request{Messages: append([]model.Message(nil), req.Messages...)}
	m.requests = append(m.requests, reqCopy)
	idx := m.step
	m.step++
	var resp *model.Response
	if idx < len(m.responses) {
		resp = m.responses[idx]
	} else {
		resp = &model.Response{Done: true, Choices: []model.Choice{{Message: model.NewAssistantMessage("done")}}}
	}
	m.mu.Unlock()

	ch := make(chan *model.Response, 1)
	ch <- resp
	close(ch)
	return ch, nil
}

func (m *steerScriptedModel) snapshotRequests() []*model.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*model.Request(nil), m.requests...)
}

func writeTestPNG(t *testing.T, dir, name string) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, color.RGBA{R: 255, G: 0, B: 0, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write png: %v", err)
	}
	return p
}

func TestEmitChoiceUserMessagesAndSteerExtensionCheck(t *testing.T) {
	sink := &steerRecordingSink{}
	h := &sinkHolder{}
	h.set(sink)
	scope := EventScope{UserID: "u1", SessionID: "s1", RequestID: "r1"}

	// 普通 user 消息转为 RecUser；view 标记保持隐藏；流式 partial user 不发
	h.emitChoice(scope, model.Choice{Message: model.NewUserMessage("queued hello")}, false, true)
	h.emitChoice(scope, model.Choice{Message: model.NewUserMessage(ViewMarkerPrefix + "1 image")}, false, true)
	h.emitChoice(scope, model.Choice{Message: model.NewUserMessage("ignored partial")}, true, true)
	h.emitChoice(scope, model.Choice{Message: model.NewUserMessage("   ")}, false, true)

	recs := sink.snapshotRecords()
	if len(recs) != 1 || recs[0].rec.Type != RecUser || recs[0].rec.Text != "queued hello" {
		t.Fatalf("records = %+v, want single RecUser(%q)", recs, "queued hello")
	}

	steerEv := event.New("inv-1", "user", event.WithExtension(steerQueuedUserMessageExtKey, map[string]string{"status": "consumed"}))
	if !isSteerConsumedEvent(steerEv) {
		t.Fatal("expected steer extension event to be detected")
	}
	if isSteerConsumedEvent(event.New("inv-1", "user")) {
		t.Fatal("plain event must not match steer extension")
	}
	if isSteerConsumedEvent(nil) {
		t.Fatal("nil event must not match steer extension")
	}
}

func TestPullAndEnqueueSteerFiltersAndRestoresOnFailure(t *testing.T) {
	fake := &fakeSteerRunner{}
	e := newViewTestEngine(fake)
	e.runtime.agentID = "main"
	sink := &steerRecordingSink{}
	e.SetSink(sink)

	// Worker invocation 不得拉取主会话排队消息
	sink.setQueued("keep me")
	workerInv := &agent.Invocation{
		AgentName:  workerAgentName,
		RunOptions: agent.RunOptions{RequestID: "req-w"},
	}
	e.runtime.pullAndEnqueueSteer(context.Background(), workerInv)
	if q, _, drains, _, _ := sink.steerSnapshot(); drains != 0 || len(q) != 1 {
		t.Fatalf("worker must not drain steer: queued=%v drains=%d", q, drains)
	}

	// 主 Agent 合并注入
	sink.setQueued("first", "  ", "second")
	mainInv := &agent.Invocation{
		AgentName:  "main",
		RunOptions: agent.RunOptions{RequestID: "req-1"},
		Session:    nil,
	}
	e.runtime.pullAndEnqueueSteer(context.Background(), mainInv)
	ids, msgs := fake.snapshot()
	if len(ids) != 1 || ids[0] != "req-1" || len(msgs) != 1 || msgs[0].Content != "first\n\nsecond" {
		t.Fatalf("enqueued = ids=%v msgs=%+v", ids, msgs)
	}
	sink.OnSteerConsumed(EventScope{RequestID: "req-1"})

	// 注入失败时必须把 inflight 退回队列
	fake.err = errors.New("run closing")
	sink.setQueued("retry me")
	e.runtime.pullAndEnqueueSteer(context.Background(), mainInv)
	q, inflight, _, _, restores := sink.steerSnapshot()
	if restores != 1 || len(inflight) != 0 || len(q) != 1 || q[0] != "retry me" {
		t.Fatalf("restore failed: queued=%v inflight=%v restores=%d", q, inflight, restores)
	}
}

func TestPullSteerIntegrationWithAfterToolMessagesAndViewImage(t *testing.T) {
	ws := t.TempDir()
	imgPath := writeTestPNG(t, ws, "pic.png")

	e := New()
	r := e.runtime
	r.agentID = "main"
	r.workDir = ws
	r.sessionService = inmemory.NewSessionService()
	r.config.Store(&config.Config{Model: config.Model{
		APIType:       "openai",
		Model:         "test-model",
		ContextWindow: 32768,
		MaxTokens:     1024,
		Vision:        true,
	}})

	sink := &steerRecordingSink{}
	e.SetSink(sink)

	if err := r.newRunner(); err != nil {
		t.Fatalf("newRunner: %v", err)
	}

	type echoIn struct {
		Text string `json:"text"`
	}
	echoTool := function.NewFunctionTool(
		func(_ context.Context, in echoIn) (map[string]string, error) {
			// 在工具执行途中模拟用户连续排队两条消息
			sink.setQueued("follow-up one", "follow-up two")
			return map[string]string{"echo": in.Text}, nil
		},
		function.WithName("echo_tool"),
		function.WithDescription("echo"),
	)
	viewTools := functions.GetViewImageToolsInDir(ws)

	mdl := &steerScriptedModel{
		responses: []*model.Response{
			{
				ID:   "resp-0",
				Done: true,
				Choices: []model.Choice{{
					Index: 0,
					Message: model.Message{
						Role: model.RoleAssistant,
						ToolCalls: []model.ToolCall{
							{
								ID:       "call-echo",
								Type:     "function",
								Function: model.FunctionDefinitionParam{Name: "echo_tool", Arguments: []byte(`{"text":"hi"}`)},
							},
							{
								ID:       "call-view",
								Type:     "function",
								Function: model.FunctionDefinitionParam{Name: functions.ViewImageToolName, Arguments: []byte(`{"path":"pic.png"}`)},
							},
						},
					},
				}},
			},
			{
				ID:   "resp-1",
				Done: true,
				Choices: []model.Choice{{
					Index:   0,
					Message: model.NewAssistantMessage("handled both image and steer"),
				}},
			},
		},
	}

	toolCallbacks := tool.NewCallbacks().RegisterAfterTool(viewSteerAfterTool(r.enqueueViewImage))
	mainAg := llmagent.New(
		"main",
		llmagent.WithModel(mdl),
		llmagent.WithTools(append([]tool.Tool{echoTool}, viewTools...)),
		llmagent.WithToolCallbacks(toolCallbacks),
		llmagent.WithEnableParallelTools(true),
	)
	r.mainAgent.Store(mainAg)
	e.ready.Store(true)

	_ = imgPath
	outcome := e.RunTurn(context.Background(), TurnRequest{
		UserID:    "u1",
		SessionID: "s-steer",
		RequestID: "req-steer-int",
		Prompt:    "initial question",
	})
	if outcome != TurnOutcomeCompleted {
		t.Fatalf("outcome = %s, want completed", outcome)
	}

	reqs := mdl.snapshotRequests()
	if len(reqs) != 2 {
		t.Fatalf("model requests = %d, want 2", len(reqs))
	}
	secondMsgs := reqs[1].Messages
	var viewIdx, steerIdx int = -1, -1
	for i, m := range secondMsgs {
		if m.Role == model.RoleUser && IsViewMarker(m.Content) {
			viewIdx = i
		}
		if m.Role == model.RoleUser && m.Content == "follow-up one\n\nfollow-up two" {
			steerIdx = i
		}
	}
	if viewIdx == -1 || steerIdx == -1 || viewIdx >= steerIdx {
		t.Fatalf("unexpected second request message order (viewIdx=%d steerIdx=%d): %+v", viewIdx, steerIdx, secondMsgs)
	}

	// 验证记录：不应出现隐藏图片标记，必须出现一条 RecUser("follow-up one\n\nfollow-up two") 和助手最终回复
	var userTexts []string
	var assistantTexts []string
	for _, entry := range sink.snapshotRecords() {
		if entry.rec.Type == RecUser {
			userTexts = append(userTexts, entry.rec.Text)
		}
		if entry.rec.Type == RecMessage && entry.rec.Msg != nil {
			if IsViewMarker(entry.rec.Msg.Content) {
				t.Fatalf("view marker leaked into records: %+v", entry.rec)
			}
			if entry.rec.Msg.Role == model.RoleAssistant && strings.TrimSpace(entry.rec.Msg.Content) != "" {
				assistantTexts = append(assistantTexts, entry.rec.Msg.Content)
			}
		}
	}
	if len(userTexts) != 1 || userTexts[0] != "follow-up one\n\nfollow-up two" {
		t.Fatalf("userTexts = %v, want [follow-up one\\n\\nfollow-up two]", userTexts)
	}
	if len(assistantTexts) != 1 || assistantTexts[0] != "handled both image and steer" {
		t.Fatalf("assistantTexts = %v", assistantTexts)
	}

	// view_image 先到达也不得误清用户 steer 的 inflight；用户 steer 到达后应只清理一次
	q, inflight, drains, consumes, restores := sink.steerSnapshot()
	if drains != 1 || consumes != 1 || restores != 0 || len(q) != 0 || len(inflight) != 0 {
		t.Fatalf("steer stats = drains:%d consumes:%d restores:%d q:%v inflight:%v", drains, consumes, restores, q, inflight)
	}
}

func TestAgentRunOnceDoesNotRechargeRetryOnSteerConsumedEvent(t *testing.T) {
	sink := &steerRecordingSink{}
	sink.setQueued("pending steer")
	_ = sink.DrainSteer(EventScope{UserID: "u1", SessionID: "s1", RequestID: "req-retry"})

	steerEv := event.NewResponseEvent(
		"inv-1",
		"user",
		&model.Response{Choices: []model.Choice{{Message: model.NewUserMessage("pending steer")}}},
		event.WithExtension(steerQueuedUserMessageExtKey, map[string]string{"status": "consumed"}),
	)
	termErrEv := event.NewErrorEvent("inv-1", "main", model.ErrorTypeFlowError, "boom")

	r := newFakeManagedRunner()

	e := New()
	e.SetSink(sink)
	e.runtime.agentRunner = r

	ar := newActiveRun(context.Background(), "req-retry")
	streak := 1

	go func() {
		reqID := <-r.runCalled
		r.mu.Lock()
		ch := r.channels[reqID]
		r.mu.Unlock()
		ch <- steerEv
		ch <- termErrEv
		close(ch)
	}()

	status, _, _ := e.agentRunOnce(ar, EventScope{UserID: "u1", SessionID: "s1", RequestID: "req-retry"}, "hello", &streak, nil)
	if status != runOnceFailed {
		t.Fatalf("status = %v, want runOnceFailed", status)
	}
	if streak != 1 {
		t.Fatalf("retry streak = %d, want 1 (steer consumed event must not recharge retry)", streak)
	}
}

type planASink struct {
	steerRecordingSink
	workerMu       sync.Mutex
	workerQueued   []TaskRunEvent
	workerInflight []TaskRunEvent
	workerConsumes int
	workerRestores int
}

func (s *planASink) OnTaskRunCompleted(EventScope, TaskRunEvent) {}
func (s *planASink) DismissTaskRunEvent(EventScope, string)      {}

func (s *planASink) DrainWorkerEvents(EventScope) []TaskRunEvent {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	if len(s.workerQueued) == 0 {
		return nil
	}
	out := append([]TaskRunEvent(nil), s.workerQueued...)
	s.workerInflight = append(s.workerInflight, out...)
	s.workerQueued = nil
	return out
}

func (s *planASink) OnWorkerEventsConsumed(EventScope) {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	s.workerConsumes++
	s.workerInflight = nil
}

func (s *planASink) RestoreWorkerEvents(EventScope) {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	s.workerRestores++
	if len(s.workerInflight) == 0 {
		return
	}
	s.workerQueued = append(append([]TaskRunEvent(nil), s.workerInflight...), s.workerQueued...)
	s.workerInflight = nil
}

func TestPullAndEnqueueSteerPlanAMergeAndRollback(t *testing.T) {
	sink := &planASink{}
	sink.setQueued("user follow-up")
	sink.workerQueued = []TaskRunEvent{{RunID: "wrk-1", AgentName: "Worker", Status: "completed", Elapsed: "7s"}}

	fake := &fakeSteerRunner{err: errors.New("runner busy")}
	e := newViewTestEngine(fake)
	e.runtime.agentID = "main"
	e.SetSink(sink)

	inv := &agent.Invocation{
		AgentName:  "main",
		RunOptions: agent.RunOptions{RequestID: "req-1"},
	}
	e.runtime.pullAndEnqueueSteer(context.Background(), inv)

	if len(sink.queued) != 1 || sink.restoreCalls != 1 {
		t.Fatalf("user steer should roll back on enqueue error: q=%v restores=%d", sink.queued, sink.restoreCalls)
	}
	if len(sink.workerQueued) != 1 || sink.workerRestores != 1 {
		t.Fatalf("worker event should roll back on enqueue error: w=%v restores=%d", sink.workerQueued, sink.workerRestores)
	}

	fake.mu.Lock()
	fake.err = nil
	fake.mu.Unlock()
	e.runtime.pullAndEnqueueSteer(context.Background(), inv)
	_, enq := fake.snapshot()
	if len(enq) != 1 {
		t.Fatalf("expected single merged EnqueueUserMessage, got %d (%+v)", len(enq), enq)
	}
	content := enq[0].Content
	if !strings.Contains(content, `<hyperbot-event kind="taskrun">`) || !strings.Contains(content, "wrk-1") || !strings.Contains(content, "user follow-up") {
		t.Fatalf("unexpected merged content: %q", content)
	}
}

func TestAgentRunOnceAcksUserAndWorkerSeparately(t *testing.T) {
	sink := &planASink{}
	sink.setQueued("u1")
	sink.workerQueued = []TaskRunEvent{{RunID: "w1", AgentName: "Worker", Status: "completed", Elapsed: "3s"}}
	_ = sink.DrainSteer(EventScope{UserID: "u1", SessionID: "s1", RequestID: "req-ack"})
	_ = sink.DrainWorkerEvents(EventScope{UserID: "u1", SessionID: "s1", RequestID: "req-ack"})

	merged := ComposeSteerPrompt([]TaskRunEvent{{RunID: "w1", AgentName: "Worker", Status: "completed", Elapsed: "3s"}}, []string{"u1"})
	steerEv := event.NewResponseEvent(
		"inv-1",
		"user",
		&model.Response{Choices: []model.Choice{{Message: model.NewUserMessage(merged)}}},
		event.WithExtension(steerQueuedUserMessageExtKey, map[string]string{"status": "consumed"}),
	)
	doneEv := event.NewResponseEvent(
		"inv-1",
		"main",
		&model.Response{Done: true, Object: model.ObjectTypeRunnerCompletion},
	)

	r := newFakeManagedRunner()
	e := New()
	e.SetSink(sink)
	e.runtime.agentRunner = r
	ar := newActiveRun(context.Background(), "req-ack")
	streak := 0
	go func() {
		reqID := <-r.runCalled
		r.mu.Lock()
		ch := r.channels[reqID]
		r.mu.Unlock()
		ch <- steerEv
		ch <- doneEv
		close(ch)
	}()

	status, _, _ := e.agentRunOnce(ar, EventScope{UserID: "u1", SessionID: "s1", RequestID: "req-ack"}, "hi", &streak, nil)
	if status != runOnceCompleted {
		t.Fatalf("status = %v, want runOnceCompleted", status)
	}
	if sink.consumeCalls != 1 || sink.workerConsumes != 1 {
		t.Fatalf("expected both acks called once, got user=%d worker=%d", sink.consumeCalls, sink.workerConsumes)
	}
}

