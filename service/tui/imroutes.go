package tui

import (
	"fmt"
	"strings"

	"HyperBot/service/api"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	imRouteBoxWidth      = 84
	imRouteBoxHeight     = 16
	imRouteMinTextW      = 24
	imRouteColGap        = 2
	imRouteAddLabel      = "+ Add route"
	imRouteFormBoxWidth  = 84
	imRouteFormBoxHeight = 18
	imRouteFormMinTextW  = 28
	imRouteFormLabelW    = 11
	imRouteFormValueW    = 56
	imRouteAddHint       = "←/→ select · tab/↑/↓ move · enter save · esc back"
	imRouteEditHint      = "←/→ select agent · enter save · esc back"
)

func formatIMRouteScopeLabel(chatType, peerID string) string {
	ct := strings.ToLower(strings.TrimSpace(chatType))
	peer := strings.TrimSpace(peerID)
	switch {
	case ct == "":
		return "* (default)"
	case peer != "":
		return ct + ":" + peer
	default:
		return ct
	}
}

func imChatTypeChoices(channelName string, channels []api.IMChannelSummary, types []api.IMTypeSpec) []string {
	chType := ""
	for _, ch := range channels {
		if ch.Name == channelName {
			chType = strings.ToLower(strings.TrimSpace(ch.Type))
			break
		}
	}
	choices := []string{"*"}
	for _, ts := range types {
		if strings.ToLower(strings.TrimSpace(ts.Type)) != chType {
			continue
		}
		if len(ts.SupportedChatTypes) > 0 {
			for _, ct := range ts.SupportedChatTypes {
				norm := strings.ToLower(strings.TrimSpace(ct))
				if norm != "" && norm != "*" {
					choices = append(choices, norm)
				}
			}
			return choices
		}
		break
	}
	return append(choices, "c2c", "group")
}

// imRouteList 管理 /im -> r 路由表列表浮层（展示统一路由规则并支持新增、编辑目标 Agent 与删除）。
type imRouteList struct {
	agentID        string
	defaultChannel string
	items          []api.IMRoute
	visible        bool
	busy           bool
	errText        string
	scrollList
}

func newIMRouteList() *imRouteList { return &imRouteList{scrollList: newScrollList()} }

func (m *imRouteList) isVisible() bool { return m.visible }

func (m *imRouteList) boxSize() (int, int) { return imRouteBoxWidth, imRouteBoxHeight }

func (m *imRouteList) rowCount() int { return len(m.items) + 1 }

func (m *imRouteList) isAddSelected() bool { return m.index == len(m.items) }

func (m *imRouteList) selectedRoute() (api.IMRoute, bool) {
	if m.index < 0 || m.index >= len(m.items) {
		return api.IMRoute{}, false
	}
	return m.items[m.index], true
}

func (m *imRouteList) open(agentID, defaultChannel string, items []api.IMRoute) {
	m.agentID = strings.TrimSpace(agentID)
	m.defaultChannel = strings.TrimSpace(defaultChannel)
	m.setItems(items)
	m.busy = false
	m.errText = ""
	m.visible = true
}

func (m *imRouteList) setItems(items []api.IMRoute) {
	m.items = append([]api.IMRoute(nil), items...)
	if m.index >= m.rowCount() {
		m.index = max(0, m.rowCount()-1)
	}
	if m.index < 0 {
		m.index = 0
	}
}

func (t *TUI) openIMRoutes(agentID, defaultChannel string) {
	t.syncBootstrapMeta()
	t.imRouteList.open(agentID, defaultChannel, t.client.IMRoutes())
}

func (m *imRouteList) title() string {
	return "IM Routes  (↑/↓ · enter/e edit · d del · esc back)"
}

func (m *imRouteList) handleKey(t *TUI, msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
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
		t.openIMPicker()
		return t, nil
	case "down":
		m.moveDown(m.rowCount())
		return t, nil
	case "up":
		m.moveUp(m.rowCount())
		return t, nil
	case "enter":
		if m.isAddSelected() {
			channels := t.client.IMChannels(m.agentID)
			if len(channels) == 0 {
				m.errText = "no IM channels configured; add a channel first"
				return t, nil
			}
			agents := t.availableAgentIDs()
			if len(agents) == 0 {
				m.errText = "no agents available"
				return t, nil
			}
			m.visible = false
			m.errText = ""
			t.imRoutePage.openAdd(m.agentID, m.defaultChannel, channels, t.client.IMTypes(), agents)
			return t, nil
		}
		if sel, ok := m.selectedRoute(); ok {
			return m.openSelectedEdit(t, sel)
		}
		return t, nil
	case "e", "E":
		if sel, ok := m.selectedRoute(); ok {
			return m.openSelectedEdit(t, sel)
		}
		return t, nil
	case "d", "D":
		if sel, ok := m.selectedRoute(); ok {
			m.busy = true
			m.errText = ""
			return t, t.deleteIMRouteCmd(sel.Channel, sel.ChatType, sel.PeerID)
		}
		return t, nil
	}
	return t, nil
}

