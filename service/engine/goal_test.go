package engine

import (
	"context"
	"errors"
	"testing"

	"HyperBot/service/engine/config"

	goalext "trpc.group/trpc-go/trpc-agent-go/agent/extension/goal"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func newGoalTestEngine(t *testing.T) *Engine {
	t.Helper()
	e := GetEngineService("HyperBot")
	e.runtime.config.replace(&config.Config{User: config.User{UserID: "user"}})
	e.runtime.agentRunner = &Agentrunner{}
	e.runtime.sessionService = inmemory.NewSessionService()
	t.Cleanup(func() {
		if e.runtime.sessionService != nil {
			_ = e.runtime.sessionService.Close()
		}
	})
	return e
}

func readGoal(t *testing.T, e *Engine, sessionID string) (*goalext.Goal, bool) {
	t.Helper()
	sess, err := e.runtime.sessionService.GetSession(context.Background(), session.Key{
		AppName:   e.runtime.agentName,
		UserID:    e.runtime.config.snapshot().User.UserID,
		SessionID: sessionID,
	})
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess == nil {
		return nil, false
	}
	g, ok, err := goalext.GetGoal(sess)
	if err != nil {
		t.Fatalf("GetGoal: %v", err)
	}
	return g, ok
}

func TestStartGoalWritesActiveGoal(t *testing.T) {
	e := newGoalTestEngine(t)

	if err := e.StartGoal(context.Background(), "session", "  investigate 10.0.0.1  "); err != nil {
		t.Fatalf("StartGoal: %v", err)
	}

	g, ok := readGoal(t, e, "session")
	if !ok {
		t.Fatal("goal state was not persisted")
	}
	if g.Objective != "investigate 10.0.0.1" {
		t.Errorf("objective=%q, want %q", g.Objective, "investigate 10.0.0.1")
	}
	if g.Status != goalext.GoalStatusActive {
		t.Errorf("status=%q, want active", g.Status)
	}
}

func TestStartGoalReplacesExistingGoal(t *testing.T) {
	e := newGoalTestEngine(t)

	if err := e.StartGoal(context.Background(), "session", "first"); err != nil {
		t.Fatalf("first StartGoal: %v", err)
	}
	if err := e.StartGoal(context.Background(), "session", "second"); err != nil {
		t.Fatalf("second StartGoal: %v", err)
	}

	g, ok := readGoal(t, e, "session")
	if !ok {
		t.Fatal("goal state missing after replace")
	}
	if g.Objective != "second" {
		t.Errorf("objective=%q, want second", g.Objective)
	}
}

func TestStartGoalRejectsEmptyObjectiveAndSessionID(t *testing.T) {
	e := newGoalTestEngine(t)

	if err := e.StartGoal(context.Background(), "session", "   "); err == nil {
		t.Fatal("empty objective must be rejected")
	}
	if _, ok := readGoal(t, e, "session"); ok {
		t.Fatal("empty objective must not create a goal")
	}
	if err := e.StartGoal(context.Background(), "   ", "investigate"); err == nil {
		t.Fatal("empty session id must be rejected")
	}
}

func TestStartGoalRequiresSessionService(t *testing.T) {
	e := GetEngineService("HyperBot")
	e.runtime.config.replace(&config.Config{User: config.User{UserID: "user"}})
	e.runtime.agentRunner = &Agentrunner{}

	if err := e.StartGoal(context.Background(), "session", "investigate"); !errors.Is(err, ErrEngineNotReady) {
		t.Fatalf("nil session service err = %v, want ErrEngineNotReady", err)
	}
}
