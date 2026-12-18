package tui

import (
	"strings"
	"sync/atomic"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	agentBoxWidth  = 84
	agentBoxHeight = 16

	agentMinTextW    = 20
	agentTitleSwitch = "Switch Agent  (↑/↓ select · enter switch · esc cancel)"
	agentTitleBoot   = "Select Agent  (↑/↓ select · enter start · esc quit)"
	agentAddLabel    = "+ Add agent"
)

// agentList 管理启动时与运行期 /agent 选择与新增入口浮层的状态与渲染。
type agentList struct {
	items         []api.AgentSummary
	currentID     string
	visible       bool
	visibleAtomic atomic.Bool // 供 pull goroutine 无锁判断 /agent 浮层是否打开以刷新运行态
	dismissible   bool
	scrollList    // index 0..len(items)-1 为已有 Agent，len(items) 为 "+ Add agent"
}

func newAgentList() *agentList { return &agentList{scrollList: newScrollList()} }

func (a *agentList) isVisible() bool { return a.visible }

func (a *agentList) isDismissible() bool { return a.dismissible }

func (a *agentList) boxSize() (int, int) { return agentBoxWidth, agentBoxHeight }

func (a *agentList) isVisibleAtomic() bool { return a.visibleAtomic.Load() }

func (a *agentList) setVisible(v bool) {
	a.visible = v
	a.visibleAtomic.Store(v)
}

func (a *agentList) rowCount() int { return len(a.items) + 1 }

func (a *agentList) isAddSelected() bool { return a.index == len(a.items) }

// openStartupAgentPicker 在首次就绪且配置了多组或具名 Agent 时打开不可取消的选择浮层。
func (t *TUI) openStartupAgentPicker() {
	t.agentList.open(t.agents, "", false)
}

// openAgentPicker 拉取最新 Agent 列表并打开运行期切换/新增浮层（裸 /agent）。
func (t *TUI) openAgentPicker() {
	t.syncBootstrapMeta()
	t.agentList.open(t.agents, t.currentTarget().AgentID, true)
}

func (t *TUI) hasAgent(agentID string) bool {
	for _, a := range t.agents {
		if a.ID == agentID {
			return true
		}
	}
	return false
}

// resolveAgentID 按精确 ID、不区分大小写 ID 或唯一展示名解析目标 agentID。
func (t *TUI) resolveAgentID(query string) string {
	query = strings.TrimSpace(query)
	if query == "" {
		return ""
	}
	for _, a := range t.agents {
		if a.ID == query {
			return a.ID
		}
	}
	var matched string
	for _, a := range t.agents {
		name := strings.TrimSpace(a.Name)
		if strings.EqualFold(a.ID, query) || (name != "" && strings.EqualFold(name, query)) {
			if matched != "" && matched != a.ID {
				return ""
			}
			matched = a.ID
		}
	}
	return matched
}

// enterAgent 只在客户端切换目标三元组与游标，不调用 CheckoutSession（保留后台运行状态与内存房间）。
func (t *TUI) enterAgent(agentID string) {
	cur := t.currentTarget()
	if agentID == "" || agentID == cur.AgentID {
		return
	}
	userID := cur.UserID
	if userID == "" {
		userID = t.userID
	}
	wasValid := cur.Valid()
	t.setTarget(api.SessionKey{
		AgentID:   agentID,
		UserID:    userID,
		SessionID: t.sessionForAgent(agentID),
	})
	t.resetExpand()
	if wasValid {
		t.setLocalNotice(api.NoticeSuccess, api.NoticeCodeAgentSwitched, map[string]string{"id": agentID})
	}
}

// switchAgentByID 按显式名称或 ID 本地切换到指定 Agent（/agent <name|id>），未命中时在本地通知栏报错。
func (t *TUI) switchAgentByID(agentID string) bool {
	query := strings.TrimSpace(agentID)
	if query == "" {
		return false
	}
	id := t.resolveAgentID(query)
	if id == "" {
		t.syncBootstrapMeta()
		id = t.resolveAgentID(query)
	}
	if id == "" {
		t.setLocalNotice(api.NoticeWarning, api.NoticeCodeAgentUnknown, map[string]string{"id": query})
		return false
	}
	t.enterAgent(id)
	return true
}

// handleKey 模态处理 /agent 浮层的选择、确认、新增与退出/取消按键。
func (a *agentList) handleKey(t *TUI, m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.String() {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		if !a.dismissible {
			return t, tea.Quit
		}
		a.setVisible(false)
		return t, nil
	case "down":
		a.moveDown(a.rowCount())
		return t, nil
	case "up":
		a.moveUp(a.rowCount())
		return t, nil
	case "enter":
		if a.isAddSelected() {
			dismissible := a.dismissible
			a.setVisible(false)
			t.agentCreate.open(dismissible, true)
			return t, nil
		}
		if id, ok := a.selectedID(); ok {
			a.setVisible(false)
			t.enterAgent(id)
			t.vp.GotoBottom()
			t.recalcComponentSize()
		}
		return t, nil
	}
	return t, nil
}

