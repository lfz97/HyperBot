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

// fakeManagedRunner 模拟受管 Runner，记录 Run/Cancel 调用并通过手动关闭通道结束 turn。
type fakeManagedRunner struct {
	mu        sync.Mutex
	runIDs    []string
	messages  []string
	cancelled []string
	runCalled chan struct{}
	cur       chan *event.Event
}

func newFakeManagedRunner() *fakeManagedRunner {
	return &fakeManagedRunner{runCalled: make(chan struct{}, 8)}
}

func (f *fakeManagedRunner) Run(
	_ context.Context, _ string, _ string, msg model.Message, opts ...agent.RunOption,
) (<-chan *event.Event, error) {
	var ro agent.RunOptions
	for _, o := range opts {
		o(&ro)
	}
	ch := make(chan *event.Event)
	f.mu.Lock()
	f.runIDs = append(f.runIDs, ro.RequestID)
	f.messages = append(f.messages, msg.Content)
	f.cur = ch
	f.mu.Unlock()
	f.runCalled <- struct{}{}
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

func (f *fakeManagedRunner) lastRunID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.runIDs) == 0 {
		return ""
	}
	return f.runIDs[len(f.runIDs)-1]
}

func (f *fakeManagedRunner) cancelIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cancelled...)
}

func (f *fakeManagedRunner) runCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runIDs)
}

func (f *fakeManagedRunner) closeCurrent() {
	f.mu.Lock()
	ch := f.cur
	f.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (f *fakeManagedRunner) sendCurrent(evt *event.Event) {
	f.mu.Lock()
	ch := f.cur
	f.mu.Unlock()
	if ch != nil {
		ch <- evt
		close(ch)
	}
}

func (f *fakeManagedRunner) sentMessages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.messages...)
}

func newDirectSubmitEngine(fake *fakeManagedRunner) *Engine {
	e := GetEngineService("test")
	e.runtime.config.replace(&config.Config{})
	e.runtime.agentRunner = &Agentrunner{Runner: fake, sessionID: "s-direct-submit"}
	e.prepare = nil
	return e
}

func waitIdle(t *testing.T, e *Engine) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !e.turns.isRunning() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("turn 未在 2s 内结束（running 仍为 true）")
}

func TestSubmitInputGateBusyAndIdle(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)

	if !e.SubmitInput("hello") {
		t.Fatal("空闲时必须接受提交")
	}
	<-fake.runCalled
	if e.SubmitInput("second") {
		t.Fatal("turn 进行中必须拒绝提交")
	}
	fake.closeCurrent()
	waitIdle(t, e)

	if !e.SubmitInput("again") {
		t.Fatal("turn 结束后必须恢复可提交")
	}
	<-fake.runCalled
	fake.closeCurrent()
	waitIdle(t, e)

	if got := fake.runCount(); got != 2 {
		t.Fatalf("Run 调用次数=%d, want 2", got)
	}
	if got := len(e.Records()); got != 2 {
		t.Fatalf("用户记录条数=%d, want 2", got)
	}
}

// 每轮只执行一次 prepare，且必须先于 Runner.Run；重试不重复刷新。
func TestRunTurnPreparesOnceBeforeRun(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)
	var calls int
	e.prepare = func(context.Context) error {
		calls++
		return nil
	}

	if !e.SubmitInput("hello") {
		t.Fatal("空闲时必须接受提交")
	}
	<-fake.runCalled
	if calls != 1 {
		t.Fatalf("prepare 调用次数=%d, want 1", calls)
	}
	fake.closeCurrent()
	waitIdle(t, e)
	if calls != 1 {
		t.Fatalf("收尾后 prepare 调用次数=%d, want 1", calls)
	}
}

// prepare 失败时用户消息尚未入库，本轮必须直接结束且不发起 Run（空 prompt 重试会丢输入）。
func TestPrepareFailureEndsTurnWithoutRun(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)
	e.prepare = func(context.Context) error { return errors.New("boom") }

	if !e.SubmitInput("hello") {
		t.Fatal("空闲时必须接受提交")
	}
	waitIdle(t, e)

	if got := fake.runCount(); got != 0 {
		t.Fatalf("prepare 失败不得发起 Run，got %d", got)
	}
	recs := e.Records()
	if len(recs) == 0 {
		t.Fatal("prepare 失败必须留下错误记录")
	}
	last := recs[len(recs)-1]
	if !strings.Contains(last, "runtime prepare failed") || !strings.Contains(last, "boom") {
		t.Fatalf("错误记录内容不符: %s", last)
	}
}

