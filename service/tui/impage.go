package tui

import (
	"maps"
	"slices"
	"strings"

	"HyperBot/service/api"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	imFormBoxWidth    = 84
	imFormBoxHeight   = 22
	imFormMinTextW    = 30
	imFormLabelW      = 13
	imFormValueW      = 56
	imFormAddHint     = "←/→ switch type/toggle · tab/↑/↓ move · enter save & bind · esc back"
	imFormEditHint    = "←/→ switch type/toggle · tab/↑/↓ move · enter save · esc back"
	imFormRestartHint = "serve mode: allow_users hot-reloads; other changes require restarting serve"
)

var (
	imNameFieldSpec = configFieldSpec{key: api.IMFieldName, label: "Name", placeholder: "e.g. im-main (empty: auto)"}

	// fallbackIMFieldSpecs 仅在后端未下发 Fields 元数据时兜底通用字段。
	fallbackIMFieldSpecs = []configFieldSpec{
		{key: api.IMFieldAllowUsers, label: "Allow Users", placeholder: "user_id1, user_id2 (empty=reply id, *=all)", appendPaste: true},
		{key: api.IMFieldEnabled, label: "Enabled", choices: []string{"true", "false"}},
	}
)

func cloneIMFieldSpecs(fields []api.IMFieldSpec) []api.IMFieldSpec {
	if len(fields) == 0 {
		return nil
	}
	out := make([]api.IMFieldSpec, len(fields))
	for i, f := range fields {
		out[i] = f
		out[i].Choices = slices.Clone(f.Choices)
	}
	return out
}

func normalizeIMTypes(types []api.IMTypeSpec, ensureType string) []api.IMTypeSpec {
	out := make([]api.IMTypeSpec, 0, len(types)+1)
	seen := make(map[string]bool, len(types)+1)
	for _, ts := range types {
		t := strings.ToLower(strings.TrimSpace(ts.Type))
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		label := strings.TrimSpace(ts.DisplayName)
		if label == "" {
			label = t
		}
		out = append(out, api.IMTypeSpec{
			Type:          t,
			DisplayName:   label,
			SenderIDLabel: strings.TrimSpace(ts.SenderIDLabel),
			Fields:        cloneIMFieldSpecs(ts.Fields),
		})
	}
	if len(out) == 0 {
		out = append(out, api.IMTypeSpec{Type: api.IMPlatformQQ, DisplayName: "QQ Bot"})
		seen[api.IMPlatformQQ] = true
	}
	if extra := strings.ToLower(strings.TrimSpace(ensureType)); extra != "" && !seen[extra] {
		out = append(out, api.IMTypeSpec{Type: extra, DisplayName: extra})
	}
	return out
}

func imTypeChoices(types []api.IMTypeSpec) []string {
	choices := make([]string, len(types))
	for i, ts := range types {
		choices[i] = ts.Type
	}
	return choices
}

// imPage 维护 IM 渠道新增与编辑表单（完全按后端下发的 IMTypeSpec.Fields 动态渲染并保留草稿）。
type imPage struct {
	agentID      string
	channelName  string
	types        []api.IMTypeSpec
	currentType  string
	isNew        bool
	returnToList bool
	fields       []*configField
	draft        map[string]string
	focus        int
	errText      string
	visible      bool
	busy         bool
	vp           viewport.Model
}

func newIMPage() *imPage {
	p := &imPage{
		types:       normalizeIMTypes(nil, ""),
		currentType: api.IMPlatformQQ,
		draft:       make(map[string]string),
		vp:          NewPrettyViewport(0, 1),
	}
	p.rebuildFields()
	return p
}

func (p *imPage) fieldsForType(imType string) ([]configFieldSpec, map[string]string) {
	target := strings.ToLower(strings.TrimSpace(imType))
	for _, ts := range p.types {
		if ts.Type != target || len(ts.Fields) == 0 {
			continue
		}
		specs := make([]configFieldSpec, 0, len(ts.Fields))
		choiceDefaults := make(map[string]string)
		for _, f := range ts.Fields {
			specs = append(specs, configFieldSpec{
				key:         f.Key,
				label:       f.Label,
				placeholder: f.Placeholder,
				choices:     slices.Clone(f.Choices),
				appendPaste: f.AppendPaste,
			})
			if len(f.Choices) > 0 && strings.TrimSpace(f.Default) != "" {
				choiceDefaults[f.Key] = strings.TrimSpace(f.Default)
			}
		}
		return specs, choiceDefaults
	}
	return fallbackIMFieldSpecs, map[string]string{api.IMFieldEnabled: "true"}
}

