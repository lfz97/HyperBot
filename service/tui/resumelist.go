package tui

import (
	"path/filepath"
	"strings"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	resumeBoxWidth  = 90
	resumeBoxHeight = 18

	resumeMinTextW = 20

	currentSuffix = "  · current"
	runningSuffix = "  · running"
	timeColMinGap = 2
)

// resumeList 管理 /resume 会话恢复弹框状态与列表渲染。
type resumeList struct {
	items         []api.ResumeItem
	allWorkspaces bool
	visible       bool
	busy          bool // 切换中：忽略按键与重复提交
	scrollList
}

func newResumeList() *resumeList { return &resumeList{scrollList: newScrollList()} }

func (r *resumeList) isVisible() bool { return r.visible }

func (r *resumeList) isDismissible() bool { return true }

func (r *resumeList) boxSize() (int, int) { return resumeBoxWidth, resumeBoxHeight }

// handleKey 模态处理 /resume 弹框的选择、确认与取消按键。
func (r *resumeList) handleKey(t *TUI, m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := m.String()

	// busy 表示异步会话切换正在执行（sessionCheckedOutMsg 到达才结束）。
	// 此窗口内忽略除退出外的所有按键：尤其 esc 不能关掉弹框，否则用户会
	// 回到主输入框提交新一轮 run，与会话切换并发改写 SessionId/records。
	if r.busy {
		return busyModalKey(t, input)
	}

	switch input {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		r.visible = false
		return t, nil
	case "down":
		r.moveDown(len(r.items))
		return t, nil
	case "up":
		r.moveUp(len(r.items))
		return t, nil
	case "tab":
		r.busy = true
		return t, t.loadResumeItemsCmd(!r.allWorkspaces, true)
	case "enter":
		if id, ok := r.selectedID(); ok {
			r.busy = true
			cur := t.currentTarget()
			return t, t.checkoutSessionCmd(api.SessionKey{AgentID: cur.AgentID, UserID: cur.UserID, SessionID: id})
		}
		return t, nil
	}
	return t, nil
}

func (r *resumeList) handlePaste(t *TUI, _ tea.PasteMsg) (tea.Model, tea.Cmd) {
	return t, nil
}

// setItems 替换候选列表、记录工作目录范围并将选中索引归零。
func (r *resumeList) setItems(items []api.ResumeItem, allWorkspaces bool) {
	r.items = append([]api.ResumeItem(nil), items...)
	r.allWorkspaces = allWorkspaces
	r.index = 0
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
	textW, textH := modalTextBounds(resumeBoxWidth, resumeBoxHeight, resumeMinTextW, termWidth, termHeight)

	scope := "[this workspace]"
	if r.allWorkspaces {
		scope = "[all workspaces]"
	}
	title := "Resume Session " + scope + "  (↑/↓ select · tab scope · enter restore · esc cancel)"

	contentH := max(1, len(r.items)) + titleHeight
	content := title + strings.Repeat("\n", titleHeight) + r.renderItems(textW)
	return r.renderViewport(textW, textH, contentH, r.index+titleHeight, content)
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
		selected := i == r.index
		baseMeta := it.UpdatedAt
		// 跨 workspace 列表（/resume all）时标出所属目录，便于区分同名项目历史
		if r.allWorkspaces && it.Workspace != "" {
			baseMeta += " · " + filepath.Base(it.Workspace)
		}
		if it.Current {
			baseMeta += currentSuffix
		}
		plainMeta := baseMeta
		styledMeta := baseMeta
		if it.Running {
			plainMeta += runningSuffix
			if selected {
				styledMeta += runningSuffix
			} else {
				styledMeta += "  " + colorText(cSuccess, "· running")
			}
		}
		maxTitle := textW - modalRowPrefixW - lipgloss.Width(plainMeta) - timeColMinGap
		maxTitle = max(maxTitle, 10)
		title, usedW := truncateW(it.Title, maxTitle)
		gap := max(1, maxTitle-usedW)
		line := title + strings.Repeat(" ", gap) + styledMeta
		b.WriteString(renderSelectableRow(line, selected) + "\n")
	}
	return b.String()
}
