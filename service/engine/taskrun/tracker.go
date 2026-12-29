package taskrun

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
)

const maxCompletionErrorRunes = 200

// CompletionEvent 描述异步 Worker 进入终态（completed/failed）后的精简状态事件（不含原始 Result 输出）。
type CompletionEvent struct {
	UserID    string
	SessionID string
	RunID     string
	AgentName string
	Status    string
	Elapsed   string
	Error     string
}

// ActiveRunInfo 描述仍在后台执行的 Worker 任务摘要。
type ActiveRunInfo struct {
	RunID     string
	AgentName string
	Status    string
	Elapsed   string
	Task      string
}

// Callbacks 封装 runTracker 向上层发射的终态完成与撤回回调（均在锁外调用）。
type Callbacks struct {
	OnCompleted func(CompletionEvent)
	OnDismiss   func(userID, sessionID, runID string)
}

// Option 配置 taskrun.Manager 的可选行为。
type Option func(*managerOptions)

type managerOptions struct {
	callbacks Callbacks
}

// WithCallbacks 注册 Worker 终态完成通知与工具消费撤回回调。
func WithCallbacks(cb Callbacks) Option {
	return func(o *managerOptions) {
		o.callbacks = cb
	}
}

type syncSpawnCtxKey struct{}

func withSyncSpawn(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, syncSpawnCtxKey{}, true)
}

func isSyncSpawn(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(syncSpawnCtxKey{}).(bool)
	return v
}

type watchEntry struct {
	userID    string
	sessionID string
	waiters   int
	deferred  *CompletionEvent
}

// runTracker 维护「仍需主动唤醒主会话」的异步 Worker 清单，并实现 taskrun.Observer。
// 所有回调均在释放 mu 之后执行，避免与上层 Gateway 锁顺序形成环。
type runTracker struct {
	mu       sync.Mutex
	closing  atomic.Bool
	watchMap map[string]*watchEntry
	cb       Callbacks
}

func newRunTracker(cb Callbacks) *runTracker {
	return &runTracker{
		watchMap: make(map[string]*watchEntry),
		cb:       cb,
	}
}

func (t *runTracker) beginClose() {
	if t == nil {
		return
	}
	t.closing.Store(true)
}

func (t *runTracker) watch(runID, userID, sessionID string) {
	if t == nil || runID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.watchMap[runID]; !exists {
		t.watchMap[runID] = &watchEntry{
			userID:    strings.TrimSpace(userID),
			sessionID: strings.TrimSpace(sessionID),
		}
	}
}

func (t *runTracker) unwatch(runID string) {
	if t == nil || runID == "" {
		return
	}
	t.mu.Lock()
	delete(t.watchMap, runID)
	t.mu.Unlock()
}

func (t *runTracker) enterWait(runID string) {
	if t == nil || runID == "" {
		return
	}
	t.mu.Lock()
	if entry := t.watchMap[runID]; entry != nil {
		entry.waiters++
	}
	t.mu.Unlock()
}

// leaveWaitTimeout 在 Wait 返回 context.DeadlineExceeded 时调用：
//   - 若已在清单中（异步 run 调用 wait_task_run 超时），递减 waiters 并在归零时补发暂存的终态事件；
//   - 若不在清单中（sync 模式等待超时退化为后台任务），将其补录入清单以待后续完成时主动唤醒。
func (t *runTracker) leaveWaitTimeout(runID string) {
	if t == nil || runID == "" {
		return
	}
	var emit *CompletionEvent
	t.mu.Lock()
	if entry := t.watchMap[runID]; entry != nil {
		if entry.waiters > 0 {
			entry.waiters--
		}
		if entry.waiters == 0 && entry.deferred != nil {
			emit = entry.deferred
			entry.deferred = nil
			delete(t.watchMap, runID)
		}
	} else {
		// sync 模式等待超时退化为后台 run；随后框架 Get 会复查一次，若恰好终态则立即 consume/dismiss。
		t.watchMap[runID] = &watchEntry{}
	}
	t.mu.Unlock()

	if emit != nil && t.cb.OnCompleted != nil && !t.closing.Load() {
		t.cb.OnCompleted(*emit)
	}
}

