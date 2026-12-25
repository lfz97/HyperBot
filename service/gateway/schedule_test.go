package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"HyperBot/service/api"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type stubScheduleService struct {
	mu        sync.Mutex
	jobs      map[string]api.ScheduleJob
	seq       int
	lastPatch api.SchedulePatch
}

func newStubScheduleService() *stubScheduleService {
	return &stubScheduleService{jobs: make(map[string]api.ScheduleJob)}
}

func (s *stubScheduleService) List(agentID string) []api.ScheduleJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]api.ScheduleJob, 0, len(s.jobs))
	for _, j := range s.jobs {
		if j.AgentID == agentID {
			out = append(out, j)
		}
	}
	return out
}

func (s *stubScheduleService) Upsert(patch api.SchedulePatch) (api.ScheduleJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastPatch = patch

	id := strings.TrimSpace(patch.ID)
	if id == "" {
		s.seq++
		id = fmt.Sprintf("sch_%d", s.seq)
		job := api.ScheduleJob{
			ID:        id,
			AgentID:   patch.AgentID,
			TargetKey: patch.TargetKey,
			Enabled:   true,
		}
		applyStubPatch(&job, patch)
		s.jobs[id] = job
		return job, nil
	}

	job, ok := s.jobs[id]
	if !ok || job.AgentID != patch.AgentID {
		return api.ScheduleJob{}, fmt.Errorf("schedule %q not found", id)
	}
	applyStubPatch(&job, patch)
	s.jobs[id] = job
	return job, nil
}

func applyStubPatch(job *api.ScheduleJob, patch api.SchedulePatch) {
	if patch.Name != nil {
		job.Name = *patch.Name
	}
	if patch.Cron != nil {
		job.Cron = *patch.Cron
	}
	if patch.Timezone != nil {
		job.Timezone = *patch.Timezone
	}
	if patch.Command != nil {
		job.Command = *patch.Command
	}
	if patch.Prompt != nil {
		job.Prompt = *patch.Prompt
	}
	if patch.Enabled != nil {
		job.Enabled = *patch.Enabled
	}
	if patch.TimeoutSec != nil {
		job.TimeoutSec = *patch.TimeoutSec
	}
	if patch.CooldownSec != nil {
		job.CooldownSec = *patch.CooldownSec
	}
}

func (s *stubScheduleService) Delete(agentID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok || job.AgentID != agentID {
		return fmt.Errorf("schedule %q not found", id)
	}
	delete(s.jobs, id)
	return nil
}

func findEngineTool(tools []tool.Tool, name string) tool.CallableTool {
	for _, tl := range tools {
		if decl := tl.Declaration(); decl != nil && decl.Name == name {
			if c, ok := tl.(tool.CallableTool); ok {
				return c
			}
		}
	}
	return nil
}

func TestScheduleToolsAbsentWithoutService(t *testing.T) {
	cfg := newTestGatewayConfig()
	engines := map[string]*fakeEngine{"main": newFakeEngine()}
	gw, seenOpts := newHostToolGateway(t, cfg, engines)

	if _, err := gw.ensureAgent(context.Background(), "main"); err != nil {
		t.Fatalf("ensureAgent: %v", err)
	}
	opts, ok := seenOpts["main"]
	if !ok {
		t.Fatal("expected main engine to be constructed")
	}
	for _, name := range []string{api.ScheduleUpsertToolName, api.ScheduleListToolName, api.ScheduleDeleteToolName} {
		if tl := findEngineTool(opts.HostTools, name); tl != nil {
			t.Errorf("tool %q must not be injected when ScheduleService is nil", name)
		}
	}
}

