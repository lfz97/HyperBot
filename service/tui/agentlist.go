package tui

import (
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	agentBoxWidth  = 76
	agentBoxHeight = 16

	agentMinTextW = 20
	agentTitle    = "Switch Agent  (↑/↓ select · enter switch · esc cancel)"
)

// agentList 管理 /agent 选择弹框状态与列表渲染。
type agentList struct {
	items   []wireAgent
	index   int
	visible bool
	busy    bool // 切换中：忽略按键与重复提交
	vp      viewport.Model
}

func newAgentList() *agentList { return &agentList{vp: NewPrettyViewport(0, 1)} }

func (a *agentList) isVisible() bool { return a.visible }

// openAgentPicker 拉取最新 Agent 列表并打开选择浮层（裸 /agent）。
func (t *TUI) openAgentPicker() {
	if bs, ok := t.fetchBootstrap(); ok && len(bs.Agents) > 0 {
		t.agents = bs.Agents
	}
	if len(t.agents) == 0 {
		return
	}
	t.agentList.setItems(t.agents)
	t.agentList.visible = true
}

// switchAgentCmd 切到指定 Agent：沿用该 Agent 上次的会话游标，没有则开新会话。
// 目标 Agent 正在跑别的会话也不阻塞——切换只是本地换键。
func (t *TUI) switchAgentCmd(agentID string) tea.Cmd {
	agentID = strings.TrimSpace(agentID)
	cur := t.currentTarget()
	if agentID == "" || agentID == cur.agentID {
		return nil
	}
	return t.openSessionCmd(sessionTarget{
		agentID:   agentID,
		userID:    cur.userID,
		sessionID: t.sessionForAgent(agentID),
	})
}

// agentKeyHandler 模态处理 /agent 弹框的选择、确认与取消按键。
func (t *TUI) agentKeyHandler(m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := m.String()

	// busy 窗口内忽略除退出外的所有按键：esc 不能关弹框，否则用户回到主输入框
	// 提交新一轮 run，会与会话切换并发改写目标与 records。
	if t.agentList.busy {
		if input == "ctrl+c" {
			return t, tea.Quit
		}
		return t, nil
	}

	switch input {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		t.agentList.visible = false
		return t, nil
	case "down":
		t.agentList.moveDown()
		return t, nil
	case "up":
		t.agentList.moveUp()
		return t, nil
	case "enter":
		if id, ok := t.agentList.selectedID(); ok {
			if id == t.currentTarget().agentID {
				// 选中当前 Agent：直接关闭，不进入 busy 窗口（否则没有结果消息来解除）
				t.agentList.visible = false
				return t, nil
			}
			t.agentList.busy = true
			return t, t.switchAgentCmd(id)
		}
		return t, nil
	}
	return t, nil
}

func (a *agentList) setItems(items []wireAgent) {
	a.items = append([]wireAgent(nil), items...)
	a.index = 0
}

func (a *agentList) moveUp() {
	if len(a.items) == 0 {
		return
	}
	a.index = (a.index - 1 + len(a.items)) % len(a.items)
}

func (a *agentList) moveDown() {
	if len(a.items) == 0 {
		return
	}
	a.index = (a.index + 1) % len(a.items)
}

func (a *agentList) selectedID() (string, bool) {
	if a.index < 0 || a.index >= len(a.items) {
		return "", false
	}
	return a.items[a.index].ID, true
}

// View 渲染随选中项滚动的 Agent 选择列表。
func (a *agentList) View(termWidth, termHeight int) string {
	boxW := min(agentBoxWidth, termWidth)
	boxH := min(agentBoxHeight, termHeight)
	st := overlayBoxStyle.Width(boxW).Height(boxH)
	textW := max(boxW-st.GetHorizontalFrameSize(), agentMinTextW)
	textH := boxH - st.GetVerticalFrameSize()

	contentH := len(a.items) + titleHeight
	vpH := min(contentH, textH)
	a.vp.SetWidth(textW)
	a.vp.SetHeight(vpH)
	a.vp.SetContent(agentTitle + strings.Repeat("\n", titleHeight) + a.renderItems(textW))
	a.vp.EnsureVisible(a.index+titleHeight, 0, 0)
	return a.vp.View()
}

func (a *agentList) renderItems(textW int) string {
	var b strings.Builder
	for i, it := range a.items {
		meta := it.Model
		if it.Name != "" && it.Name != it.ID {
			meta = it.Name + " · " + meta
		}
		prefix := "  "
		if i == a.index {
			prefix = "▶ "
		}
		maxID := max(textW-lipgloss.Width(prefix)-lipgloss.Width(meta)-timeColMinGap, 10)
		id, usedW := truncateByWidth(it.ID, maxID)
		gap := max(1, maxID-usedW)
		line := id + strings.Repeat(" ", gap) + meta
		if i == a.index {
			line = prefix + lipgloss.NewStyle().Foreground(lipgloss.Color("62")).Bold(true).Render(line)
		} else {
			line = prefix + line
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}
