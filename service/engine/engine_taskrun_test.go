package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"HyperBot/service/engine/config"
	engtaskrun "HyperBot/service/engine/taskrun"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

type stubTaskRunController struct {
	mu     sync.Mutex
	runs   map[string]*taskrun.Run
	waitCh map[string]chan struct{}
}

func newStubTaskRunController() *stubTaskRunController {
	return &stubTaskRunController{
		runs:   make(map[string]*taskrun.Run),
		waitCh: make(map[string]chan struct{}),
	}
}

func (s *stubTaskRunController) addRun(r taskrun.Run) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := r
	s.runs[r.ID] = &cp
	if _, ok := s.waitCh[r.ID]; !ok {
		s.waitCh[r.ID] = make(chan struct{})
	}
}

func (s *stubTaskRunController) finishRun(id string, status taskrun.Status, summary string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[id]
	if r == nil {
		return
	}
	now := time.Now()
	r.Status = status
	r.Summary = summary
	r.FinishedAt = &now
	r.UpdatedAt = now
	if ch := s.waitCh[id]; ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
}

func (s *stubTaskRunController) Spawn(context.Context, taskrun.SpawnRequest) (taskrun.Run, error) {
	return taskrun.Run{}, errors.New("not implemented")
}

func (s *stubTaskRunController) List(_ context.Context, filter taskrun.ListFilter) ([]taskrun.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []taskrun.Run
	for _, r := range s.runs {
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

func (s *stubTaskRunController) Get(_ context.Context, runID string) (*taskrun.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[runID]
	if r == nil {
		return nil, taskrun.ErrRunNotFound
	}
	cp := *r
	return &cp, nil
}

func (s *stubTaskRunController) Cancel(_ context.Context, runID string) (*taskrun.Run, bool, error) {
	s.finishRun(runID, taskrun.StatusCanceled, "canceled")
	r, err := s.Get(context.Background(), runID)
	return r, err == nil, err
}

func (s *stubTaskRunController) Wait(ctx context.Context, runID string) (*taskrun.Run, error) {
	s.mu.Lock()
	r := s.runs[runID]
	ch := s.waitCh[runID]
	var snapshot taskrun.Run
	if r != nil {
		snapshot = *r
	}
	s.mu.Unlock()
	if r == nil {
		return nil, taskrun.ErrRunNotFound
	}
	if snapshot.Status.IsTerminal() {
		return &snapshot, nil
	}
	select {
	case <-ch:
		return s.Get(ctx, runID)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestMainCallbacksGuardWaitNudgeAndDeltaCleanup(t *testing.T) {
	e := New()
	sink := &recordingSink{}
	e.SetSink(sink)
	e.runtime.config.Store(&config.Config{Model: config.Model{
		APIType:       "openai",
		Model:         "test-model",
		MaxTokens:     1024,
		ContextWindow: 8192,
	}})
	ctrl := newStubTaskRunController()
	now := time.Now()
	ctrl.addRun(taskrun.Run{
		ID:              "run-worker-1",
		OwnerUserID:     "u1",
		ParentSessionID: "s1",
		AgentName:       "worker",
		Status:          taskrun.StatusRunning,
		CreatedAt:       now,
		StartedAt:       &now,
	})
	tasks, err := engtaskrun.NewWithController(ctrl, workerAgentName, nil)
	if err != nil {
		t.Fatalf("NewWithController: %v", err)
	}
	e.runtime.tasks = tasks

	sess := session.NewSession("HyperBot", "u1", "s1")
	inv := agent.NewInvocation(agent.WithInvocationSession(sess))
	ctx := agent.NewInvocationContext(context.Background(), inv)

	cbs := e.runtime.mainModelCallbacksWith(e.runtime.config.Load().Model, newTokenCounter(e.runtime.config.Load().Model.Model))
	afterRes, err := cbs.RunAfterModel(ctx, &model.AfterModelArgs{
		Response: &model.Response{
			Done: true,
			Choices: []model.Choice{{
				Message: model.NewAssistantMessage("giving up now"),
			}},
		},
	})
	if err != nil {
		t.Fatalf("RunAfterModel: %v", err)
	}
	if afterRes == nil || afterRes.CustomResponse == nil {
		t.Fatal("AfterModel must intercept premature final response while Worker is running")
	}
	if afterRes.CustomResponse.Done || len(afterRes.CustomResponse.Choices) != 0 {
		t.Fatalf("blocked response=%+v, want Done=false and empty Choices", afterRes.CustomResponse)
	}

	discards := sink.snapshotDiscards()
	if len(discards) != 1 || discards[0].SessionID != "s1" || discards[0].UserID != "u1" {
		t.Fatalf("discards = %+v, want [{u1 s1}]", discards)
	}
	notices := sink.snapshotNotices()
	if len(notices) != 1 || notices[0].scope.SessionID != "s1" || notices[0].scope.UserID != "u1" {
		t.Fatalf("notices = %+v, want 1 notice for (u1, s1)", notices)
	}
	if n := notices[0].notice; n.Kind != NoticeWarning || n.Source != NoticeSourceTaskRun || n.Code != "taskrun_waiting" {
		t.Fatalf("notice=%+v, want warning source=%q code=taskrun_waiting", n, NoticeSourceTaskRun)
	}

	go func() {
		time.Sleep(30 * time.Millisecond)
		ctrl.finishRun("run-worker-1", taskrun.StatusCompleted, "found flag{ok}")
	}()

	req := &model.Request{Messages: []model.Message{model.NewUserMessage("solve challenge")}}
	start := time.Now()
	if _, err := cbs.RunBeforeModel(ctx, &model.BeforeModelArgs{Request: req}); err != nil {
		t.Fatalf("RunBeforeModel: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
		t.Fatalf("BeforeModel returned too early (%v), did not wait for Worker", elapsed)
	}

	notices = sink.snapshotNotices()
	if len(notices) != 2 || notices[1].scope.SessionID != "s1" || notices[1].scope.UserID != "u1" {
		t.Fatalf("notices after BeforeModelWait = %+v, want 2 notices", notices)
	}
	if clr := notices[1].notice; clr.Kind != NoticeNone || clr.Source != NoticeSourceTaskRun {
		t.Fatalf("clear notice = %+v, want Kind=none Source=%q", clr, NoticeSourceTaskRun)
	}

	if len(req.Messages) != 3 {
		t.Fatalf("request messages=%d, want 3 (user + status system + nudge)", len(req.Messages))
	}
	if req.Messages[1].Role != model.RoleSystem || !strings.Contains(req.Messages[1].Content, "finished=1") || !strings.Contains(req.Messages[1].Content, "run-worker-1") {
		t.Fatalf("status message=%+v, want refreshed [IN-FLIGHT] finished=1 with full run id", req.Messages[1])
	}
	if req.Messages[2].Role != model.RoleUser || !strings.Contains(req.Messages[2].Content, "[TASKRUN]") || !strings.Contains(req.Messages[2].Content, "run-worker-1") || !strings.Contains(req.Messages[2].Content, "found flag{ok}") {
		t.Fatalf("nudge message=%+v, want [TASKRUN] completion summary with full run id", req.Messages[2])
	}
}

func TestMainPromptGuidesWaitOnActiveFlight(t *testing.T) {
	e := newAgentTopologyEngine(t)
	e.runtime.outputDir = "/tmp/hyperbot-test/output"
	e.runtime.buildSystemPrompt()
	sysPrompt := e.runtime.mainSystemPrompt
	if !strings.Contains(sysPrompt, "[IN-FLIGHT]") || !strings.Contains(sysPrompt, "wait_task_run") {
		t.Fatal("runtime_protocol.md must guide waiting on active [IN-FLIGHT] runs")
	}
}
