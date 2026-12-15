package tui

import (
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	agentBoxWidth  = 84
	agentBoxHeight = 16

	agentMinTextW    = 20
	agentTitleSwitch = "Switch Agent  (↑/↓ select · enter switch · esc cancel)"
	agentTitleBoot   = "Select Agent  (↑/↓ select · enter start · esc quit)"
)

// agentList 管理启动时与运行期 /agent 选择浮层的状态与渲染。
type agentList struct {
	items       []wireAgent
	currentID   string
	index       int
	visible     bool
	dismissible bool
	vp          viewport.Model
}

func newAgentList() *agentList { return &agentList{vp: NewPrettyViewport(0, 1)} }

func (a *agentList) isVisible() bool { return a.visible }

// openStartupAgentPicker 在首次就绪且配置了多组或具名 Agent 时打开不可取消的选择浮层。
func (t *TUI) openStartupAgentPicker() {
	if len(t.agents) == 0 {
		return
	}
	t.agentList.open(t.agents, "", false)
}

// openAgentPicker 拉取最新 Agent 列表并打开运行期切换浮层（裸 /agent）。
func (t *TUI) openAgentPicker() {
	t.syncBootstrapMeta()
	if len(t.agents) == 0 {
		return
	}
	t.agentList.open(t.agents, t.currentTarget().agentID, true)
}

func (t *TUI) hasAgent(agentID string) bool {
	for _, a := range t.agents {
		if a.ID == agentID {
			return true
		}
	}
	return false
}

// enterAgent 只在客户端切换目标三元组与游标，不调用 CheckoutSession（保留后台运行状态与内存房间）。
func (t *TUI) enterAgent(agentID string) {
	cur := t.currentTarget()
	if agentID == "" || agentID == cur.agentID {
		return
	}
	userID := cur.userID
	if userID == "" {
		userID = t.defaultUser
	}
	if userID == "" {
		if bs, ok := t.syncBootstrapMeta(); ok {
			userID = bs.DefaultUser
		}
	}
	wasValid := cur.valid()
	t.setTarget(sessionTarget{
		agentID:   agentID,
		userID:    userID,
		sessionID: t.sessionForAgent(agentID),
	})
	t.resetExpand()
	if wasValid {
		t.setLocalNotice("success", "agent_switched", map[string]string{"id": agentID})
	}
}

// switchAgentByID 按显式名称本地切换到指定 Agent（/agent <id>），未命中时在本地通知栏报错。
func (t *TUI) switchAgentByID(agentID string) bool {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return false
	}
	if !t.hasAgent(agentID) {
		t.syncBootstrapMeta()
	}
	if !t.hasAgent(agentID) {
		t.setLocalNotice("warning", "agent_unknown", map[string]string{"id": agentID})
		return false
	}
	cur := t.currentTarget()
	if agentID == cur.agentID {
		return true
	}
	t.enterAgent(agentID)
	return true
}

// agentKeyHandler 模态处理 /agent 浮层的选择、确认与退出/取消按键。
func (t *TUI) agentKeyHandler(m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.String() {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		if !t.agentList.dismissible {
			return t, tea.Quit
		}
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
			t.agentList.visible = false
			if id != t.currentTarget().agentID {
				t.enterAgent(id)
			}
			t.vp.GotoBottom()
			t.recalcComponentSize()
		}
		return t, nil
	}
	return t, nil
}

func (a *agentList) open(items []wireAgent, currentID string, dismissible bool) {
	a.items = append([]wireAgent(nil), items...)
	a.currentID = currentID
	a.dismissible = dismissible
	a.index = 0
	focusID := currentID
	if focusID == "" {
		focusID = "main"
	}
	for i, it := range a.items {
		if it.ID == focusID {
			a.index = i
			break
		}
	}
	a.visible = len(a.items) > 0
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

// View 按 Slash UI 列对齐样式渲染 Agent 选择浮层。
func (a *agentList) View(termWidth, termHeight int) string {
	boxW := min(agentBoxWidth, termWidth)
	boxH := min(agentBoxHeight, termHeight)
	st := overlayBoxStyle.Width(boxW).Height(boxH)
	textW := max(boxW-st.GetHorizontalFrameSize(), agentMinTextW)
	textH := boxH - st.GetVerticalFrameSize()

	title := agentTitleBoot
	if a.dismissible {
		title = agentTitleSwitch
	}
	contentH := max(1, len(a.items)) + titleHeight
	vpH := min(contentH, textH)
	a.vp.SetWidth(textW)
	a.vp.SetHeight(vpH)
	a.vp.SetContent(title + strings.Repeat("\n", titleHeight) + a.renderItems(textW))
	a.vp.EnsureVisible(a.index+titleHeight, 0, 0)
	return a.vp.View()
}

func agentMeta(it wireAgent, currentID string) string {
	var parts []string
	if it.Name != "" && it.Name != it.ID {
		parts = append(parts, it.Name)
	}
	if it.Model != "" {
		parts = append(parts, it.Model)
	}
	meta := strings.Join(parts, " · ")
	if currentID != "" && it.ID == currentID {
		if meta != "" {
			meta += currentSuffix
		} else {
			meta = "· current"
		}
	}
	return meta
}

func (a *agentList) renderItems(textW int) string {
	idCol := 0
	for _, it := range a.items {
		idCol = max(idCol, lipgloss.Width(it.ID)+2)
	}
	idCol = min(idCol, max(textW-16, 8))

	var b strings.Builder
	for i, it := range a.items {
		prefix := "  "
		if i == a.index {
			prefix = "▶ "
		}
		id, usedW := it.ID, lipgloss.Width(it.ID)
		if maxID := max(idCol-2, 4); usedW > maxID {
			id, usedW = truncateByWidth(id, maxID)
		}
		gap := max(2, idCol-usedW)
		meta := agentMeta(it, a.currentID)
		maxMeta := textW - lipgloss.Width(prefix) - usedW - gap
		if maxMeta > 1 && lipgloss.Width(meta) > maxMeta {
			meta, _ = truncateByWidth(meta, maxMeta)
		}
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
