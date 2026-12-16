package tui

import (
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	agentCreateBoxWidth        = 58
	agentCreateBoxHeight       = 14
	agentCreateMinTextW        = 28
	agentCreateCharLimit       = 64
	agentCreateValueW          = 36
	agentCreateTitle           = "Create First Agent"
	agentCreateSubtitle        = "No agents configured yet. Enter a name to create one."
	agentCreateHint            = "enter create · esc / ctrl+c quit"
	agentCreateTitleRuntime    = "Add Agent"
	agentCreateSubtitleRuntime = "Enter a name for the new agent."
	agentCreateHintRuntime     = "enter create · esc cancel"
)

// agentCreatePage 维护 0-Agent 启动引导与运行期 /add-agent 的命名创建浮层状态与渲染。
type agentCreatePage struct {
	input       textinput.Model
	visible     bool
	busy        bool
	dismissible bool
	errText     string
}

// newAgentCreatePage 创建默认隐藏的 Agent 命名创建浮层。
func newAgentCreatePage() *agentCreatePage {
	input := textinput.New()
	input.SetVirtualCursor(false)
	input.Prompt = ""
	input.Placeholder = ""
	input.CharLimit = agentCreateCharLimit
	input.SetStyles(textinput.Styles{})
	return &agentCreatePage{input: input}
}

func (p *agentCreatePage) isVisible() bool {
	return p != nil && p.visible
}

func (p *agentCreatePage) open(dismissible bool) {
	if p == nil {
		return
	}
	p.visible = true
	p.busy = false
	p.dismissible = dismissible
	p.errText = ""
	p.input.Reset()
	p.input.Focus()
}

// View 渲染水平居中的 Agent 创建表单内容。
func (p *agentCreatePage) View(termWidth, termHeight int) string {
	boxW := min(agentCreateBoxWidth, termWidth)
	st := overlayBoxStyle.Width(boxW)
	textW := max(boxW-st.GetHorizontalFrameSize(), agentCreateMinTextW)
	valueW := max(min(agentCreateValueW, textW-8), 10)

	p.input.SetWidth(configInternalW)

	title := agentCreateTitle
	subtitle := agentCreateSubtitle
	if p.dismissible {
		title = agentCreateTitleRuntime
		subtitle = agentCreateSubtitleRuntime
	}

	lines := []string{title, ""}
	for _, ln := range strings.Split(wrapStatusText(subtitle, textW), "\n") {
		lines = append(lines, lipgloss.NewStyle().Foreground(cFgMuted).Render(ln))
	}
	lines = append(lines, "")

	label := lipgloss.NewStyle().Foreground(cPrimary).Bold(true).Render("▶ Name ")
	var val string
	if strings.TrimSpace(p.input.Value()) == "" {
		ph, _ := truncateByWidth("e.g. Research Bot", valueW)
		val = lipgloss.NewStyle().Foreground(cFgMostSubtle).Render(ph)
	} else {
		raw := strings.TrimRight(p.input.View(), " ")
		text, _ := truncateByWidth(raw, valueW)
		val = lipgloss.NewStyle().Foreground(cFgBase).Render(text)
	}
	lines = append(lines, label+val)

	if p.busy {
		lines = append(lines, "", colorText(cFgMuted, "Creating agent..."))
	} else if p.errText != "" {
		lines = append(lines, "")
		for i, ln := range strings.Split(wrapStatusText(p.errText, textW-2), "\n") {
			prefix := "  "
			if i == 0 {
				prefix = "✗ "
			}
			lines = append(lines, colorText(cError, prefix+ln))
		}
	}

	hint := agentCreateHint
	if p.dismissible {
		hint = agentCreateHintRuntime
	}
	lines = append(lines, "", lipgloss.NewStyle().Foreground(cFgMuted).Render(hint))

	maxW := 0
	for _, ln := range lines {
		maxW = max(maxW, lipgloss.Width(ln))
	}
	pad := strings.Repeat(" ", max(0, (textW-maxW)/2))
	var b strings.Builder
	for _, ln := range lines {
		b.WriteString(pad + ln + "\n")
	}
	return b.String()
}

// agentCreateKeyHandler 模态接管 Agent 命名创建浮层的输入、提交与关闭/退出。
func (t *TUI) agentCreateKeyHandler(m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := m.String()
	page := t.agentCreate

	if page.busy {
		if input == "ctrl+c" {
			return t, tea.Quit
		}
		return t, nil
	}

	switch input {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		if page.dismissible {
			page.visible = false
			page.errText = ""
			page.input.Blur()
			return t, nil
		}
		return t, tea.Quit
	case "enter":
		name := strings.TrimSpace(page.input.Value())
		if name == "" {
			page.errText = "agent name is required"
			return t, nil
		}
		page.busy = true
		page.errText = ""
		return t, t.createAgentCmd(name)
	default:
		var cmd tea.Cmd
		page.input, cmd = page.input.Update(m)
		return t, cmd
	}
}