func (p *imPage) typeFieldIndex() int {
	if p.isNew {
		return 1
	}
	return 0
}

func (p *imPage) rebuildFields() {
	var fields []*configField
	if p.isNew {
		fields = append(fields, newConfigField(imNameFieldSpec))
	}
	typeSpec := configFieldSpec{
		key:     api.IMFieldType,
		label:   "IM Type",
		choices: imTypeChoices(p.types),
	}
	fields = append(fields, newConfigField(typeSpec))
	specs, choiceDefaults := p.fieldsForType(p.currentType)
	for _, spec := range specs {
		fields = append(fields, newConfigField(spec))
	}

	for _, f := range fields {
		if f.isChoice() {
			target := p.draft[f.key]
			if f.key == api.IMFieldType {
				target = p.currentType
			} else if target == "" {
				target = choiceDefaults[f.key]
			}
			f.choiceIdx = 0
			for i, c := range f.choices {
				if c == target {
					f.choiceIdx = i
					break
				}
			}
			continue
		}
		f.input.Reset()
		f.input.SetValue(p.draft[f.key])
		f.input.Blur()
	}
	p.fields = fields
}

func (p *imPage) saveDraft() {
	if p.draft == nil {
		p.draft = make(map[string]string)
	}
	for _, f := range p.fields {
		p.draft[f.key] = f.value()
	}
}

func (p *imPage) rebuildForType(nextType string) {
	nextType = strings.ToLower(strings.TrimSpace(nextType))
	if nextType == "" || nextType == p.currentType {
		return
	}
	p.saveDraft()
	p.currentType = nextType
	p.draft[api.IMFieldType] = nextType
	p.rebuildFields()
	p.focus = p.typeFieldIndex()
}

func (p *imPage) openAdd(agentID string, types []api.IMTypeSpec, returnToList bool) {
	p.agentID = strings.TrimSpace(agentID)
	p.channelName = ""
	p.types = normalizeIMTypes(types, "")
	p.currentType = p.types[0].Type
	p.isNew = true
	p.returnToList = returnToList
	p.draft = map[string]string{
		api.IMFieldType:    p.currentType,
		api.IMFieldEnabled: "true",
	}
	// 仅对选择框应用默认值；文本输入（如 allow_users）保持为空以展示 placeholder 提示。
	_, choiceDefaults := p.fieldsForType(p.currentType)
	for k, v := range choiceDefaults {
		if p.draft[k] == "" {
			p.draft[k] = v
		}
	}
	p.errText = ""
	p.busy = false
	p.rebuildFields()
	p.focus = 0
	if len(p.fields) > 0 && !p.fields[0].isChoice() {
		p.fields[0].input.Focus()
	}
	p.visible = true
}

func (p *imPage) openEdit(agentID, name string, types []api.IMTypeSpec, prefill map[string]string, returnToList bool) {
	p.agentID = strings.TrimSpace(agentID)
	p.channelName = strings.TrimSpace(name)
	initialType := strings.ToLower(strings.TrimSpace(prefill[api.IMFieldType]))
	if initialType == "" && len(types) > 0 {
		initialType = strings.ToLower(strings.TrimSpace(types[0].Type))
	}
	if initialType == "" {
		initialType = api.IMPlatformQQ
	}
	p.types = normalizeIMTypes(types, initialType)
	p.currentType = initialType
	p.isNew = false
	p.returnToList = returnToList
	p.draft = maps.Clone(prefill)
	if p.draft == nil {
		p.draft = make(map[string]string)
	}
	p.draft[api.IMFieldType] = initialType
	if p.draft[api.IMFieldEnabled] == "" {
		p.draft[api.IMFieldEnabled] = "true"
	}
	p.errText = ""
	p.busy = false
	p.rebuildFields()
	p.focus = 0
	if len(p.fields) > 1 {
		p.focus = 1
	}
	if len(p.fields) > p.focus && !p.fields[p.focus].isChoice() {
		p.fields[p.focus].input.Focus()
	}
	p.visible = true
}

func (p *imPage) isVisible() bool { return p.visible }

func (p *imPage) boxSize() (int, int) { return imFormBoxWidth, imFormBoxHeight }

