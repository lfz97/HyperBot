package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

func TestGatewaySubmitInputAndInterruptLifecycle(t *testing.T) {
	fe := newFakeEngine()
	started := make(chan string, 2)
	release := make(chan struct{})
	fe.runHandler = func(ctx context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		started <- req.RequestID
		select {
		case <-ctx.Done():
			return engine.TurnOutcomeCancelled
		case <-release:
			sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "done"},
			})
			return engine.TurnOutcomeCompleted
		}
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	v := openTestView(gw, "sess-life")
	sid := v.key.SessionID

	if v.SubmitInput("") || v.SubmitInput("   ") {
		t.Fatal("empty input must be rejected")
	}
	if v.Interrupt() {
		t.Fatal("idle Interrupt must return false")
	}

	if !v.SubmitInput("hello") {
		t.Fatal("idle SubmitInput must succeed")
	}
	<-started
	if !readRunState(t, v).Running {
		t.Fatal("RunState must be Running while turn is active")
	}
	// 运行中允许排队最多 maxQueuedInputs 条，超限返回 false 并提示 queue_full
	for i := 1; i <= maxQueuedInputs; i++ {
		if !v.SubmitInput(fmt.Sprintf("queued-%d", i)) {
			t.Fatalf("busy SubmitInput #%d must queue", i)
		}
	}
	if v.SubmitInput("overflow") {
		t.Fatal("busy SubmitInput past maxQueuedInputs must be rejected")
	}
	if n := readNotice(t, v); n.Kind != engine.NoticeWarning || n.Code != "queue_full" {
		t.Fatalf("notice after queue overflow = %+v, want queue_full warning", n)
	}
	if drained := v.DrainQueued(); len(drained) != maxQueuedInputs {
		t.Fatalf("DrainQueued = %v, want %d items", drained, maxQueuedInputs)
	}
	if got := v.Queued(); len(got) != 0 {
		t.Fatalf("Queued after drain = %v, want empty", got)
	}

	close(release)
	waitRoomIdle(t, gw, sid)

	if readRunState(t, v).Running {
		t.Fatal("RunState must be idle after turn finishes")
	}
	if recs := v.Records(); len(recs) != 2 {
		t.Fatalf("records = %d, want 2 (user + assistant)", len(recs))
	}

	// 新一轮运行测试 Interrupt
	block := make(chan struct{})
	fe.mu.Lock()
	fe.runHandler = func(ctx context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		started <- req.RequestID
		<-ctx.Done()
		close(block)
		return engine.TurnOutcomeCancelled
	}
	fe.mu.Unlock()

	if !v.SubmitInput("cancel me") {
		t.Fatal("second SubmitInput must succeed")
	}
	reqID := <-started
	if !v.Interrupt() {
		t.Fatal("running Interrupt must return true")
	}
	<-block
	waitRoomIdle(t, gw, sid)

	if n := readNotice(t, v); n.Kind != api.NoticeCancelled {
		t.Fatalf("notice after interrupt = %+v, want cancelled", n)
	}
	fe.mu.Lock()
	cancelled := append([]string(nil), fe.cancelledIDs...)
	fe.mu.Unlock()
	if len(cancelled) != 1 || cancelled[0] != reqID {
		t.Fatalf("Engine.Cancel received %v, want [%s]", cancelled, reqID)
	}
}

func TestGatewayImmediateInterruptDoesNotDropCancel(t *testing.T) {
	fe := newFakeEngine()
	sawCancelledCtx := make(chan bool, 1)
	fe.runHandler = func(ctx context.Context, _ engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		select {
		case <-ctx.Done():
			sawCancelledCtx <- true
			return engine.TurnOutcomeCancelled
		case <-time.After(500 * time.Millisecond):
			sawCancelledCtx <- false
			return engine.TurnOutcomeCompleted
		}
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)
	v := openTestView(gw, "sess-fastcancel")

	if !v.SubmitInput("fast cancel") {
		t.Fatal("SubmitInput failed")
	}
	if !v.Interrupt() {
		t.Fatal("immediate Interrupt must return true")
	}
	if !<-sawCancelledCtx {
		t.Fatal("RunTurn did not observe cancelled ctx")
	}
	waitRoomIdle(t, gw, v.key.SessionID)
	if n := readNotice(t, v); n.Kind != api.NoticeCancelled {
		t.Fatalf("notice = %+v, want cancelled", n)
	}
}

func TestGatewayNewClearGoalResumeAndMonotonicSeq(t *testing.T) {
	fe := newFakeEngine()
	tsOld := time.Date(2026, 12, 10, 8, 30, 0, 0, time.Local)
	longTitle := strings.Repeat("字", 45) + "\nnext line"
	fe.sessions = []engine.SessionMeta{
		{ID: "sess-1234567890", FirstText: longTitle, UpdatedAt: tsOld},
		{ID: "sess-empty", FirstText: "", UpdatedAt: tsOld.Add(-time.Hour)},
	}
	fe.snapshots["sess-1234567890"] = &engine.SessionSnapshot{
		ID: "sess-1234567890",
		Records: []engine.Record{
			{Type: engine.RecUser, Text: "old prompt"},
			{Type: engine.RecMessage, Msg: &model.Message{Role: model.RoleAssistant, Content: "old reply"}},
		},
		Todos: []todo.Item{{Content: "resumed task", Status: todo.StatusInProgress}},
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)
	v := openTestView(gw, "sess-orig")

	// /new 由客户端生成新会话 ID：新房间只留 /new 记录，旧房间不受影响（切换不阻塞）
	fe.currentSink().OnRecord(engine.EventScope{UserID: "uid-test", SessionID: "sess-orig"}, engine.Record{Type: engine.RecUser, Text: "old"})
	seqBeforeNew := gw.SessionSnapshot(v.key).Seq
	oldRecs := len(v.Records())
	v = v.newSession("sess-new")
	if got := gw.SessionSnapshot(v.key).Seq; got <= seqBeforeNew {
		t.Fatalf("new session seq = %d, want > %d", got, seqBeforeNew)
	}
	if recs := v.Records(); len(recs) != 1 || recs[0].Type != api.RecSlash || recs[0].Cmd != "new" {
		t.Fatalf("records after /new = %+v", recs)
	}
	if n := readNotice(t, v); n.Kind != api.NoticeNewConversation {
		t.Fatalf("notice = %+v, want new_conversation", n)
	}
	if got := len(newTestView(gw, "sess-orig").Records()); got != oldRecs {
		t.Fatalf("switching away must not touch the old room: %d records, want %d", got, oldRecs)
	}

	// 验证 ClearRecords
	seqBeforeClear := gw.SessionSnapshot(v.key).Seq
	if !v.ClearRecords() {
		t.Fatal("ClearRecords must succeed")
	}
	if len(v.Records()) != 0 || gw.SessionSnapshot(v.key).Seq <= seqBeforeClear {
		t.Fatalf("ClearRecords did not clear/bump seq")
	}
	if n := readNotice(t, v); n.Kind != api.NoticeCleared {
		t.Fatalf("notice = %+v, want cleared", n)
	}

	// 验证 StartGoal
	if err := v.StartGoal("   "); err == nil {
		t.Fatal("empty goal must fail")
	}
	if n := readNotice(t, v); n.Code != "goal_usage" {
		t.Fatalf("empty goal notice = %+v, want goal_usage", n)
	}
	if err := v.StartGoal("  finish refactor "); err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	if got := fe.goals["uid-test|"+v.key.SessionID]; got != "finish refactor" {
		t.Fatalf("goal objective = %q, want finish refactor", got)
	}
	if n := readNotice(t, v); n.Code != "goal_started" {
		t.Fatalf("goal notice = %+v, want goal_started", n)
	}

	// 验证 ListResumeItems 格式化（40 runes 截断、空文本占位、本地时间）
	items := v.ListResumeItems()
	if len(items) != 2 {
		t.Fatalf("resume items = %d, want 2", len(items))
	}
	if items[0].Title != strings.Repeat("字", 40)+"…" || items[0].UpdatedAt != "12-10 08:30" || items[0].Current {
		t.Fatalf("item[0] = %+v", items[0])
	}
	if items[1].Title != "(no text message)" {
		t.Fatalf("item[1] = %+v, want empty title placeholder", items[1])
	}

	// 验证 CheckoutSession 跨会话切换：序列号只增不减、水合记录与 todo、更新 StartupInfo
	seqBeforeCheckout := gw.SessionSnapshot(v.key).Seq
	if err := v.CheckoutSession("sess-1234567890"); err != nil {
		t.Fatalf("CheckoutSession: %v", err)
	}
	// 网关无焦点态：客户端自己换键后才读到目标会话
	v = newTestView(gw, "sess-1234567890")
	if got := gw.SessionSnapshot(v.key).Seq; got <= seqBeforeCheckout {
		t.Fatalf("seq must strictly increase across session checkout: before=%d after=%d", seqBeforeCheckout, got)
	}
	if len(v.Records()) != 2 {
		t.Fatalf("replayed records = %d, want 2", len(v.Records()))
	}
	if todos := v.Todo(); len(todos) == 0 || todos[0].Content != "resumed task" {
		t.Fatalf("Todo after resume = %+v", todos)
	}
	if n := readNotice(t, v); n.Code != "resumed" || n.Params[api.NoticeParamSessionID] != "sess-123" {
		t.Fatalf("resumed notice = %+v", n)
	}
	if info, ok := v.StartupInfo(); !ok || info.Session != "sess-123" {
		t.Fatalf("StartupInfo after resume = (%+v, %v)", info, ok)
	}

	// 验证 ListResumeItems 空列表与错误分支
	fe.mu.Lock()
	fe.sessions = nil
	fe.mu.Unlock()
	if got := v.ListResumeItems(); len(got) != 0 {
		t.Fatalf("empty ListResumeItems = %+v, want empty", got)
	}
	if n := readNotice(t, v); n.Code != "resume_empty" {
		t.Fatalf("empty resume notice = %+v, want resume_empty", n)
	}

	fe.mu.Lock()
	fe.listErr = errors.New("db down")
	fe.mu.Unlock()
	if got := v.ListResumeItems(); len(got) != 0 {
		t.Fatalf("error ListResumeItems = %+v, want empty", got)
	}
	if n := readNotice(t, v); n.Code != "resume_failed" || n.Params["err"] != "db down" {
		t.Fatalf("ListResumeItems error notice = %+v, want resume_failed", n)
	}

	// 验证 goal_failed 与 SkillItems
	fe.mu.Lock()
	fe.goalErr = errors.New("goal storage broken")
	fe.skills = []engine.SkillItem{{Cmd: "lint", Desc: "run linter"}}
	fe.mu.Unlock()
	if err := v.StartGoal("failing"); err == nil {
		t.Fatal("StartGoal error must propagate")
	}
	if n := readNotice(t, v); n.Code != "goal_failed" || n.Params["err"] != "goal storage broken" {
		t.Fatalf("goal_failed notice = %+v", n)
	}
	if sk := v.SkillItems(); len(sk) != 1 || sk[0].Cmd != "lint" {
		t.Fatalf("SkillItems = %+v, want lint skill", sk)
	}
}

