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
	imBoxHeight = 14
	imMinTextW  = 24
	imColGap    = 2

	imRemoveLabel = "× Remove IM channel"
)

// imList 管理 /im 渠道选择、编辑入口与解绑入口浮层的状态与列对齐渲染。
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

func (m *imList) isDismissible() bool { return true }

func (m *imList) boxSize() (int, int) { return imBoxWidth, imBoxHeight }

func (m *imList) hasBound() bool {
	for _, it := range m.items {
		if it.Configured {
			return true
		}
	}
	return false
}

func (m *imList) rowCount() int {
	if m.hasBound() {
		return len(m.items) + 1
	}
	return len(m.items)
}

func (m *imList) isRemoveSelected() bool {
	return m.hasBound() && m.index == len(m.items)
}

func (m *imList) selectedPlatform() (api.IMChannelSummary, bool) {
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
		if it.Configured {
			m.index = i
			break
		}
	}
	m.busy = false
	m.errText = ""
	m.visible = true
}

// openIMPicker 拉取当前 Agent 的 IM 渠道摘要并打开 /im 选择浮层。
func (t *TUI) openIMPicker() {
	agentID := t.currentTarget().AgentID
	if agentID == "" {
		t.setLocalNotice(api.NoticeWarning, api.NoticeCodeEngineNotReady, nil)
		return
	}
	t.imList.open(agentID, t.engine.IMChannels(agentID))
}

// openIMPlatformForm 直接按平台名打开对应 IM 渠道的配置/编辑表单（Esc 不退回列表）。
func (t *TUI) openIMPlatformForm(agentID, platform string) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		t.setLocalNotice(api.NoticeWarning, api.NoticeCodeEngineNotReady, nil)
		return
	}
	target := strings.ToLower(strings.TrimSpace(platform))
	var matched *api.IMChannelSummary
	for _, it := range t.engine.IMChannels(agentID) {
		if strings.ToLower(strings.TrimSpace(it.Platform)) == target {
			cp := it
			matched = &cp
			break
		}
	}
	if matched == nil {
		t.setLocalNotice(api.NoticeWarning, api.NoticeCodeIMUnknown, map[string]string{"platform": platform})
		return
	}
	fields, ok := t.engine.IMChannelFields(agentID, matched.Platform)
	if !ok {
		t.setLocalNotice(api.NoticeWarning, api.NoticeCodeIMUnknown, map[string]string{"platform": platform})
		return
	}
	t.imPage.open(agentID, matched.Platform, matched.DisplayName, matched.Configured, fields, false)
}

func (m *imList) openSelectedForm(t *TUI) (tea.Model, tea.Cmd) {
	sel, ok := m.selectedPlatform()
	if !ok {
		return t, nil
	}
	fields, found := t.engine.IMChannelFields(m.agentID, sel.Platform)
	if !found {
		m.errText = fmt.Sprintf("failed to load IM channel %q", sel.Platform)
		return t, nil
	}
	m.visible = false
	m.errText = ""
	t.imPage.open(m.agentID, sel.Platform, sel.DisplayName, sel.Configured, fields, true)
	return t, nil
}

// handleKey 模态处理 /im 浮层的上下选择、Enter 配置/编辑/解绑、e 编辑与 Esc 关闭。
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
		if m.isRemoveSelected() {
			m.busy = true
			m.errText = ""
			return t, t.removeIMChannelCmd(m.agentID)
		}
		return m.openSelectedForm(t)
	case "e", "E":
		return m.openSelectedForm(t)
	}
	return t, nil
}

func (m *imList) handlePaste(t *TUI, _ tea.PasteMsg) (tea.Model, tea.Cmd) {
	return t, nil
}

func (m *imList) title() string {
	action := "configure"
	if m.hasBound() {
		action = "edit"
	}
	return fmt.Sprintf("IM Channel · %s  (↑/↓ select · enter %s · esc cancel)", m.agentID, action)
}

