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
// temp:todos:<branch>；AfterTool 必须按 inv.Branch 从内存 session 读，
// 否则 TodoBar 永远为空。
func TestTodoSnapshotAfterToolUsesInvocationBranch(t *testing.T) {
	e := newGoalTestEngine(t)
	sess := session.NewSession(e.runtime.agentName, "user", "session")
	sess.SetState(todo.DefaultStateKeyPrefix+":"+e.runtime.agentName, mustJSON(t, todoTestItems(t, todo.StatusInProgress)))

	inv := agent.NewInvocation(
		agent.WithInvocationAgent(llmagent.New(e.runtime.agentName)),
		agent.WithInvocationSession(sess),
	)
	if inv.Branch != e.runtime.agentName {
		t.Fatalf("root invocation branch = %q, want agent name %q", inv.Branch, e.runtime.agentName)
	}
	ctx := agent.NewInvocationContext(context.Background(), inv)

	if _, err := e.runtime.todoSnapshotAfterTool(ctx, &tool.AfterToolArgs{
		ToolName: functionTools.TodoWriteToolName,
	}); err != nil {
		t.Fatalf("todoSnapshotAfterTool: %v", err)
	}

	var got []todo.Item
	if err := json.Unmarshal([]byte(e.TodoJSON()), &got); err != nil {
		t.Fatalf("TodoJSON must be valid JSON: %v", err)
	}
	if len(got) != 1 || got[0].Content != "task a" {
		t.Fatalf("TodoJSON = %+v, want one task from %s:%s", got, todo.DefaultStateKeyPrefix, e.runtime.agentName)
	}
}

// TestTodoSnapshotIgnoresFailedWrite 保证只有成功的 todo_write 才刷新快照，
// 失败调用不覆盖 UI 里已有的清单。
func TestTodoSnapshotIgnoresFailedWrite(t *testing.T) {
	e := newGoalTestEngine(t)
	e.view.storeTodoSnapshot(todoTestItems(t, todo.StatusInProgress))
	before := e.TodoJSON()

	sess := session.NewSession(e.runtime.agentName, "user", "session")
	sess.SetState(todo.DefaultStateKeyPrefix+":"+e.runtime.agentName, mustJSON(t, todoTestItems(t, todo.StatusCompleted)))
	inv := agent.NewInvocation(
		agent.WithInvocationAgent(llmagent.New(e.runtime.agentName)),
		agent.WithInvocationSession(sess),
	)
	ctx := agent.NewInvocationContext(context.Background(), inv)

	if _, err := e.runtime.todoSnapshotAfterTool(ctx, &tool.AfterToolArgs{
		ToolName: functionTools.TodoWriteToolName,
		Error:    context.DeadlineExceeded,
	}); err != nil {
		t.Fatalf("todoSnapshotAfterTool: %v", err)
	}
	if after := e.TodoJSON(); after != before {
		t.Fatalf("failed todo_write changed snapshot: before=%s after=%s", before, after)
	}
}

// TestTodoJSONHidesCompletedAfterSubmit 保留旧体验：全部完成时先显示完成态，
// 用户提交下一条输入后隐藏；新的 todo_write 会重新显示。
func TestTodoJSONHidesCompletedAfterSubmit(t *testing.T) {
	e := newGoalTestEngine(t)
	e.view.storeTodoSnapshot(todoTestItems(t, todo.StatusCompleted))

	var got []todo.Item
	if err := json.Unmarshal([]byte(e.TodoJSON()), &got); err != nil {
		t.Fatalf("TodoJSON must be valid JSON: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("completed list must be visible before next submit, got %+v", got)
	}

	e.view.requestTodoDismiss()
	if js := e.TodoJSON(); js != "[]" {
		t.Fatalf("completed list must be hidden after submit, got %s", js)
	}

	// 新一轮清单（即使内容相同）应重新可见。
	e.view.storeTodoSnapshot(todoTestItems(t, todo.StatusCompleted))
	if js := e.TodoJSON(); js == "[]" {
		t.Fatal("new todo_write must clear the dismissed snapshot")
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