func TestGatewaySessionOpMutualExclusion(t *testing.T) {
	fe := newFakeEngine()
	enteredLoad := make(chan struct{})
	releaseLoad := make(chan struct{})
	fe.loadHook = func(context.Context, string, string) (*engine.SessionSnapshot, error) {
		close(enteredLoad)
		<-releaseLoad
		return &engine.SessionSnapshot{ID: "target"}, nil
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	v := newTestView(gw, "target")

	checkoutDone := make(chan error, 1)
	go func() {
		checkoutDone <- v.CheckoutSession("target")
	}()
	<-enteredLoad

	if v.SubmitInput("blocked") {
		t.Fatal("SubmitInput must be rejected while CheckoutSession holds the room slot")
	}
	if v.ClearRecords() {
		t.Fatal("ClearRecords must be rejected while slot held")
	}
	if err := v.StartGoal("blocked"); err == nil {
		t.Fatal("StartGoal must be rejected while slot held")
	}
	if err := v.CheckoutSession("target"); err == nil {
		t.Fatal("concurrent CheckoutSession on the same room must be rejected")
	}
	// 换到别的房间不受阻：切换不再被其它会话的在途操作绑架
	if !gw.NewSession(api.SessionKey{AgentID: v.key.AgentID, UserID: v.key.UserID, SessionID: "sess-elsewhere"}) {
		t.Fatal("opening a different room must not be blocked by this room's slot")
	}

	close(releaseLoad)
	if err := <-checkoutDone; err != nil {
		t.Fatalf("CheckoutSession failed: %v", err)
	}
	if !v.ClearRecords() {
		t.Fatal("slot must be released after CheckoutSession")
	}

	// 运行中 turn 独占本会话槽位，阻止本会话的变更
	turnStarted := make(chan struct{})
	turnRelease := make(chan struct{})
	fe.mu.Lock()
	fe.runHandler = func(context.Context, engine.TurnRequest, engine.EngineSink) engine.TurnOutcome {
		close(turnStarted)
		<-turnRelease
		return engine.TurnOutcomeCompleted
	}
	fe.mu.Unlock()

	if !v.SubmitInput("running") {
		t.Fatal("SubmitInput failed")
	}
	<-turnStarted

	if v.ClearRecords() {
		t.Fatal("ClearRecords must be rejected while running")
	}
	if err := v.StartGoal("blocked"); err == nil {
		t.Fatal("StartGoal must be rejected while running")
	}
	// 运行中房间的 CheckoutSession 走只读附着：不调用 LoadSession（否则 fe.loadHook 会二次关闭 enteredLoad），且保留实时记录。
	if err := v.CheckoutSession("target"); err != nil {
		t.Fatalf("CheckoutSession on running room must perform read-only attach: %v", err)
	}
	if recs := v.Records(); len(recs) != 1 || recs[0].Text != "running" || !v.RunState().Running {
		t.Fatalf("read-only attach must preserve running room state, got recs=%+v running=%v", recs, v.RunState().Running)
	}
	if !gw.NewSession(api.SessionKey{AgentID: v.key.AgentID, UserID: v.key.UserID, SessionID: "sess-while-running"}) {
		t.Fatal("switching to a new room must stay possible while another turn runs")
	}

	close(turnRelease)
	waitRoomIdle(t, gw, v.key.SessionID)

	// CheckoutSession 失败必须释放槽位
	fe.mu.Lock()
	fe.loadHook = nil
	fe.loadErr = errors.New("missing")
	fe.mu.Unlock()
	if err := v.CheckoutSession("missing"); err == nil {
		t.Fatal("missing session must fail")
	}
	if !v.ClearRecords() {
		t.Fatal("failed CheckoutSession must release slot")
	}
}

func TestGatewayTodoDismissOnSubmitAndReappear(t *testing.T) {
	fe := newFakeEngine()
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)
	v := openTestView(gw, "sess-todo")
	sid := v.key.SessionID

	completed := []todo.Item{{Content: "task a", Status: todo.StatusCompleted}}
	fe.currentSink().OnTodoSnapshot(engine.EventScope{UserID: "uid-test", SessionID: sid}, completed)

	got := v.Todo()
	if len(got) != 1 {
		t.Fatalf("completed todo must stay visible before next submit, got %+v", got)
	}

	if !v.SubmitInput("next turn") {
		t.Fatal("SubmitInput failed")
	}
	waitRoomIdle(t, gw, sid)
	if items := v.Todo(); len(items) != 0 {
		t.Fatalf("completed todo must hide after next submit, got %+v", items)
	}

	// 新一轮 todo_write（哪怕内容一致）重新可见
	fe.currentSink().OnTodoSnapshot(engine.EventScope{UserID: "uid-test", SessionID: sid}, completed)
	if items := v.Todo(); len(items) == 0 {
		t.Fatal("new OnTodoSnapshot must clear dismissed state")
	}
}

func TestGatewayDiscardDeltasAndScopedNoticeCleanup(t *testing.T) {
	fe := newFakeEngine()
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)
	v := openTestView(gw, "sess-deltas")
	sid := v.key.SessionID
	sink := fe.currentSink()
	scope := engine.EventScope{UserID: "uid-test", SessionID: sid}

	sink.OnRecord(scope, engine.Record{Type: engine.RecMessage, Msg: &model.Message{Role: model.RoleAssistant, Content: "prior"}})
	sink.OnRecord(scope, engine.Record{Type: engine.RecDelta, Msg: &model.Message{Role: model.RoleAssistant, Content: "d1"}})
	sink.OnRecord(scope, engine.Record{Type: engine.RecDelta, Msg: &model.Message{Role: model.RoleAssistant, Content: "d2"}})
	sink.OnDiscardDeltas(scope)

	recs := v.Records()
	if len(recs) != 1 || recs[0].Msg == nil || recs[0].Msg.Content != "prior" {
		t.Fatalf("trailing deltas must be discarded cleanly, got %+v", recs)
	}

	// 按 Source 定向设置与清除
	const testSource = "test_source"
	sink.OnNotice(scope, engine.Notice{Kind: engine.NoticeWarning, Source: testSource, Code: "scoped_warning"})
	if n := readNotice(t, v); n.Code != "scoped_warning" {
		t.Fatalf("scoped notice = %+v", n)
	}
	sink.OnNotice(scope, engine.Notice{Kind: engine.NoticeNone, Source: testSource})
	if n := readNotice(t, v); n.Kind != engine.NoticeNone {
		t.Fatalf("notice after scoped clear = %+v, want none", n)
	}

	// 不同 Source 的通知不被误清
	sink.OnNotice(scope, engine.Notice{Kind: engine.NoticeWarning, Code: "other_warning"})
	sink.OnNotice(scope, engine.Notice{Kind: engine.NoticeNone, Source: testSource})
	if n := readNotice(t, v); n.Kind != engine.NoticeWarning || n.Code != "other_warning" {
		t.Fatalf("other source notice was clobbered: %+v", n)
	}
}

