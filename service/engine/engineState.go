package engine

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// activeRun 是一轮执行在引擎内的轻量状态：请求 ID 与可取消上下文。
type activeRun struct {
	requestID string
	ctx       context.Context
	cancel    context.CancelFunc
}

func newActiveRun(parent context.Context, requestID string) *activeRun {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	return &activeRun{
		requestID: requestID,
		ctx:       ctx,
		cancel:    cancel,
	}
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

func (r *runRegistry) begin(parent context.Context, requestID string) (*activeRun, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.shuttingDown {
		return nil, false
	}
	if requestID == "" {
		requestID = uuid.NewString()
	}
	if _, exists := r.runs[requestID]; exists {
		return nil, false
	}
	ar := newActiveRun(parent, requestID)
	r.runs[requestID] = ar
	r.wg.Add(1)
	return ar, true
}

func (r *runRegistry) finish(ar *activeRun) {
	if ar == nil {
		return
	}
	r.mu.Lock()
	if cur, ok := r.runs[ar.requestID]; ok && cur == ar {
		delete(r.runs, ar.requestID)
	}
	r.mu.Unlock()
	ar.cancel()
	r.wg.Done()
}

func (r *runRegistry) cancel(requestID string) *activeRun {
	r.mu.Lock()
	ar := r.runs[requestID]
	r.mu.Unlock()
	if ar == nil {
		return nil
	}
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
