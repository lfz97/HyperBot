package engine

import (
	"context"
	"encoding/json"
	"testing"

	functionTools "HyperBot/service/engine/tools/functions"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

func todoTestItems(t *testing.T, status todo.Status) []todo.Item {
	t.Helper()
	return []todo.Item{{
		Content:    "task a",
		ActiveForm: "doing task a",
		Status:     status,
	}}
}

// TestTodoSnapshotAfterToolUsesInvocationBranch 锁定 todo 快照的读取契约：
// 根 invocation 的 Branch 等于 agent 名，todo_write 把清单写在
// temp:todos:<branch>；AfterTool 必须按 inv.Branch 从内存 session 读并推送至 sink。
func TestTodoSnapshotAfterToolUsesInvocationBranch(t *testing.T) {
	e := newGoalTestEngine(t)
	sink := &recordingSink{}
	e.SetSink(sink)

	sess := session.NewSession(e.runtime.agentID, "user", "session")
	sess.SetState(todo.DefaultStateKeyPrefix+":"+e.runtime.agentID, mustJSON(t, todoTestItems(t, todo.StatusInProgress)))

	inv := agent.NewInvocation(
		agent.WithInvocationAgent(llmagent.New(e.runtime.agentID)),
		agent.WithInvocationSession(sess),
	)
	if inv.Branch != e.runtime.agentID {
		t.Fatalf("root invocation branch = %q, want agent name %q", inv.Branch, e.runtime.agentID)
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	if _, err := e.runtime.todoSnapshotAfterTool(ctx, &tool.AfterToolArgs{
		ToolName: functionTools.TodoWriteToolName,
	}); err != nil {
		t.Fatalf("todoSnapshotAfterTool: %v", err)
	}

	todos := sink.snapshotTodos()
	if len(todos) != 1 || todos[0].scope.SessionID != "session" || todos[0].scope.UserID != "user" {
		t.Fatalf("sink todos = %+v, want 1 snapshot for (user, session)", todos)
	}
	if len(todos[0].items) != 1 || todos[0].items[0].Content != "task a" {
		t.Fatalf("items = %+v, want one task from %s:%s", todos[0].items, todo.DefaultStateKeyPrefix, e.runtime.agentID)
	}
}

// TestTodoSnapshotIgnoresFailedWrite 保证只有成功的 todo_write 才推送快照，
// 失败调用不通知 sink 覆盖已有清单。
func TestTodoSnapshotIgnoresFailedWrite(t *testing.T) {
	e := newGoalTestEngine(t)
	sink := &recordingSink{}
	e.SetSink(sink)

	sess := session.NewSession(e.runtime.agentID, "user", "session")
	sess.SetState(todo.DefaultStateKeyPrefix+":"+e.runtime.agentID, mustJSON(t, todoTestItems(t, todo.StatusCompleted)))
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(llmagent.New(e.runtime.agentID)),
		agent.WithInvocationSession(sess),
	)
	ctx := agent.NewInvocationContext(context.Background(), inv)

	if _, err := e.runtime.todoSnapshotAfterTool(ctx, &tool.AfterToolArgs{
		ToolName: functionTools.TodoWriteToolName,
		Error:    context.DeadlineExceeded,
	}); err != nil {
		t.Fatalf("todoSnapshotAfterTool: %v", err)
	}
	if todos := sink.snapshotTodos(); len(todos) != 0 {
		t.Fatalf("failed todo_write must not emit snapshot, got %+v", todos)
	}
}

// TestTodoWriteKeepsCompletedList 确保“全部完成”的清单不会被框架立刻清空，
// 否则 UI 的完成态与“下一条输入再隐藏”逻辑永远不可达。
func TestTodoWriteKeepsCompletedList(t *testing.T) {
	sess := session.NewSession("HyperBot", "user", "session")
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(llmagent.New("HyperBot")),
		agent.WithInvocationSession(sess),
	)
	ctx := agent.NewInvocationContext(context.Background(), inv)

	args, err := json.Marshal(map[string]any{
		"todos": []map[string]string{{
			"content":    "task a",
			"activeForm": "doing task a",
			"status":     "completed",
		}},
	})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}

	td := functionTools.GetTodoTools()[0]
	callable, ok := td.(tool.CallableTool)
	if !ok {
		t.Fatalf("todo tool %T is not callable", td)
	}
	if _, err := callable.Call(ctx, args); err != nil {
		t.Fatalf("todo_write: %v", err)
	}

	items, err := todo.GetTodos(sess, inv.Branch)
	if err != nil {
		t.Fatalf("GetTodos: %v", err)
	}
	if len(items) != 1 || items[0].Status != todo.StatusCompleted {
		t.Fatalf("completed list must be kept for UI, got %+v", items)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}
