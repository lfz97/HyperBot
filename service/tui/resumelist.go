package tui

import (
	"path/filepath"
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	resumeBoxWidth  = 90
	resumeBoxHeight = 18

	resumeMinTextW = 20

	currentSuffix = "  · current"
	timeColMinGap = 2
)

// resumeList 管理 /resume 会话恢复弹框状态与列表渲染。
type resumeList struct {
	items         []wireResumeItem
	allWorkspaces bool
	index         int
	visible       bool
	busy          bool // 切换中：忽略按键与重复提交
	vp            viewport.Model
}

func newResumeList() *resumeList { return &resumeList{vp: NewPrettyViewport(0, 1)} }

func (r *resumeList) isVisible() bool { return r.visible }

// resumeKeyHandler 模态处理 /resume 弹框的选择、确认与取消按键。
func (t *TUI) resumeKeyHandler(m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := m.String()

	// busy 表示异步会话切换正在执行（sessionCheckedOutMsg 到达才结束）。
	// 此窗口内忽略除退出外的所有按键：尤其 esc 不能关掉弹框，否则用户会
	// 回到主输入框提交新一轮 run，与会话切换并发改写 SessionId/records。
	if t.resume.busy {
		if input == "ctrl+c" {
			return t, tea.Quit
		}
		return t, nil
	}

	switch input {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		t.resume.visible = false
		return t, nil
	case "down":
		t.resume.moveDown()
		return t, nil
	case "up":
		t.resume.moveUp()
		return t, nil
	case "tab":
		t.resume.busy = true
		return t, t.loadResumeItemsCmd(!t.resume.allWorkspaces, true)
	case "enter":
		if id, ok := t.resume.selectedID(); ok {
			t.resume.busy = true
			cur := t.currentTarget()
			return t, t.checkoutSessionCmd(sessionTarget{agentID: cur.agentID, userID: cur.userID, sessionID: id})
		}
		return t, nil
	}
	return t, nil
}

// setItems 替换候选列表、记录工作目录范围并将选中索引归零。
func (r *resumeList) setItems(items []wireResumeItem, allWorkspaces bool) {
	r.items = append([]wireResumeItem(nil), items...)
	r.allWorkspaces = allWorkspaces
	r.index = 0
}

func (r *resumeList) moveUp() {
	if len(r.items) == 0 {
		return
	}
	r.index = (r.index - 1 + len(r.items)) % len(r.items)
}

func (r *resumeList) moveDown() {
	if len(r.items) == 0 {
		return
	}
	r.index = (r.index + 1) % len(r.items)
}

// selectedID 返回当前选中会话 ID。
func (r *resumeList) selectedID() (string, bool) {
	if r.index < 0 || r.index >= len(r.items) {
		return "", false
	}
	return r.items[r.index].ID, true
}

// View 渲染随选中项滚动的会话恢复列表。
func (r *resumeList) View(termWidth, termHeight int) string {
	boxW := min(resumeBoxWidth, termWidth)
	boxH := min(resumeBoxHeight, termHeight)
	st := overlayBoxStyle.Width(boxW).Height(boxH)
	textW := boxW - st.GetHorizontalFrameSize()
	textW = max(textW, resumeMinTextW)
	textH := boxH - st.GetVerticalFrameSize()

	scope := "[this workspace]"
	if r.allWorkspaces {
		scope = "[all workspaces]"
	}
	title := "Resume Session " + scope + "  (↑/↓ select · tab scope · enter restore · esc cancel)"

	contentH := max(1, len(r.items)) + titleHeight
	vpH := min(contentH, textH)
	r.vp.SetWidth(textW)
	r.vp.SetHeight(vpH)
	r.vp.SetContent(title + strings.Repeat("\n", titleHeight) + r.renderItems(textW))
	r.vp.EnsureVisible(r.index+titleHeight, 0, 0)
	return r.vp.View()
}

// renderItems 格式化并高亮会话恢复列表条目。
func (r *resumeList) renderItems(textW int) string {
	if len(r.items) == 0 {
		if r.allWorkspaces {
			return "  (no previous sessions · press tab for this workspace)\n"
		}
		return "  (no sessions in this workspace · press tab for all workspaces)\n"
	}
	var b strings.Builder
	for i, it := range r.items {
		meta := it.UpdatedAt
		// 跨 workspace 列表（/resume all）时标出所属目录，便于区分同名项目历史
		if r.allWorkspaces && it.Workspace != "" {
			meta += " · " + filepath.Base(it.Workspace)
		}
		if it.Current {
			meta += currentSuffix
		}
		prefix := "  "
		if i == r.index {
			prefix = "▶ "
		}
		maxTitle := textW - lipgloss.Width(prefix) - lipgloss.Width(meta) - timeColMinGap
		maxTitle = max(maxTitle, 10)
		title, usedW := truncateByWidth(it.Title, maxTitle)
		gap := max(1, maxTitle-usedW)
		line := title + strings.Repeat(" ", gap) + meta
		if i == r.index {
			// Render 后再拼换行，避免样式污染行尾。
			line = prefix + lipgloss.NewStyle().Foreground(lipgloss.Color("62")).Bold(true).Render(line)
		} else {
			line = prefix + line
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

// truncateByWidth 按终端显示列宽截断文本并补充省略号，返回截断后文本与列宽。
func truncateByWidth(s string, maxW int) (string, int) {
	w := 0
	for i, r := range s {
		rw := lipgloss.Width(string(r))
		if w+rw > maxW-1 {
			return s[:i] + "…", w + 1
		}
		w += rw
	}
	return s, w
}