// View 按动态列对齐样式渲染 /im 选择浮层。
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
	removeRows := 0
	if m.hasBound() {
		extraSep = 1
		removeRows = 1
	}
	contentH := len(m.items) + extraSep + removeRows + titleHeight + errLines
	focusLine := m.index + titleHeight
	if m.isRemoveSelected() {
		focusLine = len(m.items) + extraSep + titleHeight
	}
	content := m.title() + strings.Repeat("\n", titleHeight) + body + errBlock
	return m.renderViewport(textW, textH, contentH, focusLine, content)
}

func imAccountLabel(it api.IMChannelSummary) string {
	if !it.Configured {
		return "not configured"
	}
	if strings.TrimSpace(it.Account) != "" {
		return it.Account
	}
	return "(empty)"
}

func imStateLabel(it api.IMChannelSummary) string {
	if !it.Configured {
		return ""
	}
	if it.Enabled {
		return "enabled"
	}
	return "disabled"
}

func imAllowLabel(it api.IMChannelSummary) string {
	if !it.Configured {
		return ""
	}
	if it.AllowAll {
		return "allow: *"
	}
	return fmt.Sprintf("allow: %d", it.AllowUsersCount)
}

type imColumns struct {
	platformW int
	accountW  int
	stateW    int
	allowW    int
}

func computeIMColumns(items []api.IMChannelSummary, availW int) imColumns {
	var cols imColumns
	if len(items) == 0 || availW <= 0 {
		return cols
	}

	platformNatural := 0
	accountNatural := 0
	stateNatural := 0
	allowNatural := 0
	for _, it := range items {
		platformNatural = max(platformNatural, lipgloss.Width(it.Platform))
		accountNatural = max(accountNatural, lipgloss.Width(imAccountLabel(it)))
		stateNatural = max(stateNatural, lipgloss.Width(imStateLabel(it)))
		allowNatural = max(allowNatural, lipgloss.Width(imAllowLabel(it)))
	}

	cols.platformW = min(platformNatural, max(4, availW/3))
	if cols.platformW < 1 {
		cols.platformW = 1
	}
	cols.stateW = stateNatural
	cols.allowW = allowNatural

	minAccountW := min(accountNatural, 14)
	metaW := func() int {
		w := 0
		if cols.stateW > 0 {
			w += imColGap + cols.stateW
		}
		if cols.allowW > 0 {
			w += imColGap + cols.allowW
		}
		return w
	}

	// 窄终端依次隐藏 allow -> state，保护 platform 与 account 不折行。
	for cols.platformW+imColGap+minAccountW+metaW() > availW {
		switch {
		case cols.allowW > 0:
			cols.allowW = 0
		case cols.stateW > 0:
			cols.stateW = 0
		default:
			goto doneDrop
		}
	}
doneDrop:
	budget := availW - cols.platformW - imColGap - metaW()
	if budget < 1 {
		budget = 1
	}
	cols.accountW = min(accountNatural, budget)
	return cols
}

func (m *imList) renderItems(textW int) string {
	availW := max(1, textW-modalRowPrefixW)
	cols := computeIMColumns(m.items, availW)
	gap := strings.Repeat(" ", imColGap)

	var b strings.Builder
	for i, it := range m.items {
		selected := i == m.index
		platformCell := padRightW(it.Platform, cols.platformW)
		var meta strings.Builder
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
			meta.WriteString(imAllowLabel(it))
		}
		metaStr := strings.TrimRight(meta.String(), " ")

		if selected {
			line := strings.TrimRight(platformCell+metaStr, " ")
			b.WriteString(renderSelectableRow(line, true) + "\n")
		} else {
			line := colorText(cFgBase, platformCell)
			if metaStr != "" {
				line += colorText(cFgMuted, metaStr)
			}
			b.WriteString(renderSelectableRow(line, false) + "\n")
		}
	}

	if m.hasBound() {
		b.WriteByte('\n')
		removeSelected := m.isRemoveSelected()
		body := imRemoveLabel
		if !removeSelected {
			body = colorText(cFgSubtle, imRemoveLabel)
		}
		b.WriteString(renderSelectableRow(body, removeSelected) + "\n")
	}
	return b.String()
}
