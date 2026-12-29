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

func TestMainCallbacksAllowFinalResponseWhileWorkerRunning(t *testing.T) {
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
				Message: model.NewAssistantMessage("delegated to background worker"),
			}},
		},
	})
	if err != nil {
		t.Fatalf("RunAfterModel: %v", err)
	}
	if afterRes != nil && afterRes.CustomResponse != nil {
		t.Fatalf("AfterModel must not block final response after guard removal, got %+v", afterRes.CustomResponse)
	}

	req := &model.Request{Messages: []model.Message{model.NewUserMessage("solve challenge")}}
	start := time.Now()
	if _, err := cbs.RunBeforeModel(ctx, &model.BeforeModelArgs{Request: req}); err != nil {
		t.Fatalf("RunBeforeModel: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("BeforeModel blocked unexpectedly (%v)", elapsed)
	}
	if len(req.Messages) != 2 {
		t.Fatalf("request messages=%d, want 2 (user + status system)", len(req.Messages))
	}
	if req.Messages[1].Role != model.RoleSystem || !strings.Contains(req.Messages[1].Content, "running=1") || !strings.Contains(req.Messages[1].Content, "run-worker-1") {
		t.Fatalf("status message=%+v, want [IN-FLIGHT] running=1 with full run id", req.Messages[1])
	}
	if len(sink.snapshotDiscards()) != 0 || len(sink.snapshotNotices()) != 0 {
		t.Fatalf("unexpected discards/notices: discards=%+v notices=%+v", sink.snapshotDiscards(), sink.snapshotNotices())
	}
}

func TestMainPromptGuidesProactiveWakeupAndGetTaskRun(t *testing.T) {
	e := newAgentTopologyEngine(t)
	e.runtime.outputDir = "/tmp/hyperbot-test/output"
	e.runtime.buildSystemPrompt()
	sysPrompt := e.runtime.mainSystemPrompt
	for _, want := range []string{"[IN-FLIGHT]", "proactively notify", "get_task_run", "wait_task_run"} {
		if !strings.Contains(sysPrompt, want) {
			t.Fatalf("runtime_protocol.md missing %q", want)
		}
	}
	if strings.Contains(sysPrompt, "Never end the turn with a final answer") {
		t.Fatal("runtime_protocol.md must not instruct blocking until workers finish")
	}
}
