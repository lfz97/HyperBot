package engine

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// activeRun 是一轮执行在引擎内的轻量状态：请求 ID、可取消上下文与重试控制器。
type activeRun struct {
	reqID  string
	ctx    context.Context
	cancel context.CancelFunc

	// retryMu 只保护 retry：执行 goroutine 与 Cancel/Shutdown 并发访问。
	retryMu sync.Mutex
	retry   retryController
}

func newActiveRun(parent context.Context, reqID string) *activeRun {
	if parent == nil {
		parent = context.Background()
	}
	if reqID == "" {
		reqID = uuid.NewString()
	}
	ctx, cancel := context.WithCancel(parent)
	return &activeRun{
		reqID:  reqID,
		ctx:    ctx,
		cancel: cancel,
		retry:  newRetryController(defaultErrorMaxTimes, defaultErrorSleepGap),
	}
}

// requestCancel 置位取消意图，供 RunTurn 在边界处消费。
func (r *activeRun) requestCancel() {
	r.retryMu.Lock()
	r.retry.cancelRequested = true
	r.retryMu.Unlock()
}

func (r *activeRun) consumeCancelRequested() bool {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	requested := r.retry.cancelRequested
	r.retry.cancelRequested = false
	return requested
}

func (r *activeRun) retryFail() (n int, exhausted bool) {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	return r.retry.fail()
}

func (r *activeRun) retryRecharge() {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	r.retry.recharge()
}

func (r *activeRun) retryBackoff() time.Duration {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	return r.retry.backoff()
}

func (r *activeRun) retryLimit() int {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	return r.retry.limit()
}

// runRegistry 按 requestID 登记并发在途运行，供 Cancel 与 Shutdown 管理生命周期。
type runRegistry struct {
	mu           sync.Mutex
	wg           sync.WaitGroup
	shuttingDown bool
	runs         map[string]*activeRun
}

func newRunRegistry() *runRegistry {
	return &runRegistry{runs: make(map[string]*activeRun)}
}

func (r *runRegistry) begin(parent context.Context, reqID string) (*activeRun, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.shuttingDown {
		return nil, false
	}
	if reqID == "" {
		reqID = uuid.NewString()
	}
	if _, exists := r.runs[reqID]; exists {
		return nil, false
	}
	ar := newActiveRun(parent, reqID)
	r.runs[reqID] = ar
	r.wg.Add(1)
	return ar, true
}

func (r *runRegistry) finish(ar *activeRun) {
	if ar == nil {
		return
	}
	r.mu.Lock()
	if cur, ok := r.runs[ar.reqID]; ok && cur == ar {
		delete(r.runs, ar.reqID)
	}
	r.mu.Unlock()
	ar.cancel()
	r.wg.Done()
}

func (r *runRegistry) cancel(reqID string) *activeRun {
	r.mu.Lock()
	ar := r.runs[reqID]
	r.mu.Unlock()
	if ar == nil {
		return nil
	}
	ar.requestCancel()
	ar.cancel()
	return ar
}

func (r *runRegistry) beginShutdownAndCancelAll() []*activeRun {
	r.mu.Lock()
	r.shuttingDown = true
	all := make([]*activeRun, 0, len(r.runs))
	for _, ar := range r.runs {
		all = append(all, ar)
	}
	r.mu.Unlock()

	for _, ar := range all {
		ar.requestCancel()
		ar.cancel()
	}
	return all
}

func (r *runRegistry) wait(d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}