func TestGatewayMultiSessionConcurrencyAndIsolation(t *testing.T) {
	fe := newFakeEngine()
	s1Entered := make(chan struct{})
	s2Entered := make(chan struct{})
	var s1Once, s2Once sync.Once
	releaseBoth := make(chan struct{})
	var mu sync.Mutex
	var s1Prompts []string

	fe.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		switch req.SessionID {
		case "s1":
			mu.Lock()
			s1Prompts = append(s1Prompts, req.Prompt)
			mu.Unlock()
			s1Once.Do(func() { close(s1Entered) })
		case "s2":
			s2Once.Do(func() { close(s2Entered) })
		}
		<-releaseBoth
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		sink.OnRecord(scope, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "reply:" + req.SessionID},
		})
		sink.OnTodoSnapshot(scope, []todo.Item{{Content: "todo:" + req.SessionID, Status: todo.StatusInProgress}})
		return engine.TurnOutcomeCompleted
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	if _, _, ok := gw.Submit(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s1"}, "hi s1"); !ok {
		t.Fatal("Submit s1 failed")
	}
	if _, _, ok := gw.Submit(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s2"}, "hi s2"); !ok {
		t.Fatal("Submit s2 failed")
	}
	<-s1Entered
	<-s2Entered

	// 同会话运行中提交进入 s1 队列（不并发起第二轮、也不串入 s2）
	if _, _, ok := gw.Submit(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s1"}, "queued s1"); !ok {
		t.Fatal("concurrent submit on s1 must queue")
	}
	if q1 := gw.Queued(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s1"}); len(q1) != 1 || q1[0] != "queued s1" {
		t.Fatalf("s1 Queued = %v, want [queued s1]", q1)
	}
	if q2 := gw.Queued(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s2"}); len(q2) != 0 {
		t.Fatalf("s2 Queued = %v, want empty", q2)
	}
	mu.Lock()
	if len(s1Prompts) != 1 {
		t.Fatalf("s1 must not launch concurrent RunTurn while active: prompts=%v", s1Prompts)
	}
	mu.Unlock()

	close(releaseBoth)
	waitRoomIdle(t, gw, "s1")
	waitRoomIdle(t, gw, "s2")

	mu.Lock()
	if len(s1Prompts) != 2 || s1Prompts[0] != "hi s1" || s1Prompts[1] != "queued s1" {
		t.Fatalf("s1 sequential prompts = %v, want [hi s1, queued s1]", s1Prompts)
	}
	mu.Unlock()

	r1 := gw.getOrCreateRoom(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s1"})
	r2 := gw.getOrCreateRoom(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s2"})
	if recs := r1.recordsSnapshot(); len(recs) != 4 || recs[1].Msg.Content != "reply:s1" || recs[2].Text != "queued s1" {
		t.Fatalf("s1 records = %+v", recs)
	}
	if recs := r2.recordsSnapshot(); len(recs) != 2 || recs[1].Msg.Content != "reply:s2" {
		t.Fatalf("s2 records = %+v", recs)
	}
	if t1 := r1.todosSnapshot(); len(t1) != 1 || t1[0].Content != "todo:s1" {
		t.Fatalf("s1 todo leaked: %+v", t1)
	}
	if t2 := r2.todosSnapshot(); len(t2) != 1 || t2[0].Content != "todo:s2" {
		t.Fatalf("s2 todo leaked: %+v", t2)
	}
}

func TestGatewayMultiUserIsolationOnSameAgent(t *testing.T) {
	fe := newFakeEngine()
	fe.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "for-" + req.UserID},
		})
		return engine.TurnOutcomeCompleted
	}
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	keyA := api.SessionKey{AgentID: "main", UserID: "user-A", SessionID: "same-channel"}
	keyB := api.SessionKey{AgentID: "main", UserID: "user-B", SessionID: "same-channel"}
	if _, _, ok := gw.Submit(keyA, "hi A"); !ok {
		t.Fatal("Submit A failed")
	}
	if _, _, ok := gw.Submit(keyB, "hi B"); !ok {
		t.Fatal("Submit B failed")
	}
	waitKeyIdle(t, gw, keyA)
	waitKeyIdle(t, gw, keyB)

	recsA := gw.room(keyA).recordsSnapshot()
	recsB := gw.room(keyB).recordsSnapshot()
	if len(recsA) != 2 || recsA[1].Msg.Content != "for-user-A" {
		t.Fatalf("user-A room = %+v", recsA)
	}
	if len(recsB) != 2 || recsB[1].Msg.Content != "for-user-B" {
		t.Fatalf("user-B room = %+v", recsB)
	}
}

func TestGatewayStartGoalDoesNotDisturbOtherSessions(t *testing.T) {
	fe := newFakeEngine()
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	fg := openTestView(gw, "fg-sess")
	fg.ClearRecords()
	fgRecs := len(fg.Records())

	bgKey := api.SessionKey{AgentID: "main", UserID: "im-u2", SessionID: "bg-sess"}
	if err := gw.StartGoal(bgKey, "  monitor service health "); err != nil {
		t.Fatalf("StartGoal: %v", err)
	}
	if got := len(fg.Records()); got != fgRecs {
		t.Fatalf("background goal disturbed the foreground room: %d records, want %d", got, fgRecs)
	}
	if got := fe.goals["im-u2|bg-sess"]; got != "monitor service health" {
		t.Fatalf("bg goal = %q, want monitor service health", got)
	}
}

func TestListResumeItemsFiltersByWorkspace(t *testing.T) {
	fe := newFakeEngine()
	fe.startInfo.WorkDir = "/ws/current"
	fe.sessions = []engine.SessionMeta{
		{ID: "here-1", FirstText: "in this workspace", Workspace: "/ws/current"},
		{ID: "elsewhere", FirstText: "other project", Workspace: "/ws/other"},
		{ID: "legacy", FirstText: "untagged old session"},
	}
	gw, _ := newSingleFakeGateway(t, fe, true)
	gw.store.opts.WorkDir = "/ws/current"
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	filtered := gw.ListResumeItems(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "here-1"}, false)
	if len(filtered) != 2 {
		t.Fatalf("filtered items = %+v, want the current workspace plus untagged legacy", filtered)
	}
	for _, it := range filtered {
		if it.ID == "elsewhere" {
			t.Fatal("other workspace must be hidden by default")
		}
		if it.ID == "here-1" && !it.Current {
			t.Fatal("the addressed session must be marked current")
		}
	}

	all := gw.ListResumeItems(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "here-1"}, true)
	if len(all) != 3 {
		t.Fatalf("all-workspace items = %d, want 3", len(all))
	}
	for _, it := range all {
		if it.ID == "elsewhere" && it.Workspace != "/ws/other" {
			t.Fatalf("workspace must be exposed for cross-project display: %+v", it)
		}
	}
}

func TestCheckoutSessionHydratesOrErrors(t *testing.T) {
	fe := newFakeEngine()
	fe.snapshots["stored"] = &engine.SessionSnapshot{
		ID:      "stored",
		Records: []engine.Record{{Type: engine.RecUser, Text: "old prompt"}},
		Todos:   []todo.Item{{Content: "restored task", Status: todo.StatusInProgress}},
	}
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	// 存储里有历史：水合记录与 todo，并发 resumed 通知
	if err := gw.CheckoutSession(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "stored"}); err != nil {
		t.Fatalf("CheckoutSession(stored): %v", err)
	}
	v := newTestView(gw, "stored")
	if recs := v.Records(); len(recs) != 1 || recs[0].Text != "old prompt" {
		t.Fatalf("hydrated records = %+v", recs)
	}
	if todos := v.Todo(); len(todos) == 0 || todos[0].Content != "restored task" {
		t.Fatalf("hydrated todo = %+v", todos)
	}
	if n := readNotice(t, v); n.Code != "resumed" {
		t.Fatalf("notice = %+v, want resumed", n)
	}

	// 不存在的会话：CheckoutSession 报错且记入房间错误日志
	if err := gw.CheckoutSession(api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "missing-id"}); err == nil {
		t.Fatal("CheckoutSession(missing) must fail")
	}

	// 未知 Agent：拒绝并给 agent_unknown 通知
	if err := gw.CheckoutSession(api.SessionKey{AgentID: "ghost", UserID: "uid-test", SessionID: "whatever"}); err == nil {
		t.Fatal("CheckoutSession on an unknown agent must fail")
	}
	if n := readNotice(t, v); n.Code != "agent_unknown" || n.Params[api.NoticeParamAgentID] != "ghost" {
		t.Fatalf("notice = %+v, want agent_unknown for ghost", n)
	}
}

func TestSessionSnapshotForNonexistentRoomIsEmptyAndIsolated(t *testing.T) {
	fe := newFakeEngine()
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)
	unopened := api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "not-opened"}
	snap1 := gw.SessionSnapshot(unopened)
	if len(snap1.Records) != 0 || snap1.RunState.Running || len(snap1.Queued) != 0 {
		t.Fatalf("unopened room snapshot = %+v, want empty idle room", snap1)
	}
	fe.currentSink().OnRecord(engine.EventScope{UserID: "uid-test", SessionID: "other"}, engine.Record{Type: engine.RecDelta, Text: "x"})
	snap2 := gw.SessionSnapshot(unopened)
	if len(snap2.Records) != 0 || snap2.Seq <= snap1.Seq {
		t.Fatalf("unopened room snapshot after other activity = %+v (prev seq=%d)", snap2, snap1.Seq)
	}
}

func TestGatewayRejectsEmptyUserID(t *testing.T) {
	fe := newFakeEngine()
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	if reqID, _, ok := gw.Submit(api.SessionKey{AgentID: testAgentID, UserID: "  ", SessionID: "s-1"}, "hi"); ok || reqID != "" {
		t.Fatalf("Submit with empty userID = (%q, %v), want rejected", reqID, ok)
	}
	if _, ok := gw.InterruptAndDrainQueued(api.SessionKey{AgentID: testAgentID, UserID: "", SessionID: "s-1"}); ok {
		t.Fatal("InterruptAndDrainQueued with empty userID must return false")
	}
	if gw.NewSession(api.SessionKey{AgentID: testAgentID, UserID: " ", SessionID: "s-1"}) {
		t.Fatal("NewSession with empty userID must return false")
	}
	if gw.ClearRecords(api.SessionKey{AgentID: testAgentID, UserID: "", SessionID: "s-1"}) {
		t.Fatal("ClearRecords with empty userID must return false")
	}
	if err := gw.CheckoutSession(api.SessionKey{AgentID: testAgentID, UserID: "", SessionID: "s-1"}); err == nil {
		t.Fatal("CheckoutSession with empty userID must return error")
	}
	if err := gw.StartGoal(api.SessionKey{AgentID: testAgentID, UserID: " ", SessionID: "s-1"}, "do work"); err == nil {
		t.Fatal("StartGoal with empty userID must return error")
	}
	if _, err := gw.ListSessionsFor(context.Background(), testAgentID, "", ""); err == nil {
		t.Fatal("ListSessionsFor with empty userID must return error")
	}
	if items := gw.ListResumeItems(api.SessionKey{AgentID: testAgentID, UserID: "", SessionID: "s-1"}, false); len(items) != 0 {
		t.Fatalf("ListResumeItems with empty userID = %+v, want empty", items)
	}
}

