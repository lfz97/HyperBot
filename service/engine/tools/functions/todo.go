package functionTools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/resultformat"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

// TodoWriteToolName 是框架内置 todo_write 工具的注册名，供引擎回调识别。
const TodoWriteToolName = "todo_write"

// todoWriteToolName 保留包内旧名，避免既有引用无谓改名。
const todoWriteToolName = TodoWriteToolName

// GetTodoTools 返回经精简格式化包装的 todo_write 任务清单工具（按 invocation branch 隔离）。
func GetTodoTools() []tool.Tool {
	return []tool.Tool{todoTool{Tool: todo.New(todo.WithClearOnAllDone(false))}}
}

// todoTool 包装内置 todo_write 工具，精简返回值以避免与状态栏重复占用上下文。
type todoTool struct {
	*todo.Tool
}

// ResultFormatter 仅保留 message 字段的 JSON 输出（框架通过鸭子接口发现，供 TUI 按字段渲染）。
func (t todoTool) ResultFormatter() resultformat.Formatter {
	return resultformat.FormatterFunc[todo.Output](
		func(_ context.Context, out todo.Output) (string, error) {
			b, err := json.Marshal(struct {
				Message string `json:"message"`
			}{Message: out.Message})
			if err != nil {
				return "", fmt.Errorf("todo_write: format result: %w", err)
			}
			return string(b), nil
		},
	)
}

func GetTodoToolPrompt() string {
	return todo.DefaultToolPrompt
}

const todoStatusBarMaxPending = 8

// TodoStatusBar 从当前 invocation 会话读取并渲染 todo 紧凑状态摘要，无任务时返回空串。
func TodoStatusBar(ctx context.Context) string {
	inv, ok := agent.InvocationFromContext(ctx)
	if !ok || inv == nil || inv.Session == nil {
		return ""
	}
	items, err := todo.GetTodos(inv.Session, inv.Branch)
	if err != nil || len(items) == 0 {
		return ""
	}
	return renderTodoStatusBar(items)
}

// renderTodoStatusBar 将 todo 条目列表渲染为多行紧凑摘要（供状态栏注入使用）。
func renderTodoStatusBar(items []todo.Item) string {
	var inProgressText string
	var pendingTexts []string
	pending, completed := 0, 0
	for _, it := range items {
		switch it.Status {
		case todo.StatusInProgress:
			inProgressText = strings.TrimSpace(it.ActiveForm)
		case todo.StatusPending:
			pending++
			if len(pendingTexts) < todoStatusBarMaxPending {
				pendingTexts = append(pendingTexts, strings.TrimSpace(it.Content))
			}
		case todo.StatusCompleted:
			completed++
		}
	}

	lines := []string{"[TODO]"}
	if inProgressText != "" {
		lines = append(lines, "◐ "+inProgressText)
	}
	for _, text := range pendingTexts {
		lines = append(lines, "☐ "+text)
	}
	var counts []string
	if hidden := pending - len(pendingTexts); hidden > 0 {
		counts = append(counts, fmt.Sprintf("%d more", hidden))
	}
	if completed > 0 {
		counts = append(counts, fmt.Sprintf("%d done", completed))
	}
	if len(counts) > 0 {
		lines = append(lines, "("+strings.Join(counts, " · ")+")")
	}
	if len(lines) == 1 {
		return ""
	}
	return strings.Join(lines, "\n")
}
