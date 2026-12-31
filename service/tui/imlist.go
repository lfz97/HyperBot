package tui

import (
	"fmt"
	"strings"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	imBoxWidth  = 84
	imBoxHeight = 16
	imMinTextW  = 24
	imColGap    = 2

	imAddLabel    = "+ Add channel"
	imUnbindLabel = "× Unbind IM channel"
)

// imList 管理 /im 渠道池选择、绑定/解绑、编辑、删除与新增入口浮层。
type imList struct {
	agentID string
	items   []api.IMChannelSummary
	visible bool
	busy    bool
	errText string
	scrollList
}

func newIMList() *imList { return &imList{scrollList: newScrollList()} }

func (m *imList) isVisible() bool { return m.visible }

func (m *imList) boxSize() (int, int) { return imBoxWidth, imBoxHeight }

func (m *imList) hasCurrentBound() bool {
	for _, it := range m.items {
		if it.Current {
			return true
		}
	}
	return false
}

func (m *imList) rowCount() int {
	n := len(m.items) + 1 // + Add channel
	if m.hasCurrentBound() {
		n++ // × Unbind IM channel
	}
	return n
}

func (m *imList) isAddSelected() bool {
	return m.index == len(m.items)
}

func (m *imList) isUnbindSelected() bool {
	return m.hasCurrentBound() && m.index == len(m.items)+1
}

func (m *imList) selectedChannel() (api.IMChannelSummary, bool) {
	if m.index < 0 || m.index >= len(m.items) {
		return api.IMChannelSummary{}, false
	}
	return m.items[m.index], true
}

func (m *imList) open(agentID string, items []api.IMChannelSummary) {
	m.agentID = strings.TrimSpace(agentID)
	m.items = append([]api.IMChannelSummary(nil), items...)
	m.index = 0
	for i, it := range m.items {
		if it.Current {
			m.index = i
			break
		}
	}
	m.busy = false
	m.errText = ""
	m.visible = true
}

func (m *imList) setItems(items []api.IMChannelSummary) {
	m.items = append([]api.IMChannelSummary(nil), items...)
	if last := m.rowCount() - 1; m.index > last {
		m.index = max(last, 0)
	}
}

// openIMPicker 拉取渠道池摘要并打开 /im 选择浮层。
func (t *TUI) openIMPicker() {
	agentID := t.currentTarget().AgentID
	if agentID == "" {
		t.setLocalNotice(api.NoticeWarning, api.NoticeCodeEngineNotReady, nil)
		return
	}
	t.imList.open(agentID, t.client.IMChannels(agentID))
}

func (m *imList) openSelectedEdit(t *TUI) (tea.Model, tea.Cmd) {
	sel, ok := m.selectedChannel()
	if !ok {
		return t, nil
	}
	fields, found := t.client.IMChannelFields(sel.Name)
	if !found {
		m.errText = fmt.Sprintf("failed to load IM channel %q", sel.Name)
		return t, nil
	}
	m.visible = false
	m.errText = ""
	t.imPage.openEdit(m.agentID, sel.Name, t.client.IMTypes(), fields, true)
	return t, nil
}

