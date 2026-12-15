package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/engine/config"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

type recordedRunCall struct {
	userID    string
	sessionID string
	requestID string
	prompt    string
}

// fakeManagedRunner 模拟受管 Runner，记录各次 Run 的 userID/sessionID/requestID/prompt 并允许按 requestID 控制事件通道。
type fakeManagedRunner struct {
	mu        sync.Mutex
	calls     []recordedRunCall
	cancelled []string
	runCalled chan string
	channels  map[string]chan *event.Event
}

func newFakeManagedRunner() *fakeManagedRunner {
	return &fakeManagedRunner{
		runCalled: make(chan string, 16),
		channels:  make(map[string]chan *event.Event),
	}
}

func (f *fakeManagedRunner) Run(
	_ context.Context, userID string, sessionID string, msg model.Message, opts ...agent.RunOption,
) (<-chan *event.Event, error) {
	var ro agent.RunOptions
	for _, o := range opts {
		o(&ro)
	}
	ch := make(chan *event.Event)
	f.mu.Lock()
	f.calls = append(f.calls, recordedRunCall{
		userID:    userID,
		sessionID: sessionID,
		requestID: ro.RequestID,
		prompt:    msg.Content,
	})
	f.channels[ro.RequestID] = ch
	f.mu.Unlock()
	f.runCalled <- ro.RequestID
	return ch, nil
}

func (f *fakeManagedRunner) Close() error { return nil }

func (f *fakeManagedRunner) Cancel(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelled = append(f.cancelled, id)
	return true
}

func (f *fakeManagedRunner) RunStatus(string) (runner.RunStatus, bool) {
	return runner.RunStatus{}, false
}

func (f *fakeManagedRunner) cancelIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cancelled...)
}

func (f *fakeManagedRunner) runCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeManagedRunner) recordedCalls() []recordedRunCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRunCall(nil), f.calls...)
}