func (t *runTracker) leaveWaitNoConsume(runID string) {
	if t == nil || runID == "" {
		return
	}
	var emit *CompletionEvent
	t.mu.Lock()
	if entry := t.watchMap[runID]; entry != nil {
		if entry.waiters > 0 {
			entry.waiters--
		}
		if entry.waiters == 0 && entry.deferred != nil {
			emit = entry.deferred
			entry.deferred = nil
			delete(t.watchMap, runID)
		}
	}
	t.mu.Unlock()

	if emit != nil && t.cb.OnCompleted != nil && !t.closing.Load() {
		t.cb.OnCompleted(*emit)
	}
}

// consume 在 Get 或 Wait 拿到终态时调用：从清单抹除并通知上层按 runID 撤回未消费队列项。
func (t *runTracker) consume(runID, userID, sessionID string) {
	if t == nil || runID == "" {
		return
	}
	userID = strings.TrimSpace(userID)
	sessionID = strings.TrimSpace(sessionID)

	t.mu.Lock()
	if entry := t.watchMap[runID]; entry != nil {
		if entry.waiters > 0 {
			entry.waiters--
		}
		if userID == "" {
			userID = entry.userID
		}
		if sessionID == "" {
			sessionID = entry.sessionID
		}
		delete(t.watchMap, runID)
	}
	t.mu.Unlock()

	if t.cb.OnDismiss != nil && !t.closing.Load() && userID != "" && sessionID != "" {
		t.cb.OnDismiss(userID, sessionID, runID)
	}
}

func (t *runTracker) cancel(runID string, run *taskrun.Run) {
	if t == nil || runID == "" {
		return
	}
	var userID, sessionID string
	if run != nil {
		userID = strings.TrimSpace(run.OwnerUserID)
		sessionID = strings.TrimSpace(run.ParentSessionID)
	}

	t.mu.Lock()
	if entry := t.watchMap[runID]; entry != nil {
		if userID == "" {
			userID = entry.userID
		}
		if sessionID == "" {
			sessionID = entry.sessionID
		}
		delete(t.watchMap, runID)
	}
	t.mu.Unlock()

	if t.cb.OnDismiss != nil && !t.closing.Load() && userID != "" && sessionID != "" {
		t.cb.OnDismiss(userID, sessionID, runID)
	}
}

// OnRunUpdate 实现 taskrun.Observer：仅在未停机、非主动取消且 runID 位于 watchMap 时发出精简终态信号。
func (t *runTracker) OnRunUpdate(_ context.Context, run taskrun.Run) {
	if t == nil || t.closing.Load() {
		return
	}
	if run.Status != taskrun.StatusCompleted && run.Status != taskrun.StatusFailed {
		return
	}
	runID := strings.TrimSpace(run.ID)
	if runID == "" {
		return
	}

	t.mu.Lock()
	entry := t.watchMap[runID]
	if entry == nil {
		t.mu.Unlock()
		return
	}
	ev := buildCompletionEvent(run)
	if ev.UserID == "" {
		ev.UserID = entry.userID
	}
	if ev.SessionID == "" {
		ev.SessionID = entry.sessionID
	}
	if entry.waiters > 0 {
		// 主 Agent 当前正阻塞在 Wait() 内，暂存终态避免与 Wait() 返回值重复推送。
		cp := ev
		entry.deferred = &cp
		t.mu.Unlock()
		return
	}
	delete(t.watchMap, runID)
	t.mu.Unlock()

	if t.cb.OnCompleted != nil && !t.closing.Load() {
		t.cb.OnCompleted(ev)
	}
}