func (m *imRouteList) openSelectedEdit(t *TUI, sel api.IMRoute) (tea.Model, tea.Cmd) {
	agents := t.availableAgentIDs()
	if len(agents) == 0 {
		m.errText = "no agents available"
		return t, nil
	}
	m.visible = false
	m.errText = ""
	t.imRoutePage.openEdit(m.agentID, m.defaultChannel, sel, agents)
	return t, nil
}

func (m *imRouteList) handlePaste(t *TUI, _ tea.PasteMsg) (tea.Model, tea.Cmd) {
	return t, nil
}

func (m *imRouteList) View(termWidth, termHeight int) string {
	textW, textH := modalTextBounds(imRouteBoxWidth, imRouteBoxHeight, imRouteMinTextW, termWidth, termHeight)
	titleStr, _ := truncateW(m.title(), textW)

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
	contentH := len(m.items) + extraSep + 1 + titleHeight + errLines
	focusLine := m.index + titleHeight
	if m.isAddSelected() {
		focusLine = len(m.items) + extraSep + titleHeight
	}
	content := titleStr + strings.Repeat("\n", titleHeight) + body + errBlock
	return m.renderViewport(textW, textH, contentH, focusLine, content)
}

func (m *imRouteList) renderItems(textW int) string {
	availW := max(1, textW-modalRowPrefixW)
	gap := strings.Repeat(" ", imRouteColGap)

	chW, scopeW, agentW := 0, 0, 0
	for _, it := range m.items {
		chW = max(chW, lipgloss.Width(it.Channel))
		scopeW = max(scopeW, lipgloss.Width(formatIMRouteScopeLabel(it.ChatType, it.PeerID)))
		agentW = max(agentW, lipgloss.Width("-> "+it.AgentID))
	}
	chW = min(chW, max(6, availW/3))
	scopeW = min(scopeW, max(6, availW/2))
	for chW+imRouteColGap+scopeW+imRouteColGap+agentW > availW {
		switch {
		case scopeW > 8:
			scopeW--
		case chW > 6:
			chW--
		case agentW > 0:
			agentW--
		default:
			goto doneFit
		}
	}
doneFit:

	var b strings.Builder
	for i, it := range m.items {
		selected := i == m.index
		chCell := padRightW(it.Channel, chW)
		scopeCell := padRightW(formatIMRouteScopeLabel(it.ChatType, it.PeerID), scopeW)
		agentText := ""
		if agentW > 0 {
			agentText, _ = truncateW("-> "+it.AgentID, agentW)
		}
		var rawLine string
		if agentText != "" {
			rawLine = strings.TrimRight(chCell+gap+scopeCell+gap+agentText, " ")
		} else {
			rawLine = strings.TrimRight(chCell+gap+scopeCell, " ")
		}
		if selected {
			b.WriteString(renderSelectableRow(rawLine, true) + "\n")
		} else {
			styled := colorText(cFgBase, chCell) + colorText(cFgMuted, gap+scopeCell)
			if agentText != "" {
				styled += colorText(cFgMuted, gap+agentText)
			}
			b.WriteString(renderSelectableRow(styled, false) + "\n")
		}
	}
	if len(m.items) > 0 {
		b.WriteByte('\n')
	}
	addSelected := m.isAddSelected()
	addBody := imRouteAddLabel
	if !addSelected {
		addBody = colorText(cFgSubtle, imRouteAddLabel)
	}
	b.WriteString(renderSelectableRow(addBody, addSelected) + "\n")
	return b.String()
}

