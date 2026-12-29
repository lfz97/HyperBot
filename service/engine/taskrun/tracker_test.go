package taskrun

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type trackerStubController struct {
	mu      sync.Mutex
	runs    map[string]*taskrun.Run
	waitCh  map[string]chan struct{}
	waitErr error
	obs     taskrun.Observer
}

func newTrackerStubController() *trackerStubController {
	return &trackerStubController{
		runs:   make(map[string]*taskrun.Run),
		waitCh: make(map[string]chan struct{}),
	}
}

func (c *trackerStubController) Spawn(_ context.Context, req taskrun.SpawnRequest) (taskrun.Run, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := req.ID
	if id == "" {
		id = "auto-id"
	}
	now := time.Now()
	r := taskrun.Run{
		ID:              id,
		OwnerUserID:     req.OwnerUserID,
		ParentSessionID: req.ParentSessionID,
		AgentName:       req.AgentName,
		Task:            req.Task,
		Status:          taskrun.StatusRunning,
		CreatedAt:       now,
		StartedAt:       &now,
	}
	c.runs[id] = &r
	c.waitCh[id] = make(chan struct{})
	return r, nil
}

func (c *trackerStubController) List(_ context.Context, filter taskrun.ListFilter) ([]taskrun.Run, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []taskrun.Run
	for _, r := range c.runs {
		if filter.OwnerUserID != "" && r.OwnerUserID != filter.OwnerUserID {
			continue
		}
		if filter.ParentSessionID != "" && r.ParentSessionID != filter.ParentSessionID {
			continue
		}
		out = append(out, *r)
	}
	return out, nil
}

func (c *trackerStubController) Get(_ context.Context, runID string) (*taskrun.Run, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.runs[runID]
	if r == nil {
		return nil, taskrun.ErrRunNotFound
	}
	cp := *r
	return &cp, nil
}

func (c *trackerStubController) Cancel(_ context.Context, runID string) (*taskrun.Run, bool, error) {
	c.finish(runID, taskrun.StatusCanceled, "", "canceled")
	r, err := c.Get(context.Background(), runID)
	return r, err == nil, err
}

