package tui

import (
	"fmt"
	"strings"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	imFormBoxWidth    = 84
	imFormBoxHeight   = 20
	imFormMinTextW    = 30
	imFormLabelW      = 13
	imFormValueW      = 56
	imFormHint        = "←/→ toggle · tab/↑/↓ switch · enter save · esc back"
	imFormRestartHint = "serve mode: allow_users hot-reloads; other changes require restarting serve"
)

// imQQFieldSpecs 定义 QQ 官方 Bot 配置表单字段顺序（文本输入在前便于打开即输入，布尔开关放最后）。
var imQQFieldSpecs = []configFieldSpec{
	{api.IMFieldAppID, "App ID", "e.g. 102000001", nil},
	{api.IMFieldAppSecret, "App Secret", "secret or ${QQBOT_APP_SECRET}", nil},
	{api.IMFieldAllowUsers, "Allow Users", "openid1, openid2 (empty=reply openid, *=all)", nil},
	{api.IMFieldEnabled, "Enabled", "", []string{"true", "false"}},
}

func buildIMFields(platform string) []*configField {
	specs := imQQFieldSpecs
	if strings.ToLower(strings.TrimSpace(platform)) != api.IMPlatformQQ {
		return nil
	}
	fields := make([]*configField, 0, len(specs))
	for _, spec := range specs {
		fields = append(fields, newConfigField(spec))
	}
	return fields
}

// imPage 维护单个 Agent 的 IM 渠道配置/编辑表单状态与渲染（复用 configField）。
type imPage struct {
	agentID      string
	platform     string
	displayName  string
	editing      bool
	returnToList bool
	fields       []*configField
	focus        int
	errText      string
	visible      bool
	busy         bool
}

func newIMPage() *imPage {
	return &imPage{
		fields: buildIMFields(api.IMPlatformQQ),
	}
}

func (p *imPage) open(agentID, platform, displayName string, editing bool, prefill map[string]string, returnToList bool) {
	p.agentID = strings.TrimSpace(agentID)
	p.platform = strings.ToLower(strings.TrimSpace(platform))
	p.displayName = strings.TrimSpace(displayName)
	if p.displayName == "" {
		p.displayName = p.platform
	}
	p.editing = editing
	p.returnToList = returnToList
	p.fields = buildIMFields(p.platform)
	p.errText = ""
	p.busy = false
	p.focus = 0
	for _, f := range p.fields {
		if f.isChoice() {
			f.choiceIdx = 0
			for i, c := range f.choices {
				if c == prefill[f.key] {
					f.choiceIdx = i
					break
				}
			}
			continue
		}
		f.input.Reset()
		f.input.SetValue(prefill[f.key])
		f.input.Blur()
	}
	if len(p.fields) > 0 && !p.fields[0].isChoice() {
		p.fields[0].input.Focus()
	}
	p.visible = true
}

func (p *imPage) isVisible() bool { return p.visible }

func (p *imPage) isDismissible() bool { return true }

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

func (p *imPage) title() string {
	verb := "Configure IM"
	if p.editing {
		verb = "Edit IM"
	}
	return fmt.Sprintf("%s · %s (%s)", verb, p.displayName, p.agentID)
}

// View 渲染水平居中的 IM 渠道配置表单内容。
func (p *imPage) View(termWidth, termHeight int) string {
	textW, _ := modalTextBounds(imFormBoxWidth, imFormBoxHeight, imFormMinTextW, termWidth, termHeight)
	valueW := max(min(imFormValueW, textW-configFieldW-imFormLabelW-1), 10)

	styledTitle := lipgloss.NewStyle().Foreground(cFgBase).Bold(true).Render(p.title())
	lines := []string{styledTitle, ""}
	for i, f := range p.fields {
		if !f.isChoice() {
			f.input.SetWidth(modalInputInternalW)
		}
		label := fmt.Sprintf("%-*s", imFormLabelW, f.label)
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
		lipgloss.NewStyle().Foreground(cFgMuted).Render(imFormHint),
		lipgloss.NewStyle().Foreground(cFgMostSubtle).Render(imFormRestartHint),
	)
	return centerModalLines(lines, textW)
}

// handleKey 模态接管 IM 配置表单的焦点切换、字段编辑与保存提交。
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
		return t, t.saveIMChannelCmd(p.agentID, p.platform, p.values())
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
			}
			return t, nil
		}
		var cmd tea.Cmd
		f.input, cmd = f.input.Update(m)
		return t, cmd
	}
}

// handlePaste 在 Allow Users 字段保留现有内容并按光标插入，其余文本字段覆盖粘贴。
func (p *imPage) handlePaste(t *TUI, m tea.PasteMsg) (tea.Model, tea.Cmd) {
	if p.busy || len(p.fields) == 0 {
		return t, nil
	}
	f := p.fields[p.focus]
	if f.isChoice() {
		return t, nil
	}
	if f.key == api.IMFieldAllowUsers {
		var cmd tea.Cmd
		f.input, cmd = f.input.Update(m)
		return t, cmd
	}
	return t, pasteIntoModalInput(&f.input, m)
}