func (p *imPage) moveFocus(delta int) {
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

func (p *imPage) values() map[string]string {
	vals := make(map[string]string, len(p.fields))
	for _, f := range p.fields {
		vals[f.key] = f.value()
	}
	return vals
}

func (p *imPage) titleAndHint() (string, string) {
	if p.isNew {
		return "Add IM Channel", imFormAddHint
	}
	title := "Edit IM Channel"
	if p.channelName != "" {
		title = "Edit IM Channel · " + p.channelName
	}
	return title, imFormEditHint
}

func (p *imPage) valueWidth(termWidth, termHeight int) int {
	if termWidth <= 0 {
		termWidth = imFormBoxWidth
	}
	if termHeight <= 0 {
		termHeight = imFormBoxHeight
	}
	textW, _ := modalTextBounds(imFormBoxWidth, imFormBoxHeight, imFormMinTextW, termWidth, termHeight)
	return max(min(imFormValueW, textW-configFieldW-imFormLabelW-1), 10)
}

// View 渲染水平居中的 IM 渠道配置表单内容；终端过矮时经 viewport 垂直滚动以保证焦点字段可见。
func (p *imPage) View(termWidth, termHeight int) string {
	textW, textH := modalTextBounds(imFormBoxWidth, imFormBoxHeight, imFormMinTextW, termWidth, termHeight)
	valueW := p.valueWidth(termWidth, termHeight)

	title, hint := p.titleAndHint()
	styledTitle := lipgloss.NewStyle().Foreground(cFgBase).Bold(true).Render(title)
	lines := []string{styledTitle, ""}
	sepIdx := p.typeFieldIndex() + 1
	focusLine := 0
	for i, f := range p.fields {
		if i == sepIdx {
			lines = append(lines, "")
		}
		if i == p.focus {
			focusLine = len(lines)
		}
		label := padRightW(f.label, imFormLabelW)
		if i == p.focus {
			label = lipgloss.NewStyle().Foreground(cPrimary).Bold(true).Render("▶ " + label)
		} else {
			label = lipgloss.NewStyle().Foreground(cFgMuted).Render(strings.Repeat(" ", configFieldW) + label)
		}
		lines = append(lines, label+" "+f.viewValue(i == p.focus, valueW))
	}
	if p.errText != "" {
		lines = append(lines, "")
		lines = append(lines, renderModalError(p.errText, textW)...)
	}
	lines = append(lines, "",
		lipgloss.NewStyle().Foreground(cFgMuted).Render(hint),
		lipgloss.NewStyle().Foreground(cFgMostSubtle).Render(imFormRestartHint),
	)
	if len(lines) > textH {
		p.vp.SetWidth(textW)
		p.vp.SetHeight(textH)
		p.vp.SetContent(strings.Join(lines, "\n"))
		p.vp.EnsureVisible(focusLine, 0, 0)
		return p.vp.View()
	}
	return centerModalLines(lines, textW)
}

// handleKey 模态接管 IM 配置表单的焦点切换、类型切换、字段编辑与保存提交。
func (p *imPage) handleKey(t *TUI, m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := m.String()

	if p.busy {
		return busyModalKey(t, input)
	}

	switch input {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		returnBack := p.returnToList
		p.visible = false
		p.errText = ""
		p.returnToList = false
		if returnBack {
			t.openIMPicker()
		}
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
		vals := p.values()
		name := p.channelName
		if p.isNew {
			name = vals[api.IMFieldName]
		}
		return t, t.saveIMChannelCmd(p.agentID, name, vals, p.isNew)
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
			if f.key == api.IMFieldType {
				p.rebuildForType(f.value())
			}
			return t, nil
		}
		f.input.SetWidth(max(p.valueWidth(t.width, t.height)-1, 1))
		var cmd tea.Cmd
		f.input, cmd = f.input.Update(m)
		return t, cmd
	}
}

// handlePaste 对声明 appendPaste 的字段（如 Allow Users）保留现有内容并按光标插入，其余文本字段覆盖粘贴。
func (p *imPage) handlePaste(t *TUI, m tea.PasteMsg) (tea.Model, tea.Cmd) {
	if p.busy || len(p.fields) == 0 {
		return t, nil
	}
	f := p.fields[p.focus]
	if f.isChoice() {
		return t, nil
	}
	f.input.SetWidth(max(p.valueWidth(t.width, t.height)-1, 1))
	if f.appendPaste || f.key == api.IMFieldAllowUsers {
		var cmd tea.Cmd
		f.input, cmd = f.input.Update(m)
		return t, cmd
	}
	return t, pasteIntoModalInput(&f.input, m)
}