// prepare 期间收到中断时按取消收尾，不再发起 Run。
func TestCancelDuringPrepareSkipsRun(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)
	e.prepare = func(ctx context.Context) error {
		e.Interrupt()
		return ctx.Err()
	}

	if !e.SubmitInput("hello") {
		t.Fatal("空闲时必须接受提交")
	}
	waitIdle(t, e)

	if got := fake.runCount(); got != 0 {
		t.Fatalf("取消后不得发起 Run，got %d", got)
	}
	if got := noticeKind(t, e); got != NoticeCancelled {
		t.Fatalf("notice=%q, want %q", got, NoticeCancelled)
	}
}

func TestSubmitInputEmptyRejected(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)

	if e.SubmitInput("") {
		t.Fatal("空输入必须拒绝（return false）")
	}
	if e.SubmitInput("   ") {
		t.Fatal("纯空白输入同上")
	}
	if e.turns.isRunning() {
		t.Fatal("空输入不得占坑")
	}
	if got := fake.runCount(); got != 0 {
		t.Fatalf("空输入不得触发 Run，got %d", got)
	}
}

func TestInterruptCancelsCurrentRequestID(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)

	e.SubmitInput("hello")
	<-fake.runCalled

	if !e.Interrupt() {
		t.Fatal("运行期 Interrupt 必须返回 true")
	}
	ids := fake.cancelIDs()
	if len(ids) != 1 || ids[0] != fake.lastRunID() {
		t.Fatalf("Cancel 收到 %v, want [%s]（当前 requestID）", ids, fake.lastRunID())
	}
	fake.closeCurrent()
	waitIdle(t, e)
}

func TestPendingCancelNotLeakedToNextTurn(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)

	ts, ok := e.turns.begin()
	if !ok {
		t.Fatal("beginTurn failed on idle engine")
	}
	if !e.Interrupt() {
		t.Fatal("运行期 Interrupt 必须返回 true")
	}
	e.turns.finish(ts)

	if !e.SubmitInput("next") {
		t.Fatal("收尾后必须可提交")
	}
	<-fake.runCalled
	fake.closeCurrent()
	waitIdle(t, e)

	if got := fake.runCount(); got != 1 {
		t.Fatalf("下一轮必须真实发起 Run, got %d", got)
	}
	if got := noticeKind(t, e); got == NoticeCancelled {
		t.Fatal("取消意图泄漏：下一轮被误取消")
	}
}

func TestRetryIsCleanEmptyInvocation(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)

	if !e.SubmitInput("Q1") {
		t.Fatal("空闲时必须接受提交")
	}
	<-fake.runCalled

	// 缩短退避间隔以加速测试（控制器随轮次创建）
	e.turns.mu.Lock()
	cur := e.turns.curTurn
	e.turns.mu.Unlock()
	cur.retryMu.Lock()
	cur.retry.gap = 5 * time.Millisecond
	cur.retryMu.Unlock()

	fake.sendCurrent(&event.Event{Response: &model.Response{
		Done:  true,
		Error: &model.ResponseError{Type: "api_error", Message: "boom"},
	}})

	<-fake.runCalled
	fake.closeCurrent()
	waitIdle(t, e)

	msgs := fake.sentMessages()
	if len(msgs) != 2 {
		t.Fatalf("Run 次数=%d, want 2（首次+重试）: %v", len(msgs), msgs)
	}
	if msgs[0] != "Q1" {
		t.Fatalf("首次 invocation=%q, want 原始输入", msgs[0])
	}
	if msgs[1] != "" {
		t.Fatalf("重试 invocation=%q, want 空消息（干净重试，不喂错误详情）", msgs[1])
	}
	recs := e.Records()
	if len(recs) == 0 {
		t.Fatal("terminal error 应产生错误记录")
	}
}

func TestInterruptIdleReturnsFalse(t *testing.T) {
	e := newDirectSubmitEngine(newFakeManagedRunner())
	if e.Interrupt() {
		t.Fatal("非运行期 Interrupt 必须返回 false")
	}
}

func TestRetryStateIsPerTurn(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)

	if !e.SubmitInput("first") {
		t.Fatal("提交必须成功")
	}
	<-fake.runCalled
	// 在上一轮的控制器上留下脏状态，下一轮必须不受影响
	e.turns.mu.Lock()
	cur := e.turns.curTurn
	e.turns.mu.Unlock()
	cur.retryMu.Lock()
	cur.retry.streak = 2
	cur.retryMu.Unlock()
	fake.closeCurrent()
	waitIdle(t, e)

	if !e.SubmitInput("next") {
		t.Fatal("收尾后必须可提交")
	}
	<-fake.runCalled
	e.turns.mu.Lock()
	next := e.turns.curTurn
	e.turns.mu.Unlock()
	next.retryMu.Lock()
	streak, cancel := next.retry.streak, next.retry.cancelRequested
	next.retryMu.Unlock()
	if streak != 0 || cancel {
		t.Fatalf("新一轮控制器必须全新: streak=%d cancel=%v", streak, cancel)
	}
	fake.closeCurrent()
	waitIdle(t, e)
}
