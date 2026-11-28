package callbacks

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	fwagent "trpc.group/trpc-go/trpc-agent-go/agent"
	goalext "trpc.group/trpc-go/trpc-agent-go/agent/extension/goal"
	"trpc.group/trpc-go/trpc-agent-go/session"
)

func TestInjectGoalStatusOnlyForActiveGoal(t *testing.T) {
	g, err := goalext.NewActiveGoal("investigate 10.0.0.1")
	if err != nil {
		t.Fatalf("NewActiveGoal: %v", err)
	}
	raw, err := json.Marshal(g)
	if err != nil {
		t.Fatalf("marshal goal: %v", err)
	}
	sess := &session.Session{}
	sess.SetState(goalext.DefaultStateKey, raw)
	inv := fwagent.NewInvocation(fwagent.WithInvocationSession(sess))
	ctx := fwagent.NewInvocationContext(context.Background(), inv)

	var status string
	injectGoalStatus(ctx, &status)
	if !strings.Contains(status, "[GOAL]") || !strings.Contains(status, "investigate 10.0.0.1") {
		t.Fatalf("active goal missing from status: %q", status)
	}

	g.Status = goalext.GoalStatusComplete
	raw, err = json.Marshal(g)
	if err != nil {
		t.Fatalf("marshal terminal goal: %v", err)
	}
	sess.SetState(goalext.DefaultStateKey, raw)
	status = ""
	injectGoalStatus(ctx, &status)
	if status != "" {
		t.Fatalf("terminal goal must not be injected: %q", status)
	}
}