func (f *fakeManagedRunner) closeRun(reqID string) {
	f.mu.Lock()
	ch := f.channels[reqID]
	delete(f.channels, reqID)
	f.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (f *fakeManagedRunner) sendAndClose(reqID string, evt *event.Event) {
	f.mu.Lock()
	ch := f.channels[reqID]
	delete(f.channels, reqID)
	f.mu.Unlock()
	if ch != nil {
		ch <- evt
		close(ch)
	}
}

func newTestRunEngine(fake *fakeManagedRunner) (*Engine, *recordingSink) {
	e := New()
	sink := &recordingSink{}
	e.SetSink(sink)
	e.runtime.config.replace(&config.Config{DefaultUserID: "default-user"})
	e.runtime.agentRunner = &Agentrunner{Runner: fake}
	e.prepare = nil
	return e, sink
}

// 每轮只执行一次 prepare，且必须先于 Runner.Run；重试不重复刷新。
func TestRunTurnPreparesOnceBeforeRun(t *testing.T) {
	fake := newFakeManagedRunner()
	e, _ := newTestRunEngine(fake)
	var calls int
	e.prepare = func(context.Context) error {
		calls++
		return nil
	}

	done := make(chan TurnOutcome, 1)
	go func() {
		done <- e.RunTurn(context.Background(), TurnRequest{SessionID: "s1", RequestID: "r1", Prompt: "hello"})
	}()

	reqID := <-fake.runCalled
	if calls != 1 {
		t.Fatalf("prepare 调用次数=%d, want 1", calls)
	}
	fake.closeRun(reqID)
	if out := <-done; out != TurnOutcomeCompleted {
		t.Fatalf("outcome = %q, want completed", out)
	}
	if calls != 1 {
		t.Fatalf("收尾后 prepare 调用次数=%d, want 1", calls)
	}
}

// prepare 失败时用户消息尚未入库，本轮必须直接结束且不发起 Run（空 prompt 重试会丢输入）。
func TestPrepareFailureEndsTurnWithoutRun(t *testing.T) {
	fake := newFakeManagedRunner()
	e, sink := newTestRunEngine(fake)
	e.prepare = func(context.Context) error { return errors.New("boom") }

	out := e.RunTurn(context.Background(), TurnRequest{UserID: "u-prep", SessionID: "s1", RequestID: "r1", Prompt: "hello"})
	if out != TurnOutcomeFailed {
		t.Fatalf("outcome = %q, want failed", out)
	}
	if got := fake.runCount(); got != 0 {
		t.Fatalf("prepare 失败不得发起 Run，got %d", got)
	}
	recs := sink.snapshotRecords()
	if len(recs) == 0 {
		t.Fatal("prepare 失败必须留下错误记录")
	}
	last := recs[len(recs)-1]
	wantScope := EventScope{UserID: "u-prep", SessionID: "s1", RequestID: "r1"}
	if last.scope != wantScope || last.rec.Type != RecError ||
		!strings.Contains(last.rec.Text, "runtime prepare failed") || !strings.Contains(last.rec.Text, "boom") {
		t.Fatalf("错误记录内容不符: %+v", last)
	}
}

// prepare 期间收到中断时按取消收尾，不再发起 Run。
func TestCancelDuringPrepareReturnsCancelled(t *testing.T) {
	fake := newFakeManagedRunner()
	e, _ := newTestRunEngine(fake)
	e.prepare = func(ctx context.Context) error {
		e.Cancel("r1")
		return ctx.Err()
	}

	out := e.RunTurn(context.Background(), TurnRequest{SessionID: "s1", RequestID: "r1", Prompt: "hello"})
	if out != TurnOutcomeCancelled {
		t.Fatalf("outcome = %q, want cancelled", out)
	}
	if got := fake.runCount(); got != 0 {
		t.Fatalf("取消后不得发起 Run，got %d", got)
	}
}

func TestRunTurnEmptySessionRejected(t *testing.T) {
	fake := newFakeManagedRunner()
	e, sink := newTestRunEngine(fake)

	if out := e.RunTurn(context.Background(), TurnRequest{SessionID: "  ", Prompt: "hello"}); out != TurnOutcomeFailed {
		t.Fatalf("empty session must fail, got %q", out)
	}
	if got := fake.runCount(); got != 0 {
		t.Fatalf("empty session must not trigger Run, got %d", got)
	}
	if recs := sink.snapshotRecords(); len(recs) == 0 || recs[0].rec.Type != RecError {
		t.Fatalf("empty session must emit error record, got %+v", recs)
	}
}

func TestRunTurnPropagatesExplicitAndFallbackUserID(t *testing.T) {
	fake := newFakeManagedRunner()
	e, sink := newTestRunEngine(fake)

	done1 := make(chan TurnOutcome, 1)
	go func() {
		done1 <- e.RunTurn(context.Background(), TurnRequest{
			UserID:    "im-user-42",
			SessionID: "s1",
			RequestID: "r-explicit",
			Prompt:    "hi",
		})
	}()
	reqID1 := <-fake.runCalled
	fake.sendAndClose(reqID1, &event.Event{Response: &model.Response{
		Choices: []model.Choice{{Message: model.NewAssistantMessage("ok-explicit")}},
	}})
	if out := <-done1; out != TurnOutcomeCompleted {
		t.Fatalf("explicit user outcome = %q", out)
	}

	done2 := make(chan TurnOutcome, 1)
	go func() {
		done2 <- e.RunTurn(context.Background(), TurnRequest{
			SessionID: "s2",
			RequestID: "r-fallback",
			Prompt:    "hi2",
		})
	}()
	reqID2 := <-fake.runCalled
	fake.sendAndClose(reqID2, &event.Event{Response: &model.Response{
		Choices: []model.Choice{{Message: model.NewAssistantMessage("ok-fallback")}},
	}})
	if out := <-done2; out != TurnOutcomeCompleted {
		t.Fatalf("fallback user outcome = %q", out)
	}

	calls := fake.recordedCalls()
	if len(calls) != 2 || calls[0].userID != "im-user-42" || calls[1].userID != "default-user" {
		t.Fatalf("recorded Run userIDs mismatch: %+v", calls)
	}
	recs := sink.snapshotRecords()
	if len(recs) != 2 ||
		recs[0].scope != (EventScope{UserID: "im-user-42", SessionID: "s1", RequestID: "r-explicit"}) ||
		recs[1].scope != (EventScope{UserID: "default-user", SessionID: "s2", RequestID: "r-fallback"}) {
		t.Fatalf("sink scopes mismatch: %+v", recs)
	}
}

func TestCancelCancelsActiveRequestID(t *testing.T) {
	fake := newFakeManagedRunner()
	e, _ := newTestRunEngine(fake)

	done := make(chan TurnOutcome, 1)
	go func() {
		done <- e.RunTurn(context.Background(), TurnRequest{SessionID: "s1", RequestID: "r-cancel", Prompt: "hello"})
	}()
	reqID := <-fake.runCalled

	if !e.Cancel(reqID) {
		t.Fatal("运行期 Cancel 必须返回 true")
	}
	ids := fake.cancelIDs()
	if len(ids) != 1 || ids[0] != reqID {
		t.Fatalf("Cancel 收到 %v, want [%s]（当前 requestID）", ids, reqID)
	}
	fake.closeRun(reqID)
	if out := <-done; out != TurnOutcomeCancelled {
		t.Fatalf("outcome = %q, want cancelled", out)
	}
}

func TestPendingCancelNotLeakedToNextRun(t *testing.T) {
	fake := newFakeManagedRunner()
	e, _ := newTestRunEngine(fake)

	ar, ok := e.runs.begin(context.Background(), "stale-req")
	if !ok {
		t.Fatal("begin failed on idle engine")
	}
	if !e.Cancel("stale-req") {
		t.Fatal("运行期 Cancel 必须返回 true")
	}
	e.runs.finish(ar)

	done := make(chan TurnOutcome, 1)
	go func() {
		done <- e.RunTurn(context.Background(), TurnRequest{SessionID: "s1", RequestID: "next-req", Prompt: "next"})
	}()
	reqID := <-fake.runCalled
	fake.closeRun(reqID)
	if out := <-done; out != TurnOutcomeCompleted {
		t.Fatalf("下一轮不得被泄漏取消: outcome=%q", out)
	}
	if got := fake.runCount(); got != 1 {
		t.Fatalf("下一轮必须真实发起 Run, got %d", got)
	}
}

func TestRetryIsCleanEmptyInvocation(t *testing.T) {
	fake := newFakeManagedRunner()
	e, sink := newTestRunEngine(fake)

	done := make(chan TurnOutcome, 1)
	go func() {
		done <- e.RunTurn(context.Background(), TurnRequest{SessionID: "s1", RequestID: "r-retry", Prompt: "Q1"})
	}()
	reqID := <-fake.runCalled

	// 缩短退避间隔以加速测试（控制器随运行创建）
	e.runs.mu.Lock()
	cur := e.runs.runs[reqID]
	e.runs.mu.Unlock()
	cur.retryMu.Lock()
	cur.retry.gap = 5 * time.Millisecond
	cur.retryMu.Unlock()

	fake.sendAndClose(reqID, &event.Event{Response: &model.Response{
		Done:  true,
		Error: &model.ResponseError{Type: "api_error", Message: "boom"},
	}})

	reqID2 := <-fake.runCalled
	fake.closeRun(reqID2)
	if out := <-done; out != TurnOutcomeCompleted {
		t.Fatalf("retry outcome = %q, want completed", out)
	}

	calls := fake.recordedCalls()
	if len(calls) != 2 {
		t.Fatalf("Run 次数=%d, want 2（首次+重试）: %+v", len(calls), calls)
	}
	if calls[0].prompt != "Q1" {
		t.Fatalf("首次 invocation=%q, want 原始输入", calls[0].prompt)
	}
	if calls[1].prompt != "" {
		t.Fatalf("重试 invocation=%q, want 空消息（干净重试，不喂错误详情）", calls[1].prompt)
	}
	if recs := sink.snapshotRecords(); len(recs) == 0 {
		t.Fatal("terminal error 应产生错误记录")
	}
}

func TestCancelIdleReturnsFalse(t *testing.T) {
	e, _ := newTestRunEngine(newFakeManagedRunner())
	if e.Cancel("non-existent") {
		t.Fatal("非运行期 Cancel 必须返回 false")
	}
}

func TestRetryStateIsPerRun(t *testing.T) {
	fake := newFakeManagedRunner()
	e, _ := newTestRunEngine(fake)

	done := make(chan TurnOutcome, 1)
	go func() {
		done <- e.RunTurn(context.Background(), TurnRequest{SessionID: "s1", RequestID: "r1", Prompt: "first"})
	}()
	req1 := <-fake.runCalled
	e.runs.mu.Lock()
	cur := e.runs.runs[req1]
	e.runs.mu.Unlock()
	cur.retryMu.Lock()
	cur.retry.streak = 2
	cur.retryMu.Unlock()
	fake.closeRun(req1)
	<-done

	done2 := make(chan TurnOutcome, 1)
	go func() {
		done2 <- e.RunTurn(context.Background(), TurnRequest{SessionID: "s1", RequestID: "r2", Prompt: "next"})
	}()
	req2 := <-fake.runCalled
	e.runs.mu.Lock()
	next := e.runs.runs[req2]
	e.runs.mu.Unlock()
	next.retryMu.Lock()
	streak, cancel := next.retry.streak, next.retry.cancelRequested
	next.retryMu.Unlock()
	if streak != 0 || cancel {
		t.Fatalf("新一轮控制器必须全新: streak=%d cancel=%v", streak, cancel)
	}
	fake.closeRun(req2)
	<-done2
}

// TestRunTurnConcurrentDifferentSessions 验证多会话并发执行时会话路由与事件派发互不干扰。
func TestRunTurnConcurrentDifferentSessions(t *testing.T) {
	fake := newFakeManagedRunner()
	e, sink := newTestRunEngine(fake)

	done1 := make(chan TurnOutcome, 1)
	done2 := make(chan TurnOutcome, 1)
	go func() {
		done1 <- e.RunTurn(context.Background(), TurnRequest{UserID: "u1", SessionID: "s1", RequestID: "r1", Prompt: "hi-1"})
	}()
	go func() {
		done2 <- e.RunTurn(context.Background(), TurnRequest{UserID: "u2", SessionID: "s2", RequestID: "r2", Prompt: "hi-2"})
	}()

	// 两个会话同时在飞，均已进入 Runner.Run
	gotIDs := map[string]bool{}
	gotIDs[<-fake.runCalled] = true
	gotIDs[<-fake.runCalled] = true
	if !gotIDs["r1"] || !gotIDs["r2"] {
		t.Fatalf("expected both r1 and r2 running concurrently, got %+v", gotIDs)
	}

	fake.sendAndClose("r1", &event.Event{Response: &model.Response{
		Choices: []model.Choice{{Message: model.NewAssistantMessage("reply-1")}},
	}})
	fake.sendAndClose("r2", &event.Event{Response: &model.Response{
		Choices: []model.Choice{{Message: model.NewAssistantMessage("reply-2")}},
	}})

	if out := <-done1; out != TurnOutcomeCompleted {
		t.Fatalf("s1 outcome = %q, want completed", out)
	}
	if out := <-done2; out != TurnOutcomeCompleted {
		t.Fatalf("s2 outcome = %q, want completed", out)
	}

	byScope := map[EventScope]string{}
	for _, entry := range sink.snapshotRecords() {
		if entry.rec.Msg != nil {
			byScope[entry.scope] = entry.rec.Msg.Content
		}
	}
	if byScope[EventScope{UserID: "u1", SessionID: "s1", RequestID: "r1"}] != "reply-1" ||
		byScope[EventScope{UserID: "u2", SessionID: "s2", RequestID: "r2"}] != "reply-2" {
		t.Fatalf("session records mixed up: %+v", byScope)
	}
}