func TestGatewayQueuedInputSteerAndTailContinuation(t *testing.T) {
	// 1. 验证 SteerSink（DrainSteer -> RestoreSteer -> OnSteerConsumed）完整流转
	fe1 := newFakeEngine()
	fe2 := newFakeEngine()
	turn1Entered := make(chan struct{})
	releaseTurn1 := make(chan struct{})

	var mu sync.Mutex
	var fe1Prompts []string
	var fe2Prompts []string

	var v testView
	fe1.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		fe1Prompts = append(fe1Prompts, req.Prompt)
		isFirst := len(fe1Prompts) == 1
		mu.Unlock()
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		if isFirst {
			close(turn1Entered)
			<-releaseTurn1

			steerSink, ok := sink.(engine.SteerSink)
			if !ok {
				t.Fatal("hub sink must implement engine.SteerSink")
			}
			got := steerSink.DrainSteer(scope)
			if len(got) != 1 || got[0] != "steer-msg" {
				t.Fatalf("DrainSteer = %v, want [steer-msg]", got)
			}
			// 模拟注入失败回滚后，再追加新入队消息，必须保序放在后面
			steerSink.RestoreSteer(scope)
			if !v.SubmitInput("after-restore") {
				t.Fatal("submit after RestoreSteer failed")
			}
			sink.OnRecord(scope, engine.Record{
				Type: engine.RecMessage,
				Msg:  &model.Message{Role: model.RoleAssistant, Content: "turn1 done"},
			})
			return engine.TurnOutcomeCompleted
		}
		sink.OnRecord(scope, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "turn2 continued"},
		})
		return engine.TurnOutcomeCompleted
	}

	fe2.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		fe2Prompts = append(fe2Prompts, req.Prompt)
		mu.Unlock()
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		sink.OnRecord(scope, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: "turn2 on reloaded engine"},
		})
		return engine.TurnOutcomeCompleted
	}

	cfg := newTestGatewayConfig()
	m := cfg.Models[DefaultModelPreset]
	m.Model = "test-model"
	m.APIKey = "sk-test"
	cfg.Models[DefaultModelPreset] = m
	store, _ := newTestConfigStore(t, cfg)
	var idx int
	gw := New(Options{
		Store: store,
		EngineFactory: func(string, EngineOptions) Engine {
			mu.Lock()
			defer mu.Unlock()
			idx++
			if idx == 1 {
				return fe1
			}
			return fe2
		},
	})
	defer gw.Close()
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	v = openTestView(gw, "sess-tail")
	if !v.SubmitInput("initial") {
		t.Fatal("initial SubmitInput failed")
	}
	<-turn1Entered

	if !v.SubmitInput("steer-msg") {
		t.Fatal("queued SubmitInput failed")
	}
	// 运行中经 turn 内宿主工具持久化 MCP 配置但不打断/退役 fe1，本轮结束后在同一引擎续跑合并队列
	if _, err := gw.newHostToolset().upsertMCP(mcpUpsertRequest{
		ID:       "docs",
		Type:     "streamable_http",
		Endpoint: "https://mcp.example.com",
	}); err != nil {
		t.Fatalf("toolUpsertMCP during active turn failed: %v", err)
	}

	close(releaseTurn1)
	// RestoreSteer 退回后，再追加入队应位于 steer-msg 之后；等待续跑全部完成
	waitRoomIdle(t, gw, v.key.SessionID)

	mu.Lock()
	if len(fe1Prompts) != 2 || fe1Prompts[0] != "initial" || fe1Prompts[1] != "steer-msg\n\nafter-restore" {
		t.Fatalf("fe1Prompts = %v, want [initial, steer-msg\\n\\nafter-restore]", fe1Prompts)
	}
	if len(fe2Prompts) != 0 {
		t.Fatalf("fe2Prompts = %v before Reload, want empty", fe2Prompts)
	}
	mu.Unlock()

	// 空闲后通过 Reload 生效持久化变更，下轮懒启动创建 fe2
	if err := gw.Reload(testAgentID); err != nil {
		t.Fatalf("Reload after toolUpsertMCP failed: %v", err)
	}

	// 2. 再测一次多条排队消息在无工具终态结束时按 "\n\n" 合并续跑，以及 OnSteerConsumed 清理
	fe2Turn1Entered := make(chan struct{})
	releaseFe2Turn1 := make(chan struct{})
	var mergedPrompts []string
	var call int
	fe2.mu.Lock()
	fe2.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		call++
		mu.Lock()
		mergedPrompts = append(mergedPrompts, req.Prompt)
		mu.Unlock()
		if call == 1 {
			close(fe2Turn1Entered)
			<-releaseFe2Turn1
		}
		sink.OnRecord(engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}, engine.Record{
			Type: engine.RecMessage,
			Msg:  &model.Message{Role: model.RoleAssistant, Content: fmt.Sprintf("reply-%d", call)},
		})
		return engine.TurnOutcomeCompleted
	}
	fe2.mu.Unlock()

	if !v.SubmitInput("part-0") {
		t.Fatal("part-0 SubmitInput failed")
	}
	<-fe2Turn1Entered
	if !v.SubmitInput("part-1") || !v.SubmitInput("part-2") {
		t.Fatal("queued part-1/part-2 failed")
	}
	close(releaseFe2Turn1)
	waitRoomIdle(t, gw, v.key.SessionID)

	mu.Lock()
	if len(mergedPrompts) != 2 || mergedPrompts[1] != "part-1\n\npart-2" {
		t.Fatalf("mergedPrompts = %v, want [part-0, part-1\\n\\npart-2]", mergedPrompts)
	}
	mu.Unlock()

	// 3. 验证 OnSteerConsumed 会清理 inflightSteer，后续 RestoreSteer 不会复活已消费消息
	room := gw.getOrCreateRoom(v.key)
	steerSink := fe2.currentSink().(engine.SteerSink)
	scope := engine.EventScope{UserID: v.key.UserID, SessionID: v.key.SessionID}
	room.mu.Lock()
	room.enqueueQueuedLocked("will-consume")
	room.mu.Unlock()
	if got := steerSink.DrainSteer(scope); len(got) != 1 || got[0] != "will-consume" {
		t.Fatalf("DrainSteer = %v", got)
	}
	steerSink.OnSteerConsumed(scope)
	steerSink.RestoreSteer(scope)
	if got := v.Queued(); len(got) != 0 {
		t.Fatalf("consumed steer resurrected after OnSteerConsumed: %v", got)
	}
}

