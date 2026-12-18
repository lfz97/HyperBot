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
	agentCreateHintBack        = "enter create · esc back"
)

// agentCreatePage 维护 0-Agent 启动引导与 /agent 中 "+ Add agent" 的命名创建浮层状态与渲染。
type agentCreatePage struct {
	input          textinput.Model
	visible        bool
	busy           bool
	dismissible    bool
	returnToAgents bool // true=按 Esc 退回 /agent 选择浮层（含启动选择器的不可取消模式）
	errText        string
}

// newAgentCreatePage 创建默认隐藏的 Agent 命名创建浮层。
func newAgentCreatePage() *agentCreatePage {
	return &agentCreatePage{input: newModalTextInput(agentCreateCharLimit)}
}

func (p *agentCreatePage) isVisible() bool { return p.visible }

func (p *agentCreatePage) isDismissible() bool { return p.dismissible }

func (p *agentCreatePage) boxSize() (int, int) { return agentCreateBoxWidth, agentCreateBoxHeight }

func (p *agentCreatePage) open(dismissible, returnToAgents bool) {
	p.visible = true
	p.busy = false
	p.dismissible = dismissible
	p.returnToAgents = returnToAgents
	p.errText = ""
	p.input.Reset()
	p.input.Focus()
}

// View 渲染水平居中的 Agent 创建表单内容。
func (p *agentCreatePage) View(termWidth, termHeight int) string {
	textW, _ := modalTextBounds(agentCreateBoxWidth, agentCreateBoxHeight, agentCreateMinTextW, termWidth, termHeight)
	valueW := max(min(agentCreateValueW, textW-8), 10)

	p.input.SetWidth(modalInputInternalW)

	title := agentCreateTitle
	subtitle := agentCreateSubtitle
	hint := agentCreateHint
	if p.dismissible || p.returnToAgents {
		title = agentCreateTitleRuntime
		subtitle = agentCreateSubtitleRuntime
		if p.returnToAgents {
			hint = agentCreateHintBack
		} else {
			hint = agentCreateHintRuntime
		}
	}

	lines := []string{title, ""}
	for _, ln := range strings.Split(wrapStatusText(subtitle, textW), "\n") {
		lines = append(lines, lipgloss.NewStyle().Foreground(cFgMuted).Render(ln))
	}
	lines = append(lines, "")

	label := lipgloss.NewStyle().Foreground(cPrimary).Bold(true).Render("▶ Name ")
	val := renderModalTextValue(p.input, "e.g. Research Bot", true, valueW)
	lines = append(lines, label+val)

	if p.busy {
		lines = append(lines, "", colorText(cFgMuted, "Creating agent..."))
	} else if p.errText != "" {
		lines = append(lines, "")
		lines = append(lines, renderModalError(p.errText, textW)...)
	}

	lines = append(lines, "", lipgloss.NewStyle().Foreground(cFgMuted).Render(hint))

	return centerModalLines(lines, textW)
}

// handleKey 模态接管 Agent 命名创建浮层的输入、提交与关闭/返回/退出。
func (p *agentCreatePage) handleKey(t *TUI, m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := m.String()

	if p.busy {
		return busyModalKey(t, input)
	}

	switch input {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		if p.returnToAgents || p.dismissible {
			returnBack := p.returnToAgents
			wasDismissible := p.dismissible
			p.visible = false
			p.errText = ""
			p.returnToAgents = false
			p.input.Blur()
			if returnBack {
				if wasDismissible {
					t.openAgentPicker()
				} else {
					t.openStartupAgentPicker()
				}
			}
			return t, nil
		}
		return t, tea.Quit
	case "enter":
		name := strings.TrimSpace(p.input.Value())
		if name == "" {
			p.errText = "agent name is required"
			return t, nil
		}
		p.busy = true
		p.errText = ""
		return t, t.createAgentCmd(name)
	default:
		var cmd tea.Cmd
		p.input, cmd = p.input.Update(m)
		return t, cmd
	}
}

func (p *agentCreatePage) handlePaste(t *TUI, m tea.PasteMsg) (tea.Model, tea.Cmd) {
	if p.busy {
		return t, nil
	}
	return t, pasteIntoModalInput(&p.input, m)
}