func buildCompletionEvent(run taskrun.Run) CompletionEvent {
	agentName := strings.TrimSpace(run.AgentName)
	if agentName == "" {
		agentName = "Worker"
	}
	now := time.Now()
	if run.FinishedAt != nil && !run.FinishedAt.IsZero() {
		now = *run.FinishedAt
	}
	ev := CompletionEvent{
		UserID:    strings.TrimSpace(run.OwnerUserID),
		SessionID: strings.TrimSpace(run.ParentSessionID),
		RunID:     strings.TrimSpace(run.ID),
		AgentName: agentName,
		Status:    string(run.Status),
		Elapsed:   flightElapsed(now, run.StartedAt, run.CreatedAt),
	}
	// 成功路径绝不携带原始 Result 或 Summary，倒逼主 Agent 主动调用 get_task_run 完整读取。
	if run.Status == taskrun.StatusFailed {
		if errText := strings.Join(strings.Fields(strings.TrimSpace(run.Error)), " "); errText != "" {
			ev.Error = truncateRunes(errText, maxCompletionErrorRunes)
		}
	}
	return ev
}

// trackingController 装饰 taskrun.Controller（仅注入给工具层，不影响 flight.go 状态栏与内部巡检）。
type trackingController struct {
	inner   taskrun.Controller
	tracker *runTracker
}

func newTrackingController(inner taskrun.Controller, tracker *runTracker) taskrun.Controller {
	if inner == nil || tracker == nil {
		return inner
	}
	return &trackingController{
		inner:   inner,
		tracker: tracker,
	}
}

func (c *trackingController) Spawn(ctx context.Context, req taskrun.SpawnRequest) (taskrun.Run, error) {
	if isSyncSpawn(ctx) {
		return c.inner.Spawn(ctx, req)
	}
	if strings.TrimSpace(req.ID) == "" {
		req.ID = uuid.NewString()
	}
	runID := strings.TrimSpace(req.ID)
	// 先登记 watchMap 再启动后台执行，封死 Worker 极速完成回调早于 Spawn 返回的竞态窗口。
	c.tracker.watch(runID, req.OwnerUserID, req.ParentSessionID)
	run, err := c.inner.Spawn(ctx, req)
	if err != nil {
		c.tracker.unwatch(runID)
		return run, err
	}
	if actualID := strings.TrimSpace(run.ID); actualID != "" && actualID != runID {
		c.tracker.unwatch(runID)
		c.tracker.watch(actualID, run.OwnerUserID, run.ParentSessionID)
	}
	return run, nil
}

func (c *trackingController) List(ctx context.Context, filter taskrun.ListFilter) ([]taskrun.Run, error) {
	return c.inner.List(ctx, filter)
}

func (c *trackingController) Get(ctx context.Context, runID string) (*taskrun.Run, error) {
	run, err := c.inner.Get(ctx, runID)
	if err == nil && run != nil && run.Status.IsTerminal() {
		c.tracker.consume(strings.TrimSpace(run.ID), run.OwnerUserID, run.ParentSessionID)
	}
	return run, err
}

func (c *trackingController) Cancel(ctx context.Context, runID string) (*taskrun.Run, bool, error) {
	id := strings.TrimSpace(runID)
	run, changed, err := c.inner.Cancel(ctx, id)
	c.tracker.cancel(id, run)
	return run, changed, err
}

func (c *trackingController) Wait(ctx context.Context, runID string) (*taskrun.Run, error) {
	id := strings.TrimSpace(runID)
	c.tracker.enterWait(id)
	run, err := c.inner.Wait(ctx, id)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		c.tracker.leaveWaitTimeout(id)
	case err == nil && run != nil && run.Status.IsTerminal():
		c.tracker.consume(id, run.OwnerUserID, run.ParentSessionID)
	default:
		c.tracker.leaveWaitNoConsume(id)
	}
	return run, err
}