func TestScheduleToolsWiringAndRoundTrip(t *testing.T) {
	cfg := newTestGatewayConfig()
	store, _ := newTestConfigStore(t, cfg)
	sched := newStubScheduleService()

	seenOpts := make(map[string]EngineOptions)
	gw := New(Options{
		Store:    store,
		Schedule: sched,
		EngineFactory: func(agentID string, opts EngineOptions) Engine {
			seenOpts[agentID] = opts
			return newFakeEngine()
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if _, err := gw.ensureAgent(context.Background(), "main"); err != nil {
		t.Fatalf("ensureAgent: %v", err)
	}

	tools := seenOpts["main"].HostTools
	upsertTool := findEngineTool(tools, api.ScheduleUpsertToolName)
	listTool := findEngineTool(tools, api.ScheduleListToolName)
	deleteTool := findEngineTool(tools, api.ScheduleDeleteToolName)
	if upsertTool == nil || listTool == nil || deleteTool == nil {
		t.Fatalf("expected all 3 schedule tools injected, got upsert=%v list=%v delete=%v",
			upsertTool != nil, listTool != nil, deleteTool != nil)
	}

	// Creating without invocation context must fail so TargetKey is never fabricated.
	if _, err := upsertTool.Call(context.Background(), []byte(`{"name":"check","cron":"*/5 * * * *","prompt":"ping"}`)); err == nil {
		t.Fatal("schedule_upsert create without invocation context must error")
	}

	inv := agent.NewInvocation(
		agent.WithInvocationSession(&session.Session{UserID: "im:qq:u1", ID: "im:qq:peer1"}),
	)
	invCtx := agent.NewInvocationContext(context.Background(), inv)

	createArgs := `{"name":"disk-check","cron":"*/5 * * * *","timezone":"UTC","command":"df -h","prompt":"inspect disk","timeout_sec":45,"cooldown_sec":120}`
	res, err := upsertTool.Call(invCtx, []byte(createArgs))
	if err != nil {
		t.Fatalf("schedule_upsert create: %v", err)
	}
	created, ok := res.(scheduleJobView)
	if !ok {
		t.Fatalf("unexpected create result type %T", res)
	}
	wantKey := scheduleTargetKeyView{AgentID: "main", UserID: "im:qq:u1", SessionID: "im:qq:peer1"}
	if created.TargetKey != wantKey {
		t.Fatalf("TargetKey = %+v, want %+v", created.TargetKey, wantKey)
	}
	if created.TimeoutSec != 45 || created.CooldownSec != 120 || created.Command != "df -h" || created.Prompt != "inspect disk" {
		t.Fatalf("unexpected created job: %+v", created)
	}
	createdJSON, _ := json.Marshal(created)
	for _, want := range []string{`"target_key"`, `"agent_id":"main"`, `"user_id":"im:qq:u1"`, `"session_id":"im:qq:peer1"`} {
		if !strings.Contains(string(createdJSON), want) {
			t.Fatalf("schedule_upsert JSON missing %s: %s", want, createdJSON)
		}
	}
	for _, forbid := range []string{`"agentId"`, `"userId"`, `"sessionId"`} {
		if strings.Contains(string(createdJSON), forbid) {
			t.Fatalf("schedule_upsert JSON leaked camelCase key %s: %s", forbid, createdJSON)
		}
	}

	// Partial update by ID must preserve existing TargetKey and work even without re-binding session context.
	updateArgs, _ := json.Marshal(map[string]any{
		"id":      created.ID,
		"enabled": false,
	})
	res, err = upsertTool.Call(context.Background(), updateArgs)
	if err != nil {
		t.Fatalf("schedule_upsert update: %v", err)
	}
	updated := res.(scheduleJobView)
	if updated.Enabled {
		t.Fatalf("expected enabled=false after update, got %+v", updated)
	}
	if updated.TargetKey != wantKey {
		t.Fatalf("TargetKey changed on update: got %+v, want %+v", updated.TargetKey, wantKey)
	}

	// List returns agent-scoped jobs.
	listRes, err := listTool.Call(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatalf("schedule_list: %v", err)
	}
	listed, ok := listRes.(scheduleListToolResult)
	if !ok {
		t.Fatalf("unexpected list result type %T", listRes)
	}
	if listed.AgentID != "main" || len(listed.Jobs) != 1 || listed.Jobs[0].ID != created.ID || listed.Jobs[0].TargetKey != wantKey {
		t.Fatalf("unexpected schedule_list result: %+v", listed)
	}
	listedJSON, _ := json.Marshal(listed)
	for _, forbid := range []string{`"agentId"`, `"userId"`, `"sessionId"`} {
		if strings.Contains(string(listedJSON), forbid) {
			t.Fatalf("schedule_list JSON leaked camelCase key %s: %s", forbid, listedJSON)
		}
	}

	// Delete removes the job and trims ID whitespace.
	delArgs, _ := json.Marshal(map[string]string{"id": "  " + created.ID + "  "})
	delRes, err := deleteTool.Call(context.Background(), delArgs)
	if err != nil {
		t.Fatalf("schedule_delete: %v", err)
	}
	delMap := delRes.(map[string]string)
	if delMap["status"] != "deleted" || delMap["id"] != created.ID {
		t.Fatalf("unexpected schedule_delete result: %+v", delMap)
	}

	listAfter, err := listTool.Call(context.Background(), []byte(`{}`))
	if err != nil {
		t.Fatalf("schedule_list after delete: %v", err)
	}
	if len(listAfter.(scheduleListToolResult).Jobs) != 0 {
		t.Fatalf("expected 0 jobs after delete, got %+v", listAfter)
	}
}

func TestSetScheduleServiceBeforeInitInjectsTools(t *testing.T) {
	cfg := newTestGatewayConfig()
	store, _ := newTestConfigStore(t, cfg)
	seenOpts := make(map[string]EngineOptions)
	gw := New(Options{
		Store: store,
		EngineFactory: func(agentID string, opts EngineOptions) Engine {
			seenOpts[agentID] = opts
			return newFakeEngine()
		},
	})
	t.Cleanup(gw.Close)
	gw.SetScheduleService(newStubScheduleService())
	if err := gw.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if _, err := gw.ensureAgent(context.Background(), "main"); err != nil {
		t.Fatalf("ensureAgent: %v", err)
	}
	if findEngineTool(seenOpts["main"].HostTools, api.ScheduleUpsertToolName) == nil {
		t.Fatal("expected schedule_upsert after SetScheduleService")
	}
}