func TestGatewayQueuedInputCapRecallAndInterrupt(t *testing.T) {
	fe := newFakeEngine()
	started := make(chan string, 4)
	release := make(chan struct{})
	var mu sync.Mutex
	var prompts []string
	var mode string

	fe.runHandler = func(ctx context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		prompts = append(prompts, req.Prompt)
		curMode := mode
		mu.Unlock()
		started <- req.RequestID

		switch curMode {
		case "block_cancel":
			<-ctx.Done()
			return engine.TurnOutcomeCancelled
		default:
			<-release
			return engine.TurnOutcomeCompleted
		}
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	v := openTestView(gw, "sess-cap")

	// 1. 验证排队上限 3 条与 PopLastQueued LIFO 弹出
	if !v.SubmitInput("base") {
		t.Fatal("base submit failed")
	}
	<-started
	for _, msg := range []string{"q1", "q2", "q3"} {
		if !v.SubmitInput(msg) {
			t.Fatalf("queue %q failed", msg)
		}
	}
	if v.SubmitInput("q4") {
		t.Fatal("4th queued message must be rejected")
	}
	if last, ok := v.PopLastQueued(); !ok || last != "q3" {
		t.Fatalf("PopLastQueued = %q,%v, want q3,true", last, ok)
	}
	if got := v.Queued(); len(got) != 2 || got[0] != "q1" || got[1] != "q2" {
		t.Fatalf("Queued = %v, want [q1 q2]", got)
	}

	// 2. 等待第 1 阶段（含 q1\n\nq2 续跑）结束后，测运行态 InterruptAndDrainQueued 原子取消且不自动续跑
	close(release)
	waitRoomIdle(t, gw, v.key.SessionID)
	mu.Lock()
	mode = "block_cancel"
	prompts = nil
	mu.Unlock()

	if !v.SubmitInput("cancel-target") {
		t.Fatal("cancel-target submit failed")
	}
	<-started
	if !v.SubmitInput("stay-1") || !v.SubmitInput("stay-2") {
		t.Fatal("queue stay-1/stay-2 failed")
	}
	recalled, interrupted := v.InterruptAndDrainQueued()
	if !interrupted || len(recalled) != 2 || recalled[0] != "stay-1" || recalled[1] != "stay-2" {
		t.Fatalf("InterruptAndDrainQueued = %v,%v, want [stay-1 stay-2],true", recalled, interrupted)
	}
	waitRoomIdle(t, gw, v.key.SessionID)
	mu.Lock()
	if len(prompts) != 1 || prompts[0] != "cancel-target" {
		t.Fatalf("cancelled turn must not auto-continue: prompts=%v", prompts)
	}
	prompts = nil
	mu.Unlock()

	// 3. 验证取消收尾窗口内紧跟新 Submit 不会丢失，但 TurnOutcomeCancelled 不自动续跑用户排队输入
	cancelBlockGate := make(chan struct{})
	inCancelHandler := make(chan struct{})
	slowStarted := make(chan struct{})
	fe.mu.Lock()
	fe.runHandler = func(ctx context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		prompts = append(prompts, req.Prompt)
		mu.Unlock()
		if req.Prompt == "slow-cancel" {
			close(slowStarted)
			<-ctx.Done()
			close(inCancelHandler)
			<-cancelBlockGate
			return engine.TurnOutcomeCancelled
		}
		return engine.TurnOutcomeCompleted
	}
	fe.mu.Unlock()

	if !v.SubmitInput("slow-cancel") {
		t.Fatal("slow-cancel submit failed")
	}
	<-slowStarted
	if !v.Interrupt() {
		t.Fatal("Interrupt(slow-cancel) failed")
	}
	<-inCancelHandler
	if !v.SubmitInput("after-cancel") {
		t.Fatal("SubmitInput during cancel tail window failed")
	}
	close(cancelBlockGate)
	waitRoomIdle(t, gw, v.key.SessionID)
	mu.Lock()
	if len(prompts) != 1 || prompts[0] != "slow-cancel" {
		t.Fatalf("cancelled turn must not auto-continue queued user input: prompts=%v", prompts)
	}
	prompts = nil
	mu.Unlock()
	if got := v.Queued(); len(got) != 1 || got[0] != "after-cancel" {
		t.Fatalf("Queued after cancel tail window = %v, want [after-cancel]", got)
	}
	if drained := v.DrainQueued(); len(drained) != 1 || drained[0] != "after-cancel" {
		t.Fatalf("DrainQueued after cancel tail window = %v, want [after-cancel]", drained)
	}

	// 4. TurnOutcomeFailed 不得自动续跑队列，并保留队列供 DrainQueued 抽回；NewSession 与 CheckoutSession 清空队列
	failEntered := make(chan struct{})
	releaseFail := make(chan struct{})
	fe.mu.Lock()
	fe.runHandler = func(_ context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		prompts = append(prompts, req.Prompt)
		mu.Unlock()
		close(failEntered)
		<-releaseFail
		return engine.TurnOutcomeFailed
	}
	fe.mu.Unlock()

	if !v.SubmitInput("will-fail") {
		t.Fatal("will-fail submit failed")
	}
	<-failEntered
	if !v.SubmitInput("keep-after-fail") {
		t.Fatal("keep-after-fail queue failed")
	}
	close(releaseFail)
	waitRoomIdle(t, gw, v.key.SessionID)

	mu.Lock()
	if len(prompts) != 1 || prompts[0] != "will-fail" {
		t.Fatalf("failed turn must not auto-continue: prompts=%v", prompts)
	}
	mu.Unlock()
	if got := v.Queued(); len(got) != 1 || got[0] != "keep-after-fail" {
		t.Fatalf("Queued after failed turn = %v, want [keep-after-fail]", got)
	}
	if drained := v.DrainQueued(); len(drained) != 1 || drained[0] != "keep-after-fail" {
		t.Fatalf("DrainQueued after failed turn = %v", drained)
	}

	// 验证 CheckoutSession 与 NewSession 清空残留队列
	room := gw.getOrCreateRoom(v.key)
	room.mu.Lock()
	room.enqueueQueuedLocked("stale-1")
	room.mu.Unlock()
	fe.mu.Lock()
	fe.snapshots[v.key.SessionID] = &engine.SessionSnapshot{ID: v.key.SessionID}
	fe.mu.Unlock()
	if err := v.CheckoutSession(v.key.SessionID); err != nil {
		t.Fatalf("CheckoutSession failed: %v", err)
	}
	if got := v.Queued(); len(got) != 0 {
		t.Fatalf("CheckoutSession must clear queued inputs, got %v", got)
	}

	vNew := v.newSession("sess-new-clear")
	newRoom := gw.getOrCreateRoom(vNew.key)
	newRoom.mu.Lock()
	newRoom.enqueueQueuedLocked("stale-2")
	newRoom.mu.Unlock()
	if !gw.NewSession(vNew.key) {
		t.Fatal("NewSession failed")
	}
	if got := vNew.Queued(); len(got) != 0 {
		t.Fatalf("NewSession must clear queued inputs, got %v", got)
	}
}

func TestSteerDrainAndRestoreBroadcastRoomState(t *testing.T) {
	fe := newFakeEngine()
	entered := make(chan struct{})
	release := make(chan struct{})
	fe.runHandler = func(_ context.Context, _ engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		close(entered)
		<-release
		return engine.TurnOutcomeCompleted
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	mustEnsureAgent(t, gw, testAgentID)

	stream, unsub := gw.SubscribeStream("", 32)
	defer unsub()

	key := api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s-steer-ev"}
	reqID, queued, ok := gw.Submit(key, "first")
	if !ok || queued || reqID == "" {
		t.Fatalf("first Submit = (%q, %v, %v)", reqID, queued, ok)
	}
	<-entered

	if _, queued, ok := gw.Submit(key, "steered-msg"); !ok || !queued {
		t.Fatalf("second Submit = (%v, %v), want queued", queued, ok)
	}

	// 清空此前已入队的流事件，聚焦 DrainSteer 与 RestoreSteer 广播的 EventRoomState。
	drainStream := func() []api.GatewayEvent {
		var out []api.GatewayEvent
		for {
			select {
			case ev := <-stream:
				out = append(out, ev)
			default:
				return out
			}
		}
	}
	_ = drainStream()

	sink := fe.currentSink().(engine.SteerSink)
	scope := engine.EventScope{UserID: key.UserID, SessionID: key.SessionID, RequestID: reqID}

	// DrainSteer 取出排队输入时必须立即广播 EventRoomState（queued 为空，running=true）。
	items := sink.DrainSteer(scope)
	if len(items) != 1 || items[0] != "steered-msg" {
		t.Fatalf("DrainSteer = %v, want [steered-msg]", items)
	}
	evs := drainStream()
	if len(evs) != 1 || evs[0].Type != api.EventRoomState || evs[0].RoomState == nil || !evs[0].RoomState.Running || len(evs[0].RoomState.Queued) != 0 {
		t.Fatalf("DrainSteer events = %+v, want single EventRoomState{Running:true, Queued:nil}", evs)
	}

	// 再次调用空 DrainSteer 不应产生多余事件。
	if empty := sink.DrainSteer(scope); len(empty) != 0 {
		t.Fatalf("second DrainSteer = %v, want empty", empty)
	}
	if extra := drainStream(); len(extra) != 0 {
		t.Fatalf("empty DrainSteer emitted unexpected events: %+v", extra)
	}

	// RestoreSteer 放回未消费输入时必须广播 EventRoomState 恢复 queued 快照。
	sink.RestoreSteer(scope)
	evs = drainStream()
	if len(evs) != 1 || evs[0].Type != api.EventRoomState || evs[0].RoomState == nil || !evs[0].RoomState.Running || len(evs[0].RoomState.Queued) != 1 || evs[0].RoomState.Queued[0] != "steered-msg" {
		t.Fatalf("RestoreSteer events = %+v, want EventRoomState{Running:true, Queued:[steered-msg]}", evs)
	}

	// 再次空 RestoreSteer 不发冗余事件；然后消费并收尾。
	sink.RestoreSteer(scope)
	if extra := drainStream(); len(extra) != 0 {
		t.Fatalf("empty RestoreSteer emitted unexpected events: %+v", extra)
	}

	_ = sink.DrainSteer(scope)
	sink.OnSteerConsumed(scope)
	close(release)
	waitKeyIdle(t, gw, key)
}

func TestRoomCompactsTrailingDeltasAndEvictsIdleRooms(t *testing.T) {
	fe := newFakeEngine()
	entered := make(chan struct{})
	release := make(chan struct{})
	fe.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		if req.Prompt == "hold-running" {
			close(entered)
			<-release
			return engine.TurnOutcomeCompleted
		}
		sink.OnRecord(scope, engine.Record{Type: engine.RecDelta, Msg: &model.Message{Role: model.RoleAssistant, ReasoningContent: "part-1 "}})
		sink.OnRecord(scope, engine.Record{Type: engine.RecDelta, Msg: &model.Message{Role: model.RoleAssistant, ReasoningContent: "part-2"}})
		sink.OnRecord(scope, engine.Record{Type: engine.RecDelta, Msg: &model.Message{Role: model.RoleAssistant, Content: "hello "}})
		// 定稿消息 ReasoningContent 为空，应自动吸收前面的流式思考并压平全部 RecDelta。
		sink.OnRecord(scope, engine.Record{Type: engine.RecMessage, Msg: &model.Message{Role: model.RoleAssistant, Content: "hello world"}})
		return engine.TurnOutcomeCompleted
	}

	gw, _ := newSingleFakeGateway(t, fe, true, func(o *Options) {
		o.RoomIdleTTL = 30 * time.Millisecond
	})
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	stream, unsub := gw.SubscribeStream("uid-test", 32)
	defer unsub()

	idleKey := api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s-compact"}
	if _, _, ok := gw.Submit(idleKey, "ask"); !ok {
		t.Fatal("Submit idleKey failed")
	}
	waitKeyIdle(t, gw, idleKey)

	recs := gw.Records(idleKey)
	if len(recs) != 2 || recs[0].Type != api.RecUser || recs[1].Type != api.RecMessage {
		t.Fatalf("records after delta compaction = %+v, want [RecUser RecMessage]", recs)
	}
	if recs[1].Msg == nil || recs[1].Msg.Content != "hello world" || recs[1].Msg.ReasoningContent != "part-1 part-2" {
		t.Fatalf("finalized record = %+v, want merged reasoning and content", recs[1].Msg)
	}

	// 验证 SSE 广播出去的定稿 EventRecord 也带有补全后的 ReasoningContent。
	var sawFinal bool
	for draining := true; draining; {
		select {
		case ev := <-stream:
			if ev.Type == api.EventRecord && ev.Record != nil && ev.Record.Type == api.RecMessage {
				if ev.Record.Msg == nil || ev.Record.Msg.ReasoningContent != "part-1 part-2" {
					t.Fatalf("broadcast RecMessage reasoning = %+v", ev.Record.Msg)
				}
				sawFinal = true
			}
		default:
			draining = false
		}
	}
	if !sawFinal {
		t.Fatal("expected normalized RecMessage event on SSE stream")
	}

	// 启动一个仍在运行中的房间，验证后台清道夫会回收超时空闲房间，但绝不回收运行中房间。
	runKey := api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s-running"}
	if _, _, ok := gw.Submit(runKey, "hold-running"); !ok {
		t.Fatal("Submit runKey failed")
	}
	<-entered

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if gw.room(idleKey) == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gw.room(idleKey) != nil {
		t.Fatal("expected idle room exceeding RoomIdleTTL to be evicted by background sweeper")
	}
	if gw.room(runKey) == nil {
		t.Fatal("running room must never be evicted while active")
	}

	close(release)
	waitKeyIdle(t, gw, runKey)
}

func TestResumeListsAndAttachesLiveRunningRoom(t *testing.T) {
	fe := newFakeEngine()
	fe.startInfo.WorkDir = "/ws/current"
	fe.sessions = []engine.SessionMeta{
		{ID: "hist-1", FirstText: "older persisted chat", UpdatedAt: time.Now().Add(-time.Hour), Workspace: "/ws/current"},
	}
	fe.snapshots["hist-1"] = &engine.SessionSnapshot{
		ID:      "hist-1",
		Records: []engine.Record{{Type: engine.RecUser, Text: "older persisted chat"}},
	}

	var enterOnce sync.Once
	entered := make(chan struct{})
	release := make(chan struct{})
	fe.runHandler = func(_ context.Context, req engine.TurnRequest, sink engine.EngineSink) engine.TurnOutcome {
		scope := engine.EventScope{UserID: req.UserID, SessionID: req.SessionID, RequestID: req.RequestID}
		if req.Prompt == "long running analysis" {
			sink.OnRecord(scope, engine.Record{Type: engine.RecDelta, Msg: &model.Message{Role: model.RoleAssistant, Content: "working..."}})
			sink.OnTodoSnapshot(scope, []todo.Item{{Content: "step 1", Status: todo.StatusInProgress}})
			enterOnce.Do(func() { close(entered) })
			<-release
			sink.OnRecord(scope, engine.Record{Type: engine.RecMessage, Msg: &model.Message{Role: model.RoleAssistant, Content: "working... done"}})
			return engine.TurnOutcomeCompleted
		}
		sink.OnRecord(scope, engine.Record{Type: engine.RecMessage, Msg: &model.Message{Role: model.RoleAssistant, Content: "follow-up done"}})
		return engine.TurnOutcomeCompleted
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	gw.store.opts.WorkDir = "/ws/current"
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}

	// 1. 后台启动一个尚未落盘到 SQLite 的运行中房间，并排队一条后续输入。
	liveKey := api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s-live"}
	if _, _, ok := gw.Submit(liveKey, "long running analysis"); !ok {
		t.Fatal("Submit liveKey failed")
	}
	<-entered
	if _, queued, ok := gw.Submit(liveKey, "queued follow-up"); !ok || !queued {
		t.Fatalf("expected queued follow-up, got (%v, %v)", queued, ok)
	}

	// 2. 新终端（不同 sessionID）调 ListResumeItems：运行中房间必须置顶且标 Running=true，持久化历史紧随其后。
	otherKey := api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s-new-tui"}
	items := gw.ListResumeItems(otherKey, false)
	if len(items) != 2 {
		t.Fatalf("ListResumeItems = %+v, want [s-live, hist-1]", items)
	}
	if items[0].ID != "s-live" || !items[0].Running || items[0].Title != "long running analysis" || items[0].Current {
		t.Fatalf("top resume item = %+v, want running s-live", items[0])
	}
	if items[1].ID != "hist-1" || items[1].Running {
		t.Fatalf("second resume item = %+v, want idle hist-1", items[1])
	}

	// 3. CheckoutSession 切到运行中房间必须成功（只读附着），不得覆写流式记录、待办与队列。
	if err := gw.CheckoutSession(liveKey); err != nil {
		t.Fatalf("CheckoutSession on live running room failed: %v", err)
	}
	snap := gw.SessionSnapshot(liveKey)
	if !snap.RunState.Running || len(snap.Records) != 2 || snap.Records[1].Type != api.RecDelta || len(snap.Todos) != 1 || len(snap.Queued) != 1 {
		t.Fatalf("live room snapshot altered after CheckoutSession attach: %+v", snap)
	}
	if snap.Notice.Code != api.NoticeCodeResumed {
		t.Fatalf("attach notice = %+v, want resumed", snap.Notice)
	}

	// 4. 空闲历史房间仍按原路径从 SQLite 水合。
	histKey := api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "hist-1"}
	if err := gw.CheckoutSession(histKey); err != nil {
		t.Fatalf("CheckoutSession(hist-1): %v", err)
	}
	if recs := gw.Records(histKey); len(recs) != 1 || recs[0].Text != "older persisted chat" {
		t.Fatalf("hydrated hist-1 records = %+v", recs)
	}

	close(release)
	waitKeyIdle(t, gw, liveKey)
}