// handleKey 模态处理 /im 浮层的上下选择、Enter 绑定/新增/解绑、e 编辑、d 删除与 Esc 关闭。
func (m *imList) handleKey(t *TUI, msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := msg.String()

	if m.busy {
		return busyModalKey(t, input)
	}

	switch input {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		m.visible = false
		m.errText = ""
		return t, nil
	case "down":
		m.moveDown(m.rowCount())
		return t, nil
	case "up":
		m.moveUp(m.rowCount())
		return t, nil
	case "enter":
		if m.isAddSelected() {
			m.visible = false
			m.errText = ""
			t.imPage.openAdd(m.agentID, t.client.IMTypes(), true)
			return t, nil
		}
		if m.isUnbindSelected() {
			m.busy = true
			m.errText = ""
			return t, t.unbindIMChannelCmd(m.agentID)
		}
		if sel, ok := m.selectedChannel(); ok {
			m.busy = true
			m.errText = ""
			return t, t.bindIMChannelCmd(m.agentID, sel.Name)
		}
		return t, nil
	case "e", "E":
		return m.openSelectedEdit(t)
	case "r", "R":
		defaultCh := ""
		if sel, ok := m.selectedChannel(); ok {
			defaultCh = sel.Name
		}
		m.visible = false
		m.errText = ""
		t.openIMRoutes(m.agentID, defaultCh)
		return t, nil
	case "d", "D":
		if sel, ok := m.selectedChannel(); ok {
			m.busy = true
			m.errText = ""
			return t, t.deleteIMChannelCmd(sel.Name)
		}
		return t, nil
	}
	return t, nil
}

func (m *imList) handlePaste(t *TUI, _ tea.PasteMsg) (tea.Model, tea.Cmd) {
	return t, nil
}

func (m *imList) title() string {
	return fmt.Sprintf("IM · %s  (↑/↓ · enter bind · e edit · r routes · d del · esc)", m.agentID)
}

// View 按动态列对齐样式渲染 /im 渠道池选择浮层。
func (m *imList) View(termWidth, termHeight int) string {
	textW, textH := modalTextBounds(imBoxWidth, imBoxHeight, imMinTextW, termWidth, termHeight)

	body := m.renderItems(textW)
	errBlock := ""
	errLines := 0
	if m.errText != "" {
		errs := renderModalError(m.errText, textW)
		errBlock = "\n" + strings.Join(errs, "\n") + "\n"
		errLines = 1 + len(errs)
	}

	extraSep := 0
	if len(m.items) > 0 {
		extraSep = 1
	}
	actionRows := 1
	if m.hasCurrentBound() {
		actionRows++
	}
	contentH := len(m.items) + extraSep + actionRows + titleHeight + errLines
	focusLine := m.index + titleHeight
	if m.isAddSelected() {
		focusLine = len(m.items) + extraSep + titleHeight
	} else if m.isUnbindSelected() {
		focusLine = len(m.items) + extraSep + 1 + titleHeight
	}
	content := m.title() + strings.Repeat("\n", titleHeight) + body + errBlock
	return m.renderViewport(textW, textH, contentH, focusLine, content)
}

func imAccountLabel(it api.IMChannelSummary) string {
	if s := strings.TrimSpace(it.Account); s != "" {
		return s
	}
	return "-"
}

func imStateLabel(it api.IMChannelSummary) string {
	if it.Enabled {
		return "enabled"
	}
	return "disabled"
}

func imAllowLabel(it api.IMChannelSummary) string {
	if it.AllowAll {
		return "allow: *"
	}
	return fmt.Sprintf("allow: %d", it.AllowUsersCount)
}

func imOwnerLabel(it api.IMChannelSummary) string {
	owner := strings.TrimSpace(it.BoundAgent)
	switch {
	case owner != "" && it.RouteCount > 0:
		return fmt.Sprintf("-> %s (+%d)", owner, it.RouteCount)
	case owner != "":
		return "-> " + owner
	case it.RouteCount == 1:
		return "1 route"
	case it.RouteCount > 1:
		return fmt.Sprintf("%d routes", it.RouteCount)
	default:
		return ""
	}
}

type imColumns struct {
	nameW    int
	typeW    int
	accountW int
	stateW   int
	allowW   int
	ownerW   int
}