func (t *TUI) availableAgentIDs() []string {
	out := make([]string, 0, len(t.agents)+1)
	seen := make(map[string]bool)
	for _, a := range t.agents {
		id := strings.TrimSpace(a.ID)
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if cur := strings.TrimSpace(t.currentTarget().AgentID); cur != "" && !seen[cur] {
		out = append(out, cur)
	}
	return out
}

// imRoutePage 维护 IM 路由新增与编辑表单（新增时切换渠道自动更新可选 chat_type）。
type imRoutePage struct {
	returnAgentID  string
	defaultChannel string
	channels       []api.IMChannelSummary
	types          []api.IMTypeSpec
	agents         []string
	isNew          bool
	editRoute      api.IMRoute
	fields         []*modalFormField
	focus          int
	errText        string
	visible        bool
	busy           bool
	vp             viewport.Model
}

func newIMRoutePage() *imRoutePage {
	return &imRoutePage{vp: newViewport(0, 1)}
}

func (p *imRoutePage) isVisible() bool { return p.visible }

func (p *imRoutePage) boxSize() (int, int) { return imRouteFormBoxWidth, imRouteFormBoxHeight }

func (p *imRoutePage) channelChoices() []string {
	out := make([]string, 0, len(p.channels))
	for _, ch := range p.channels {
		out = append(out, ch.Name)
	}
	return out
}

func (p *imRoutePage) openAdd(returnAgentID, defaultChannel string, channels []api.IMChannelSummary, types []api.IMTypeSpec, agents []string) {
	p.returnAgentID = strings.TrimSpace(returnAgentID)
	p.defaultChannel = strings.TrimSpace(defaultChannel)
	p.channels = append([]api.IMChannelSummary(nil), channels...)
	p.types = append([]api.IMTypeSpec(nil), types...)
	p.agents = append([]string(nil), agents...)
	p.isNew = true
	p.editRoute = api.IMRoute{}
	p.errText = ""
	p.busy = false

	chChoices := p.channelChoices()
	selectedCh := ""
	if len(chChoices) > 0 {
		selectedCh = chChoices[0]
		for _, c := range chChoices {
			if c == p.defaultChannel {
				selectedCh = c
				break
			}
		}
	}
	p.buildAddFields(selectedCh, "*", "", p.returnAgentID)
	p.focus = 0
	p.visible = true
}

func (p *imRoutePage) buildAddFields(selectedCh, selectedChatType, peerVal, selectedAgent string) {
	chChoices := p.channelChoices()
	ctChoices := imChatTypeChoices(selectedCh, p.channels, p.types)
	agentChoices := append([]string(nil), p.agents...)

	chField := newModalFormField(modalFormFieldSpec{key: "channel", label: "Channel", choices: chChoices})
	selectChoice(chField, selectedCh)

	ctField := newModalFormField(modalFormFieldSpec{key: "chat_type", label: "Chat Type", choices: ctChoices})
	selectChoice(ctField, selectedChatType)
	if selectedChatType != "" && selectedChatType != "*" && ctField.value() == "*" {
		peerVal = ""
	}

	peerField := newModalFormField(modalFormFieldSpec{key: "peer_id", label: "Peer ID", placeholder: "optional (requires chat type)"})
	peerField.input.SetValue(peerVal)
	peerField.input.Blur()

	agentField := newModalFormField(modalFormFieldSpec{key: "agent_id", label: "Agent", choices: agentChoices})
	selectChoice(agentField, selectedAgent)

	p.fields = []*modalFormField{chField, ctField, peerField, agentField}
}

func (p *imRoutePage) openEdit(returnAgentID, defaultChannel string, route api.IMRoute, agents []string) {
	p.returnAgentID = strings.TrimSpace(returnAgentID)
	p.defaultChannel = strings.TrimSpace(defaultChannel)
	p.agents = append([]string(nil), agents...)
	p.isNew = false
	p.editRoute = route
	p.errText = ""
	p.busy = false

	agentChoices := append([]string(nil), p.agents...)
	found := false
	for _, a := range agentChoices {
		if a == route.AgentID {
			found = true
			break
		}
	}
	if !found && strings.TrimSpace(route.AgentID) != "" {
		agentChoices = append(agentChoices, route.AgentID)
	}
	agentField := newModalFormField(modalFormFieldSpec{key: "agent_id", label: "Agent", choices: agentChoices})
	selectChoice(agentField, route.AgentID)
	p.fields = []*modalFormField{agentField}
	p.focus = 0
	p.visible = true
}

func selectChoice(f *modalFormField, target string) {
	f.choiceIdx = 0
	for i, c := range f.choices {
		if c == target {
			f.choiceIdx = i
			return
		}
	}
}

func (p *imRoutePage) moveFocus(delta int) {
	if len(p.fields) == 0 {
		return
	}
	if old := p.fields[p.focus]; !old.isChoice() {
		old.input.Blur()
	}
	p.focus = (p.focus + delta + len(p.fields)) % len(p.fields)
	if f := p.fields[p.focus]; !f.isChoice() {
		f.input.Focus()
	}
}

func (p *imRoutePage) buildRoute() api.IMRoute {
	if !p.isNew {
		r := p.editRoute
		if len(p.fields) > 0 {
			r.AgentID = strings.TrimSpace(p.fields[0].value())
		}
		return r
	}
	var r api.IMRoute
	for _, f := range p.fields {
		switch f.key {
		case "channel":
			r.Channel = strings.TrimSpace(f.value())
		case "chat_type":
			ct := strings.ToLower(strings.TrimSpace(f.value()))
			if ct == "*" {
				ct = ""
			}
			r.ChatType = ct
		case "peer_id":
			r.PeerID = strings.TrimSpace(f.value())
		case "agent_id":
			r.AgentID = strings.TrimSpace(f.value())
		}
	}
	return r
}

func (p *imRoutePage) titleAndHint() (string, string) {
	if p.isNew {
		return "Add IM Route", imRouteAddHint
	}
	return fmt.Sprintf("Edit IM Route · %s [%s]", p.editRoute.Channel, formatIMRouteScopeLabel(p.editRoute.ChatType, p.editRoute.PeerID)), imRouteEditHint
}

func (p *imRoutePage) valueWidth(termWidth, termHeight int) int {
	return modalFormValueWidth(imRouteFormBoxWidth, imRouteFormBoxHeight, imRouteFormMinTextW, imRouteFormLabelW, imRouteFormValueW, termWidth, termHeight)
}

func (p *imRoutePage) View(termWidth, termHeight int) string {
	textW, textH := modalTextBounds(imRouteFormBoxWidth, imRouteFormBoxHeight, imRouteFormMinTextW, termWidth, termHeight)
	valueW := p.valueWidth(termWidth, termHeight)

	title, hint := p.titleAndHint()
	title, _ = truncateW(title, textW)
	hint, _ = truncateW(hint, textW)
	styledTitle := lipgloss.NewStyle().Foreground(cFgBase).Bold(true).Render(title)
	lines := []string{styledTitle, ""}
	focusLine := 0
	for i, f := range p.fields {
		if i == p.focus {
			focusLine = len(lines)
		}
		label := padRightW(f.label, imRouteFormLabelW)
		if i == p.focus {
			label = lipgloss.NewStyle().Foreground(cPrimary).Bold(true).Render("▶ " + label)
		} else {
			label = lipgloss.NewStyle().Foreground(cFgMuted).Render(strings.Repeat(" ", modalRowPrefixW) + label)
		}
		lines = append(lines, label+" "+f.viewValue(i == p.focus, valueW))
	}
	if p.errText != "" {
		lines = append(lines, "")
		lines = append(lines, renderModalError(p.errText, textW)...)
	}
	lines = append(lines, "", lipgloss.NewStyle().Foreground(cFgMuted).Render(hint))
	if len(lines) > textH {
		p.vp.SetWidth(textW)
		p.vp.SetHeight(textH)
		p.vp.SetContent(strings.Join(lines, "\n"))
		p.vp.EnsureVisible(focusLine, 0, 0)
		return p.vp.View()
	}
	return centerModalLines(lines, textW)
}

func (p *imRoutePage) handleKey(t *TUI, m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := m.String()
	if p.busy {
		return busyModalKey(t, input)
	}

	switch input {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		p.visible = false
		p.errText = ""
		t.openIMRoutes(p.returnAgentID, p.defaultChannel)
		return t, nil
	case "tab", "down":
		p.moveFocus(1)
		return t, nil
	case "shift+tab", "up":
		p.moveFocus(-1)
		return t, nil
	case "enter":
		p.busy = true
		p.errText = ""
		return t, t.saveIMRouteCmd(p.buildRoute())
	default:
		if len(p.fields) == 0 {
			return t, nil
		}
		f := p.fields[p.focus]
		if f.isChoice() {
			switch input {
			case "left":
				f.moveChoice(-1)
			case "right", "space", " ":
				f.moveChoice(1)
			default:
				return t, nil
			}
			if p.isNew && f.key == "channel" {
				cur := p.buildRoute()
				ctVal := cur.ChatType
				if ctVal == "" {
					ctVal = "*"
				}
				p.buildAddFields(f.value(), ctVal, cur.PeerID, cur.AgentID)
				p.focus = 0
			}
			return t, nil
		}
		f.input.SetWidth(max(p.valueWidth(t.width, t.height)-1, 1))
		var cmd tea.Cmd
		f.input, cmd = f.input.Update(m)
		return t, cmd
	}
}

func (p *imRoutePage) handlePaste(t *TUI, m tea.PasteMsg) (tea.Model, tea.Cmd) {
	if p.busy || len(p.fields) == 0 {
		return t, nil
	}
	f := p.fields[p.focus]
	if f.isChoice() {
		return t, nil
	}
	f.input.SetWidth(max(p.valueWidth(t.width, t.height)-1, 1))
	return t, pasteIntoModalInput(&f.input, m)
}