func TestSubmitDeferredIsolatedFromUserSteerAndRecall(t *testing.T) {
	fe := newFakeEngine()
	enteredMain := make(chan struct{})
	releaseMain := make(chan struct{})
	var mu sync.Mutex
	var executed []string
	failNext := false

	fe.runHandler = func(_ context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		executed = append(executed, req.Prompt)
		shouldFail := failNext
		failNext = false
		mu.Unlock()

		if req.Prompt == "main-work" {
			close(enteredMain)
			<-releaseMain
			return engine.TurnOutcomeCompleted
		}
		if shouldFail {
			return engine.TurnOutcomeFailed
		}
		return engine.TurnOutcomeCompleted
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	key := api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s-deferred"}

	stream, unsub := gw.SubscribeStream("uid-test", 64)
	defer unsub()

	reqID, queued, ok := gw.Submit(key, "main-work")
	if !ok || queued {
		t.Fatalf("first Submit = (%v, %v), want running", queued, ok)
	}
	<-enteredMain

	// 同时写入用户交互排队与两条后台定时任务。
	if _, q, ok := gw.Submit(key, "user-follow"); !ok || !q {
		t.Fatalf("user Submit = (%v, %v), want queued", q, ok)
	}
	if _, q, ok := gw.Submit(key, "user-pop-me"); !ok || !q {
		t.Fatalf("second user Submit = (%v, %v), want queued", q, ok)
	}
	if _, def, ok := gw.SubmitDeferred(key, "[Schedule] job-1"); !ok || !def {
		t.Fatalf("first SubmitDeferred = (%v, %v), want deferred", def, ok)
	}
	if _, def, ok := gw.SubmitDeferred(key, "[Schedule] job-2"); !ok || !def {
		t.Fatalf("second SubmitDeferred = (%v, %v), want deferred", def, ok)
	}

	// Queued 只包含用户输入，DeferredCount 为 2，SessionSnapshot 同步一致。
	if got := gw.Queued(key); len(got) != 2 || got[0] != "user-follow" || got[1] != "user-pop-me" {
		t.Fatalf("Queued = %v, want only user items", got)
	}
	if got := gw.DeferredCount(key); got != 2 {
		t.Fatalf("DeferredCount = %d, want 2", got)
	}
	if snap := gw.SessionSnapshot(key); snap.Deferred != 2 || len(snap.Queued) != 2 {
		t.Fatalf("SessionSnapshot = (queued=%v, deferred=%d)", snap.Queued, snap.Deferred)
	}

	// PopLastQueued 只撤回用户排队项，绝不触碰后台 deferred。
	if popped, ok := gw.PopLastQueued(key); !ok || popped != "user-pop-me" {
		t.Fatalf("PopLastQueued = (%q, %v), want user-pop-me", popped, ok)
	}
	if got := gw.DeferredCount(key); got != 2 {
		t.Fatalf("DeferredCount after PopLastQueued = %d, want 2", got)
	}

	// DrainSteer 只取走用户排队项，绝不把后台任务注入当前轮 steer，且事件保留 Deferred=2。
	drainStream := func() []api.GatewayEvent {
		var out []api.GatewayEvent
		for {
			select {
			case ev := <-stream:
				out = append(out, ev)
			default:
				return out
			}
		}
	}
	_ = drainStream()

	sink := fe.currentSink().(engine.SteerSink)
	scope := engine.EventScope{UserID: key.UserID, SessionID: key.SessionID, RequestID: reqID}
	steered := sink.DrainSteer(scope)
	if len(steered) != 1 || steered[0] != "user-follow" {
		t.Fatalf("DrainSteer = %v, want [user-follow] only", steered)
	}
	evs := drainStream()
	if len(evs) != 1 || evs[0].Type != api.EventRoomState || evs[0].RoomState == nil || evs[0].RoomState.Deferred != 2 || len(evs[0].RoomState.Queued) != 0 {
		t.Fatalf("DrainSteer event must preserve Deferred=2: %+v", evs)
	}
	// 恢复用户 steer 放回 user queued，验证轮间续跑优先级：user-follow -> job-1 -> job-2（FIFO 各自独立成轮）。
	sink.RestoreSteer(scope)
	close(releaseMain)
	waitKeyIdle(t, gw, key)

	mu.Lock()
	gotExec := append([]string(nil), executed...)
	mu.Unlock()
	wantExec := []string{
		"main-work",
		"user-follow",
		engine.WrapSystemEvent(engine.EventKindSchedule, "[Schedule] job-1"),
		engine.WrapSystemEvent(engine.EventKindSchedule, "[Schedule] job-2"),
	}
	if len(gotExec) != len(wantExec) {
		t.Fatalf("executed turns = %v, want %v", gotExec, wantExec)
	}
	for i := range wantExec {
		if gotExec[i] != wantExec[i] {
			t.Fatalf("executed[%d] = %q, want %q (all=%v)", i, gotExec[i], wantExec[i], gotExec)
		}
	}
	// 隐藏的 schedule 信封不得在 room.records 中留下 RecUser 气泡。
	for _, rec := range gw.Records(key) {
		if rec.Type == api.RecUser && strings.Contains(rec.Text, "[Schedule] job-") {
			t.Fatalf("hidden schedule event leaked as RecUser: %+v", rec)
		}
	}
	if got := gw.DeferredCount(key); got != 0 {
		t.Fatalf("DeferredCount after completion = %d, want 0", got)
	}

	// 空闲态若存在失败轮残留的用户 queued，SubmitDeferred 不得吞并用户草稿队列。
	enteredFail := make(chan struct{})
	releaseFail := make(chan struct{})
	fe.runHandler = func(_ context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		executed = append(executed, req.Prompt)
		mu.Unlock()
		if req.Prompt == "will-fail" {
			close(enteredFail)
			<-releaseFail
			return engine.TurnOutcomeFailed
		}
		return engine.TurnOutcomeCompleted
	}
	if _, _, ok := gw.Submit(key, "will-fail"); !ok {
		t.Fatal("Submit(will-fail) failed")
	}
	<-enteredFail
	if _, q, ok := gw.Submit(key, "keep-user-draft"); !ok || !q {
		t.Fatalf("Submit(keep-user-draft) = (%v, %v)", q, ok)
	}
	close(releaseFail)
	waitKeyIdle(t, gw, key)

	if _, def, ok := gw.SubmitDeferred(key, "[Schedule] solo"); !ok || def {
		t.Fatalf("idle SubmitDeferred = (%v, %v), want immediate launch", def, ok)
	}
	waitKeyIdle(t, gw, key)

	// 用户残留草稿必须原封不动留在 Queued 里等待用户撤回，不能被 SubmitDeferred 合并执行。
	if leftover := gw.Queued(key); len(leftover) != 1 || leftover[0] != "keep-user-draft" {
		t.Fatalf("SubmitDeferred swallowed leftover user queue: %v", leftover)
	}
}

func TestWorkerEventIdleWakeupDismissAndPlanAMerge(t *testing.T) {
	fe := newFakeEngine()
	var mu sync.Mutex
	var executed []string
	enteredMain := make(chan struct{})
	releaseMain := make(chan struct{})

	fe.runHandler = func(_ context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		executed = append(executed, req.Prompt)
		mu.Unlock()
		if req.Prompt == "main-busy" {
			close(enteredMain)
			<-releaseMain
		}
		return engine.TurnOutcomeCompleted
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	key := api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s-worker"}
	if _, _, ok := gw.Submit(key, "init-warm"); !ok {
		t.Fatal("init submit failed")
	}
	waitKeyIdle(t, gw, key)

	sink := fe.currentSink().(engine.TaskRunSink)
	scope := engine.EventScope{UserID: key.UserID, SessionID: key.SessionID}

	// 1. 空闲态 Worker 完成：立即主动唤醒并写入 RecSystem（而非 RecUser）。
	sink.OnTaskRunCompleted(scope, engine.TaskRunEvent{
		RunID:     "run-idle-1",
		AgentName: "Worker",
		Status:    "completed",
		Elapsed:   "12s",
	})
	waitKeyIdle(t, gw, key)
	foundSys := false
	for _, rec := range gw.Records(key) {
		if rec.Type == api.RecSystem && strings.Contains(rec.Text, "run-idle-1") {
			foundSys = true
		}
		if rec.Type == api.RecUser && strings.Contains(rec.Text, "run-idle-1") {
			t.Fatalf("worker event must not project as RecUser: %+v", rec)
		}
	}
	if !foundSys {
		t.Fatalf("expected RecSystem record for run-idle-1, got %+v", gw.Records(key))
	}

	// 2. 忙碌态入队 -> Dismiss 撤回一条 -> 与用户 steer 按方案 A 合并成单轮且优先于 deferred。
	if _, _, ok := gw.Submit(key, "main-busy"); !ok {
		t.Fatal("main-busy submit failed")
	}
	<-enteredMain
	sink.OnTaskRunCompleted(scope, engine.TaskRunEvent{RunID: "run-keep", AgentName: "Worker", Status: "completed", Elapsed: "5s"})
	sink.OnTaskRunCompleted(scope, engine.TaskRunEvent{RunID: "run-dismiss", AgentName: "Worker", Status: "completed", Elapsed: "6s"})
	sink.DismissTaskRunEvent(scope, "run-dismiss")
	if _, q, ok := gw.Submit(key, "user-add"); !ok || !q {
		t.Fatal("user-add should queue")
	}
	if _, d, ok := gw.SubmitDeferred(key, "[Schedule] after-all"); !ok || !d {
		t.Fatal("schedule should defer")
	}

	fe.mu.Lock()
	fe.activeRuns = []engine.TaskRunActive{{RunID: "run-still-live", AgentName: "Worker", Status: "running", Elapsed: "9s"}}
	fe.mu.Unlock()

	st := gw.RoomStatus(key)
	if !st.Running || len(st.Queued) != 1 || len(st.WorkerEvents) != 1 || st.WorkerEvents[0].RunID != "run-keep" || len(st.Deferred) != 1 || len(st.RunningWorkers) != 1 {
		t.Fatalf("unexpected RoomStatus: %+v", st)
	}

	mu.Lock()
	executed = nil
	mu.Unlock()
	close(releaseMain)
	waitKeyIdle(t, gw, key)

	mu.Lock()
	gotExec := append([]string(nil), executed...)
	mu.Unlock()
	if len(gotExec) != 2 {
		t.Fatalf("executed turns = %d (%v), want 2 (merged worker+user, schedule)", len(gotExec), gotExec)
	}
	merged := gotExec[0]
	if !strings.Contains(merged, `<hyperbot-event kind="taskrun">`) || !strings.Contains(merged, "run-keep") || strings.Contains(merged, "run-dismiss") || !strings.Contains(merged, "user-add") {
		t.Fatalf("unexpected Plan A merged prompt: %q", merged)
	}
	if strings.Index(merged, "run-keep") > strings.Index(merged, "user-add") {
		t.Fatalf("worker event must precede user steer in Plan A merge: %q", merged)
	}
	if !strings.Contains(gotExec[1], `<hyperbot-event kind="schedule">`) {
		t.Fatalf("expected wrapped schedule turn last, got %q", gotExec[1])
	}
}

func TestCancelHoldsWorkerEventsAndQueuedWhileRunningDeferred(t *testing.T) {
	fe := newFakeEngine()
	entered := make(chan struct{}, 2)
	var mu sync.Mutex
	var executed []string
	fe.runHandler = func(ctx context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		mu.Lock()
		executed = append(executed, req.Prompt)
		mu.Unlock()
		if req.Prompt == "cancel-only" || req.Prompt == "cancel-me" {
			entered <- struct{}{}
			<-ctx.Done()
			return engine.TurnOutcomeCancelled
		}
		return engine.TurnOutcomeCompleted
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	key := api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s-cancel"}

	// 1. 无 deferred 任务时 ESC 取消：workerEvents 必须暂缓保留，直至下一轮正常对话被消费。
	if reqID, _, ok := gw.Submit(key, "cancel-only"); !ok || reqID == "" {
		t.Fatal("submit cancel-only failed")
	}
	<-entered
	sink := fe.currentSink().(engine.TaskRunSink)
	scope := engine.EventScope{UserID: key.UserID, SessionID: key.SessionID}
	sink.OnTaskRunCompleted(scope, engine.TaskRunEvent{RunID: "run-hold-1", AgentName: "Worker", Status: "completed", Elapsed: "4s"})
	gw.InterruptAndDrainQueued(key)
	waitKeyIdle(t, gw, key)

	if st := gw.RoomStatus(key); len(st.WorkerEvents) != 1 || st.WorkerEvents[0].RunID != "run-hold-1" {
		t.Fatalf("expected run-hold-1 to stay buffered after ESC cancel without deferred, got %+v", st.WorkerEvents)
	}
	if _, _, ok := gw.Submit(key, "next-normal"); !ok {
		t.Fatal("next-normal failed")
	}
	waitKeyIdle(t, gw, key)
	if st := gw.RoomStatus(key); len(st.WorkerEvents) != 0 {
		t.Fatalf("expected run-hold-1 consumed after next normal turn, got %+v", st.WorkerEvents)
	}

	// 2. 有 deferred 任务时 ESC 取消：schedule 必须先于暂缓的 workerEvents 执行（不得被 workerEvents 抢占）。
	mu.Lock()
	executed = nil
	mu.Unlock()
	if reqID, _, ok := gw.Submit(key, "cancel-me"); !ok || reqID == "" {
		t.Fatal("submit cancel-me failed")
	}
	<-entered
	sink.OnTaskRunCompleted(scope, engine.TaskRunEvent{RunID: "run-hold-2", AgentName: "Worker", Status: "completed", Elapsed: "4s"})
	if _, d, ok := gw.SubmitDeferred(key, "[Schedule] keep-running"); !ok || !d {
		t.Fatal("schedule should defer")
	}
	gw.InterruptAndDrainQueued(key)
	waitKeyIdle(t, gw, key)

	mu.Lock()
	gotExec := append([]string(nil), executed...)
	mu.Unlock()
	if len(gotExec) != 3 || gotExec[0] != "cancel-me" || !strings.Contains(gotExec[1], "[Schedule] keep-running") || !strings.Contains(gotExec[2], "run-hold-2") {
		t.Fatalf("after cancel with deferred executed = %v, want [cancel-me, schedule, run-hold-2]", gotExec)
	}
	if st := gw.RoomStatus(key); len(st.WorkerEvents) != 0 {
		t.Fatalf("expected run-hold-2 drained after deferred completed normally, got %+v", st.WorkerEvents)
	}
}

func TestFailedTurnKeepsWorkerEventsBuffered(t *testing.T) {
	fe := newFakeEngine()
	entered := make(chan struct{})
	release := make(chan struct{})
	fe.runHandler = func(_ context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		if req.Prompt == "boom" {
			close(entered)
			<-release
			return engine.TurnOutcomeFailed
		}
		return engine.TurnOutcomeCompleted
	}
	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	key := api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s-fail-worker"}
	if _, _, ok := gw.Submit(key, "boom"); !ok {
		t.Fatal("boom submit failed")
	}
	<-entered
	sink := fe.currentSink().(engine.TaskRunSink)
	sink.OnTaskRunCompleted(engine.EventScope{UserID: key.UserID, SessionID: key.SessionID}, engine.TaskRunEvent{
		RunID:     "run-after-fail",
		AgentName: "Worker",
		Status:    "completed",
	})
	close(release)
	waitKeyIdle(t, gw, key)

	st := gw.RoomStatus(key)
	if len(st.WorkerEvents) != 1 || st.WorkerEvents[0].RunID != "run-after-fail" {
		t.Fatalf("failed turn must keep workerEvents buffered, got %+v", st.WorkerEvents)
	}
}

func TestRoomStatusTracksActiveTaskPhaseToolsTodoAndGoal(t *testing.T) {
	fe := newFakeEngine()
	entered := make(chan string, 1)
	release := make(chan struct{})
	fe.runHandler = func(ctx context.Context, req engine.TurnRequest, _ engine.EngineSink) engine.TurnOutcome {
		entered <- req.RequestID
		select {
		case <-release:
			return engine.TurnOutcomeCompleted
		case <-ctx.Done():
			return engine.TurnOutcomeCancelled
		}
	}

	gw, _ := newSingleFakeGateway(t, fe, true)
	if err := gw.Init(); err != nil {
		t.Fatal(err)
	}
	key := api.SessionKey{AgentID: testAgentID, UserID: "uid-test", SessionID: "s-status-live"}

	if idle := gw.RoomStatus(key); idle.ActivePhase != api.TurnPhaseIdle || idle.Running {
		t.Fatalf("idle RoomStatus = %+v, want idle", idle)
	}

	fe.mu.Lock()
	fe.goals[key.UserID+"|"+key.SessionID] = "stabilize room status"
	fe.activeRuns = []engine.TaskRunActive{{
		RunID:     "wrk-live-1",
		AgentName: "Worker",
		Status:    "running",
		Elapsed:   "5s",
		Task:      "inspect lock order",
	}}
	fe.mu.Unlock()

	reqID, _, ok := gw.Submit(key, "fix gateway status\nwith extra line")
	if !ok || reqID == "" {
		t.Fatal("submit failed")
	}
	gotReq := <-entered
	scope := engine.EventScope{UserID: key.UserID, SessionID: key.SessionID, RequestID: gotReq}
	sink := fe.currentSink()

	st := gw.RoomStatus(key)
	if !st.Running || st.ActiveSource != api.TurnSourceUser || st.ActiveTask != "fix gateway status" ||
		st.ActiveElapsed == "" || st.ActivePhase != api.TurnPhaseWaitingModel ||
		st.ActiveGoal != "stabilize room status" || len(st.RunningWorkers) != 1 ||
		st.RunningWorkers[0].Task != "inspect lock order" {
		t.Fatalf("initial running RoomStatus = %+v", st)
	}

	// thinking -> responding
	sink.OnRecord(scope, engine.Record{
		Type: engine.RecDelta,
		Msg:  &model.Message{Role: model.RoleAssistant, ReasoningContent: "hmm"},
	})
	if got := gw.RoomStatus(key).ActivePhase; got != api.TurnPhaseThinking {
		t.Fatalf("phase after reasoning delta = %q, want %q", got, api.TurnPhaseThinking)
	}
	sink.OnRecord(scope, engine.Record{
		Type: engine.RecDelta,
		Msg:  &model.Message{Role: model.RoleAssistant, Content: "working on it"},
	})
	if got := gw.RoomStatus(key).ActivePhase; got != api.TurnPhaseResponding {
		t.Fatalf("phase after content delta = %q, want %q", got, api.TurnPhaseResponding)
	}

	// tool_running with two concurrent tool calls -> partial done -> all done
	sink.OnRecord(scope, engine.Record{
		Type: engine.RecMessage,
		Msg: &model.Message{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{
				{ID: "call-1", Function: model.FunctionDefinitionParam{Name: "exec"}},
				{ID: "call-2", Function: model.FunctionDefinitionParam{Name: "read_file"}},
			},
		},
	})
	st = gw.RoomStatus(key)
	if st.ActivePhase != api.TurnPhaseToolRunning || len(st.ActiveTools) != 2 || st.ActiveTools[0] != "exec" || st.ActiveTools[1] != "read_file" {
		t.Fatalf("phase/tools after ToolCalls = %q %v", st.ActivePhase, st.ActiveTools)
	}
	sink.OnRecord(scope, engine.Record{
		Type: engine.RecMessage,
		Msg:  &model.Message{Role: model.RoleTool, ToolID: "call-1", Content: "ok"},
	})
	st = gw.RoomStatus(key)
	if st.ActivePhase != api.TurnPhaseToolRunning || len(st.ActiveTools) != 1 || st.ActiveTools[0] != "read_file" {
		t.Fatalf("phase/tools after call-1 finished = %q %v", st.ActivePhase, st.ActiveTools)
	}
	sink.OnRecord(scope, engine.Record{
		Type: engine.RecMessage,
		Msg:  &model.Message{Role: model.RoleTool, ToolID: "call-2", Content: "ok"},
	})
	st = gw.RoomStatus(key)
	if st.ActivePhase != api.TurnPhaseWaitingModel || len(st.ActiveTools) != 0 {
		t.Fatalf("phase/tools after all tools finished = %q %v", st.ActivePhase, st.ActiveTools)
	}

	// Todo progress
	sink.OnTodoSnapshot(scope, []todo.Item{
		{Content: "design", Status: todo.StatusCompleted},
		{Content: "test", ActiveForm: "running tests", Status: todo.StatusInProgress},
		{Content: "push", Status: todo.StatusPending},
	})
	st = gw.RoomStatus(key)
	if st.TodoProgress == nil || st.TodoProgress.Total != 3 || st.TodoProgress.Completed != 1 || st.TodoProgress.InProgress != "running tests" {
		t.Fatalf("unexpected TodoProgress = %+v", st.TodoProgress)
	}

	// retrying
	sink.OnRecord(scope, engine.Record{Type: engine.RecWarn, Text: "retrying in 1s (attempt 1/3)..."})
	if got := gw.RoomStatus(key).ActivePhase; got != api.TurnPhaseRetrying {
		t.Fatalf("phase after retry warn = %q, want %q", got, api.TurnPhaseRetrying)
	}

	// cancelling
	gw.InterruptAndDrainQueued(key)
	if got := gw.RoomStatus(key).ActivePhase; got != api.TurnPhaseCancelling {
		t.Fatalf("phase after Interrupt = %q, want %q", got, api.TurnPhaseCancelling)
	}

	close(release)
	waitKeyIdle(t, gw, key)
	after := gw.RoomStatus(key)
	if after.Running || after.ActivePhase != api.TurnPhaseIdle || after.ActiveSource != "" ||
		after.ActiveTask != "" || after.ActiveElapsed != "" || len(after.ActiveTools) != 0 {
		t.Fatalf("after turn finished RoomStatus = %+v", after)
	}
}