func (c *trackerStubController) Wait(ctx context.Context, runID string) (*taskrun.Run, error) {
	c.mu.Lock()
	r := c.runs[runID]
	ch := c.waitCh[runID]
	errOverride := c.waitErr
	var snap taskrun.Run
	if r != nil {
		snap = *r
	}
	c.mu.Unlock()
	if errOverride != nil {
		return nil, errOverride
	}
	if r == nil {
		return nil, taskrun.ErrRunNotFound
	}
	if snap.Status.IsTerminal() {
		return &snap, nil
	}
	select {
	case <-ch:
		return c.Get(ctx, runID)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *trackerStubController) finish(id string, status taskrun.Status, result, errText string) {
	c.mu.Lock()
	r := c.runs[id]
	if r == nil {
		c.mu.Unlock()
		return
	}
	now := time.Now()
	r.Status = status
	r.Result = result
	r.Summary = result
	r.Error = errText
	r.FinishedAt = &now
	r.UpdatedAt = now
	view := *r
	obs := c.obs
	ch := c.waitCh[id]
	c.mu.Unlock()

	// 严格复刻 inprocess.Service 顺序：先回调 Observer，再唤醒 Wait。
	if obs != nil {
		obs.OnRunUpdate(context.Background(), view)
	}
	if ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
}

func findManagerTool(t *testing.T, mgr *Manager, name string) tool.CallableTool {
	t.Helper()
	for _, tl := range mgr.Tools() {
		if tl.Declaration().Name == name {
			return tl.(tool.CallableTool)
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil
}

func TestTrackerAsyncCompletionIsStatusOnlyAndDeduplicated(t *testing.T) {
	ctrl := newTrackerStubController()
	var mu sync.Mutex
	var completed []CompletionEvent
	var dismissed []string

	mgr, err := NewWithController(ctrl, "Worker", nil, WithCallbacks(Callbacks{
		OnCompleted: func(ev CompletionEvent) {
			mu.Lock()
			completed = append(completed, ev)
			mu.Unlock()
		},
		OnDismiss: func(_, _, runID string) {
			mu.Lock()
			dismissed = append(dismissed, runID)
			mu.Unlock()
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctrl.obs = mgr.Observer()

	ctx, _ := testInvocationContext("app", "u1", "s1")
	spawnTool := findManagerTool(t, mgr, StartTaskRunToolName)
	raw, err := spawnTool.Call(ctx, []byte(`{"task":"do work","mode":"async"}`))
	if err != nil {
		t.Fatalf("spawn async: %v", err)
	}
	run := raw.(taskrun.Run)

	// 确认 ActiveRuns 含在途任务与描述
	if active := mgr.ActiveRuns(ctx, "u1", "s1"); len(active) != 1 || active[0].RunID != run.ID || active[0].Task != "do work" {
		t.Fatalf("ActiveRuns = %+v, want [%s / %q]", active, run.ID, "do work")
	}

	ctrl.finish(run.ID, taskrun.StatusCompleted, "HUGE SECRET RESULT", "")
	mu.Lock()
	defer mu.Unlock()
	if len(completed) != 1 {
		t.Fatalf("completed = %+v, want 1 event", completed)
	}
	if completed[0].RunID != run.ID || completed[0].Status != "completed" || completed[0].Error != "" {
		t.Fatalf("unexpected completion event: %+v", completed[0])
	}
	// 主 Agent 事后调 get_task_run 仍触发 dismiss，以便撤回尚未消费的队列项。
	mu.Unlock()
	getTool := findManagerTool(t, mgr, GetTaskRunToolName)
	if _, err := getTool.Call(ctx, []byte(`{"id":"`+run.ID+`"}`)); err != nil {
		t.Fatalf("get_task_run: %v", err)
	}
	mu.Lock()
	if len(dismissed) != 1 || dismissed[0] != run.ID {
		t.Fatalf("dismissed = %v, want [%s]", dismissed, run.ID)
	}
}

func TestTrackerSyncSkippedAndTimeoutUpgradesToWatched(t *testing.T) {
	ctrl := newTrackerStubController()
	var mu sync.Mutex
	var completed []CompletionEvent
	var dismissed []string

	mgr, err := NewWithController(ctrl, "Worker", nil, WithCallbacks(Callbacks{
		OnCompleted: func(ev CompletionEvent) {
			mu.Lock()
			completed = append(completed, ev)
			mu.Unlock()
		},
		OnDismiss: func(_, _, runID string) {
			mu.Lock()
			dismissed = append(dismissed, runID)
			mu.Unlock()
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctrl.obs = mgr.Observer()
	ctx, _ := testInvocationContext("app", "u1", "s1")
	spawnTool := findManagerTool(t, mgr, StartTaskRunToolName)

	// 1. 正常 sync 完成：不进 watchMap，不回调 OnCompleted
	go func() {
		time.Sleep(25 * time.Millisecond)
		ctrl.mu.Lock()
		var id string
		for k := range ctrl.runs {
			id = k
		}
		ctrl.mu.Unlock()
		if id != "" {
			ctrl.finish(id, taskrun.StatusCompleted, "sync output", "")
		}
	}()
	if _, err := spawnTool.Call(ctx, []byte(`{"task":"quick sync","mode":"sync","wait_timeout_seconds":2}`)); err != nil {
		t.Fatalf("sync spawn failed: %v", err)
	}
	mu.Lock()
	if len(completed) != 0 {
		t.Fatalf("normal sync must not emit OnCompleted, got %+v", completed)
	}
	mu.Unlock()

	// 2. sync 等待超时退化后台：让 wait_timeout_seconds=1 真实触发 DeadlineExceeded，随后完成时主动唤醒
	raw, err := spawnTool.Call(ctx, []byte(`{"task":"slow sync","mode":"sync","wait_timeout_seconds":1}`))
	if err != nil {
		t.Fatalf("timeout sync spawn should fall back to Get, got err: %v", err)
	}
	timedOutRun := raw.(*taskrun.Run)
	ctrl.finish(timedOutRun.ID, taskrun.StatusFailed, "", "timeout   downstream")

	mu.Lock()
	defer mu.Unlock()
	if len(completed) != 1 || completed[0].RunID != timedOutRun.ID || completed[0].Status != "failed" || !strings.Contains(completed[0].Error, "timeout downstream") {
		t.Fatalf("timed-out sync should wake on finish: %+v", completed)
	}
	_ = dismissed
}

func TestTrackerWaitSuppressionCancelAndClose(t *testing.T) {
	ctrl := newTrackerStubController()
	var mu sync.Mutex
	var completed []CompletionEvent
	var dismissed []string

	mgr, err := NewWithController(ctrl, "Worker", nil, WithCallbacks(Callbacks{
		OnCompleted: func(ev CompletionEvent) {
			mu.Lock()
			completed = append(completed, ev)
			mu.Unlock()
		},
		OnDismiss: func(_, _, runID string) {
			mu.Lock()
			dismissed = append(dismissed, runID)
			mu.Unlock()
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctrl.obs = mgr.Observer()
	ctx, _ := testInvocationContext("app", "u1", "s1")
	spawnTool := findManagerTool(t, mgr, StartTaskRunToolName)
	waitTool := findManagerTool(t, mgr, WaitTaskRunToolName)
	cancelTool := findManagerTool(t, mgr, CancelTaskRunToolName)

	// 1. Wait 正在阻塞时 Worker 完成：先触发 Observer，但不得重复唤醒
	raw1, _ := spawnTool.Call(ctx, []byte(`{"task":"waited async"}`))
	r1 := raw1.(taskrun.Run)
	go func() {
		time.Sleep(30 * time.Millisecond)
		ctrl.finish(r1.ID, taskrun.StatusCompleted, "done", "")
	}()
	args1, _ := json.Marshal(map[string]any{"id": r1.ID, "timeout_seconds": 2})
	if _, err := waitTool.Call(ctx, args1); err != nil {
		t.Fatalf("wait_task_run: %v", err)
	}
	mu.Lock()
	if len(completed) != 0 {
		t.Fatalf("waited async run must not emit duplicate OnCompleted: %+v", completed)
	}
	mu.Unlock()

	// 2. Cancel 的 run 不得触发 OnCompleted，但必须触发 OnDismiss
	raw2, _ := spawnTool.Call(ctx, []byte(`{"task":"cancel me"}`))
	r2 := raw2.(taskrun.Run)
	if _, err := cancelTool.Call(ctx, []byte(`{"id":"`+r2.ID+`"}`)); err != nil {
		t.Fatalf("cancel_task_run: %v", err)
	}
	mu.Lock()
	if len(completed) != 0 {
		t.Fatalf("canceled run must not emit OnCompleted: %+v", completed)
	}
	foundDismiss := false
	for _, id := range dismissed {
		if id == r2.ID {
			foundDismiss = true
		}
	}
	mu.Unlock()
	if !foundDismiss {
		t.Fatalf("expected cancel to dismiss %s, got %v", r2.ID, dismissed)
	}

	// 3. Manager.Close() 之后（模拟 exiting Worker），不得再发出 OnCompleted
	raw3, _ := spawnTool.Call(ctx, []byte(`{"task":"closing race"}`))
	r3 := raw3.(taskrun.Run)
	_ = mgr.Close()
	ctrl.finish(r3.ID, taskrun.StatusCompleted, "late", "")
	mu.Lock()
	defer mu.Unlock()
	if len(completed) != 0 {
		t.Fatalf("completed after Close must be suppressed: %+v", completed)
	}
}