func (a *agentList) handlePaste(t *TUI, _ tea.PasteMsg) (tea.Model, tea.Cmd) {
	return t, nil
}

func (a *agentList) open(items []api.AgentSummary, currentID string, dismissible bool) {
	a.items = append([]api.AgentSummary(nil), items...)
	a.currentID = currentID
	a.dismissible = dismissible
	a.index = 0
	focusID := currentID
	for i, it := range a.items {
		if it.ID == focusID {
			a.index = i
			break
		}
	}
	a.setVisible(true)
}

// updateItems 在浮层打开期间原地刷新 Agent 列表与运行态，尽量保持用户当前选中的 Agent 或新增项不跳动。
func (a *agentList) updateItems(items []api.AgentSummary) {
	if len(items) == 0 {
		return
	}
	wasAdd := a.isAddSelected()
	selID, hadSel := a.selectedID()
	a.items = append([]api.AgentSummary(nil), items...)
	if wasAdd {
		a.index = len(a.items)
		return
	}
	if hadSel {
		for i, it := range a.items {
			if it.ID == selID {
				a.index = i
				return
			}
		}
	}
	if a.index < 0 || a.index >= a.rowCount() {
		a.index = 0
	}
}

func (a *agentList) selectedID() (string, bool) {
	if a.index < 0 || a.index >= len(a.items) {
		return "", false
	}
	return a.items[a.index].ID, true
}

// View 按 Slash UI 列对齐样式渲染 Agent 选择浮层。
func (a *agentList) View(termWidth, termHeight int) string {
	textW, textH := modalTextBounds(agentBoxWidth, agentBoxHeight, agentMinTextW, termWidth, termHeight)

	title := agentTitleBoot
	if a.dismissible {
		title = agentTitleSwitch
	}
	// 行数：Agent 行 + (有 Agent 时 1 空行) + "+ Add agent" 行 + 标题与空行
	extraSep := 0
	if len(a.items) > 0 {
		extraSep = 1
	}
	contentH := len(a.items) + extraSep + 1 + titleHeight
	focusLine := a.index + titleHeight
	if a.isAddSelected() {
		focusLine = len(a.items) + extraSep + titleHeight
	}
	content := title + strings.Repeat("\n", titleHeight) + a.renderItems(textW)
	return a.renderViewport(textW, textH, contentH, focusLine, content)
}

func agentDisplayLabel(it api.AgentSummary) string {
	if name := strings.TrimSpace(it.Name); name != "" {
		return name
	}
	return it.ID
}

func agentBaseMeta(it api.AgentSummary, currentID string) string {
	var parts []string
	if it.Model != "" {
		parts = append(parts, it.Model)
	}
	if currentID != "" && it.ID == currentID {
		parts = append(parts, "· current")
	}
	return strings.Join(parts, "  ")
}

func formatAgentMeta(it api.AgentSummary, currentID string, maxMeta int, selected bool) string {
	base := agentBaseMeta(it, currentID)
	const runTag = "· running"
	if !it.Running {
		if maxMeta > 1 && lipgloss.Width(base) > maxMeta {
			base, _ = truncateW(base, maxMeta)
		}
		return base
	}

	sep := ""
	if base != "" {
		sep = "  "
	}
	full := base + sep + runTag
	runShown := true
	if maxMeta > 1 && lipgloss.Width(full) > maxMeta {
		sepW := lipgloss.Width(sep)
		runW := lipgloss.Width(runTag)
		if base != "" && maxMeta > sepW+runW+3 {
			base, _ = truncateW(base, maxMeta-sepW-runW)
		} else {
			full, _ = truncateW(full, maxMeta)
			runShown = false
		}
	}
	if !runShown {
		return full
	}
	if selected {
		return base + sep + runTag
	}
	return base + sep + colorText(cSuccess, runTag)
}

func (a *agentList) renderItems(textW int) string {
	nameCol := 0
	for _, it := range a.items {
		nameCol = max(nameCol, lipgloss.Width(agentDisplayLabel(it))+2)
	}
	nameCol = min(nameCol, max(textW-16, 8))

	var b strings.Builder
	for i, it := range a.items {
		label := agentDisplayLabel(it)
		usedW := lipgloss.Width(label)
		if maxName := max(nameCol-2, 4); usedW > maxName {
			label, usedW = truncateW(label, maxName)
		}
		gap := max(2, nameCol-usedW)
		maxMeta := textW - modalRowPrefixW - usedW - gap
		selected := i == a.index
		meta := formatAgentMeta(it, a.currentID, maxMeta, selected)
		line := label + strings.Repeat(" ", gap) + meta
		b.WriteString(renderSelectableRow(line, selected) + "\n")
	}

	if len(a.items) > 0 {
		b.WriteByte('\n')
	}
	addSelected := a.isAddSelected()
	addBody := agentAddLabel
	if !addSelected {
		addBody = colorText(cFgSubtle, agentAddLabel)
	}
	b.WriteString(renderSelectableRow(addBody, addSelected) + "\n")
	return b.String()
}
