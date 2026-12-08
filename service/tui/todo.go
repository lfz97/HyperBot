package tui

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

const (
	todoWriteToolName = "todo_write"
	todoBarMaxVisible = 8 // 限制最多显示 8 条，避免长清单压缩消息视口
)

const (
	todoStatusPending    = "pending"
	todoStatusInProgress = "in_progress"
	todoStatusCompleted  = "completed"
)

type todoItem struct {
	Content    string `json:"content"`
	ActiveForm string `json:"activeForm"`
	Status     string `json:"status"`
}

// todoTracker 在全量扫描日志期间追踪当前有效待办清单。
type todoTracker struct {
	items []todoItem
}

func (tr *todoTracker) onSlash(text string) {
	if strings.TrimSpace(text) == "/new" {
		tr.items = nil
	}
}

// onUser 在用户提交新消息时清除已全部完成的旧清单。
func (tr *todoTracker) onUser() {
	if len(tr.items) > 0 && allTodosCompleted(tr.items) {
		tr.items = nil
	}
}

// onToolResult 在 todo_write 执行成功时更新当前清单。
func (tr *todoTracker) onToolResult(name, args, result string) {
	if name != todoWriteToolName {
		return
	}
	if !isTodoWriteSuccess(result) {
		return
	}
	items, ok := parseTodoWriteArgs(args)
	if !ok {
		return
	}
	if len(items) == 0 {
		tr.items = nil
		return
	}
	tr.items = items
}

func isTodoWriteSuccess(result string) bool {
	obj := resultObjectOf(result)
	if obj == nil {
		return false
	}
	if errVal, hasErr := obj["error"]; hasErr && errVal != nil {
		return false
	}
	msg, ok := obj["message"].(string)
	return ok && strings.TrimSpace(msg) != ""
}

// parseTodoWriteArgs 从参数 JSON 流中解码并返回最后一个合法待办清单。
func parseTodoWriteArgs(raw string) ([]todoItem, bool) {
	// stream 模式下增量与定稿参数可能被拼接成连续 JSON 对象，须循环解码取末尾合法项。
	dec := json.NewDecoder(strings.NewReader(raw))
	var latest []todoItem
	found := false
	for {
		var payload struct {
			Todos []todoItem `json:"todos"`
		}
		if err := dec.Decode(&payload); err != nil {
			if err == io.EOF {
				break
			}
			return nil, false
		}
		if payload.Todos == nil || !validTodoItems(payload.Todos) {
			return nil, false
		}
		latest = payload.Todos
		found = true
	}
	if !found {
		return nil, false
	}
	return latest, true
}

func validTodoItems(items []todoItem) bool {
	for _, it := range items {
		if strings.TrimSpace(it.Content) == "" {
			return false
		}
		switch it.Status {
		case todoStatusPending, todoStatusInProgress, todoStatusCompleted:
		default:
			return false
		}
	}
	return true
}

func allTodosCompleted(items []todoItem) bool {
	if len(items) == 0 {
		return false
	}
	for _, it := range items {
		if it.Status != todoStatusCompleted {
			return false
		}
	}
	return true
}

// renderTodoBar 将待办清单渲染为限高、限宽的多行样式文本。
func renderTodoBar(items []todoItem, w int) string {
	if len(items) == 0 {
		return ""
	}
	selected, hiddenPending, totalCompleted := selectTodoIndices(items)
	lines := []string{colorText(cFgMuted, clampTodoLine("[TODO]", w))}

	for i, it := range items {
		if !selected[i] {
			continue
		}
		switch it.Status {
		case todoStatusInProgress:
			label := compactLine(it.ActiveForm)
			if label == "" {
				label = compactLine(it.Content)
			}
			lines = append(lines, colorText(cInfo, clampTodoLine("◐ "+label, w)))
		case todoStatusPending:
			label := compactLine(it.Content)
			lines = append(lines, colorText(cFgBase, clampTodoLine("☐ "+label, w)))
		case todoStatusCompleted:
			lines = append(lines, formatCompletedTodo(it.Content, w))
		}
	}

	var counts []string
	if hiddenPending > 0 {
		counts = append(counts, fmt.Sprintf("%d more", hiddenPending))
	}
	if totalCompleted > 0 {
		counts = append(counts, fmt.Sprintf("%d done", totalCompleted))
	}
	if len(counts) > 0 {
		lines = append(lines, colorText(cFgMuted, clampTodoLine("("+strings.Join(counts, " · ")+")", w)))
	}
	if len(lines) == 1 {
		return ""
	}
	return strings.Join(lines, "\n")
}

// selectTodoIndices 在超出可见上限时优先保留进行中、近期完成及靠前待办项的索引掩码。
func selectTodoIndices(items []todoItem) (selected []bool, hiddenPending, totalCompleted int) {
	n := len(items)
	selected = make([]bool, n)
	var inProgressIdx, pendingIdx, completedIdx []int
	for i, it := range items {
		switch it.Status {
		case todoStatusInProgress:
			inProgressIdx = append(inProgressIdx, i)
		case todoStatusPending:
			pendingIdx = append(pendingIdx, i)
		case todoStatusCompleted:
			completedIdx = append(completedIdx, i)
		}
	}
	totalCompleted = len(completedIdx)

	if n <= todoBarMaxVisible {
		for i := range selected {
			selected[i] = true
		}
		return selected, 0, totalCompleted
	}

	rem := todoBarMaxVisible
	for _, idx := range inProgressIdx {
		if rem == 0 {
			break
		}
		selected[idx] = true
		rem--
	}

	completedQuota := 0
	if len(completedIdx) > 0 {
		if len(pendingIdx) == 0 && len(inProgressIdx) == 0 {
			completedQuota = min(len(completedIdx), rem)
		} else {
			minCompleted := min(len(completedIdx), min(2, rem))
			completedQuota = min(len(completedIdx), max(minCompleted, rem-len(pendingIdx)))
		}
	}
	pendingQuota := min(len(pendingIdx), rem-completedQuota)

	for i := len(completedIdx) - completedQuota; i < len(completedIdx); i++ {
		selected[completedIdx[i]] = true
	}
	for i := 0; i < pendingQuota; i++ {
		selected[pendingIdx[i]] = true
	}
	hiddenPending = len(pendingIdx) - pendingQuota
	return selected, hiddenPending, totalCompleted
}

func clampTodoLine(s string, w int) string {
	s = compactLine(s)
	if w > 0 {
		return ansi.Truncate(s, w, "…")
	}
	return s
}

func formatCompletedTodo(label string, w int) string {
	line := compactLine(label)
	if w > 0 {
		if w <= 2 {
			return strikeText(cFgMuted, ansi.Truncate("✓ "+line, w, "…"))
		}
		line = ansi.Truncate(line, w-2, "…")
	}
	return todoCompletedLine("✓ " + line)
}