func computeIMColumns(items []api.IMChannelSummary, availW int) imColumns {
	var cols imColumns
	if len(items) == 0 || availW <= 0 {
		return cols
	}

	nameNatural := 0
	typeNatural := 0
	accountNatural := 0
	stateNatural := 0
	allowNatural := 0
	ownerNatural := 0
	for _, it := range items {
		nameNatural = max(nameNatural, lipgloss.Width(it.Name))
		typeNatural = max(typeNatural, lipgloss.Width(it.Type))
		accountNatural = max(accountNatural, lipgloss.Width(imAccountLabel(it)))
		stateNatural = max(stateNatural, lipgloss.Width(imStateLabel(it)))
		allowNatural = max(allowNatural, lipgloss.Width(imAllowLabel(it)))
		ownerNatural = max(ownerNatural, lipgloss.Width(imOwnerLabel(it)))
	}

	cols.nameW = min(nameNatural, min(20, max(6, availW/3)))
	if cols.nameW < 1 {
		cols.nameW = 1
	}
	cols.typeW = min(typeNatural, max(2, availW/4))
	cols.accountW = accountNatural
	cols.stateW = stateNatural
	cols.allowW = allowNatural
	cols.ownerW = ownerNatural

	totalW := func() int {
		w := cols.nameW
		for _, cw := range []int{cols.typeW, cols.accountW, cols.stateW, cols.allowW, cols.ownerW} {
			if cw > 0 {
				w += imColGap + cw
			}
		}
		return w
	}

	// 窄终端按优先级依次隐藏次要列（allow -> state -> owner -> account），保护 name 与 type 不折行。
	for totalW() > availW {
		switch {
		case cols.allowW > 0:
			cols.allowW = 0
		case cols.stateW > 0:
			cols.stateW = 0
		case cols.ownerW > 0:
			cols.ownerW = 0
		case cols.accountW > 0:
			cols.accountW = 0
		default:
			goto doneDrop
		}
	}
doneDrop:
	return cols
}

func (m *imList) renderItems(textW int) string {
	availW := max(1, textW-modalRowPrefixW)
	cols := computeIMColumns(m.items, availW)
	gap := strings.Repeat(" ", imColGap)

	var b strings.Builder
	for i, it := range m.items {
		selected := i == m.index
		nameCell := padRightW(it.Name, cols.nameW)
		var meta strings.Builder
		if cols.typeW > 0 {
			meta.WriteString(gap)
			meta.WriteString(padRightW(it.Type, cols.typeW))
		}
		if cols.accountW > 0 {
			meta.WriteString(gap)
			meta.WriteString(padRightW(imAccountLabel(it), cols.accountW))
		}
		if cols.stateW > 0 {
			meta.WriteString(gap)
			meta.WriteString(padRightW(imStateLabel(it), cols.stateW))
		}
		if cols.allowW > 0 {
			meta.WriteString(gap)
			meta.WriteString(padRightW(imAllowLabel(it), cols.allowW))
		}
		if cols.ownerW > 0 {
			if owner := imOwnerLabel(it); owner != "" {
				meta.WriteString(gap)
				meta.WriteString(owner)
			}
		}
		metaStr := strings.TrimRight(meta.String(), " ")

		if selected {
			line := strings.TrimRight(nameCell+metaStr, " ")
			b.WriteString(renderSelectableRow(line, true) + "\n")
		} else {
			line := colorText(cFgBase, nameCell)
			if metaStr != "" {
				line += colorText(cFgMuted, metaStr)
			}
			b.WriteString(renderSelectableRow(line, false) + "\n")
		}
	}

	if len(m.items) > 0 {
		b.WriteByte('\n')
	}
	addSelected := m.isAddSelected()
	addBody := imAddLabel
	if !addSelected {
		addBody = colorText(cFgSubtle, imAddLabel)
	}
	b.WriteString(renderSelectableRow(addBody, addSelected) + "\n")

	if m.hasCurrentBound() {
		unbindSelected := m.isUnbindSelected()
		unbindBody := imUnbindLabel
		if !unbindSelected {
			unbindBody = colorText(cFgSubtle, imUnbindLabel)
		}
		b.WriteString(renderSelectableRow(unbindBody, unbindSelected) + "\n")
	}
	return b.String()
}
