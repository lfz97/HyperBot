package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	configBoxWidth     = 76
	configBoxHeight    = 22
	configMinTextW     = 30
	configTitleFirst   = "First Startup · Model Config"
	configTitleRuntime = "Model Config"
	configHintFirst    = "←/→ toggle · tab/↑/↓ switch · enter save & start · esc quit"
	configHintRuntime  = "←/→ toggle · tab/↑/↓ switch · enter save · esc close"
	configAdvancedHint = "advanced (auth_header / mcp / langfuse / agents / admin): .hyperbot/gateway.json"

	configLabelW    = 15
	configFieldW    = 2
	configValueW    = 46
	configInternalW = 512 // 远大于展示宽度，禁用 textinput 横滚并由 viewValue 截断
	configCharLimit = 512
)

// configFieldSpecs 定义配置页表单字段及 Tab 焦点顺序。
var configFieldSpecs = []struct {
	key         string
	label       string
	placeholder string
	choices     []string
}{
	{"model", "Model", "deepseek-reasoner", nil},
	{"baseurl", "Base URL", "https://api.deepseek.com", nil},
	{"apikey", "API Key", "sk-...", nil},
	{"apitype", "API Type", "", []string{"openai", "anthropic"}},
	{"contextwindow", "Context Window", "1000000", nil},
	{"reasoning_effort", "Reasoning", "low / medium / high / max (empty to omit)", nil},
	{"vision", "Vision", "", []string{"false", "true"}},
}

// configField 表示单个配置项（文本输入或二选一）。
type configField struct {
	key         string
	label       string
	placeholder string
	input       textinput.Model
	choices     []string
	choiceIdx   int
}

func (f *configField) isChoice() bool { return len(f.choices) > 0 }

func (f *configField) moveChoice(delta int) {
	f.choiceIdx = (f.choiceIdx + delta + len(f.choices)) % len(f.choices)
}

func (f *configField) value() string {
	if f.isChoice() {
		return f.choices[f.choiceIdx]
	}
	return f.input.Value()
}

// configPage 维护模型配置表单页状态与渲染（首次启动强制配置 / 运行期 /config 浮层共用）。
type configPage struct {
	fields      []*configField
	focus       int
	errText     string
	visible     bool
	busy        bool // 提交中：引擎装配期间忽略按键
	dismissible bool // false=首次启动强制配置（Esc 退出）；true=/config 浮层（Esc 关闭）
}

// newConfigPage 创建默认隐藏的常驻模型配置页。
func newConfigPage() *configPage {
	p := &configPage{visible: false}
	for _, spec := range configFieldSpecs {
		f := &configField{key: spec.key, label: spec.label, placeholder: spec.placeholder, choices: spec.choices}
		if !f.isChoice() {
			input := textinput.New()
			input.SetVirtualCursor(false) // 隐藏自带光标，焦点由 ▶ 与配色指示
			input.Prompt = ""
			input.Placeholder = "" // 占位符由 viewValue 统一截断渲染
			input.CharLimit = configCharLimit
			input.SetStyles(textinput.Styles{}) // 清除内置样式，由 viewValue 统一上色
			f.input = input
		}
		p.fields = append(p.fields, f)
	}
	return p
}

// open 清空旧状态、设置可关闭策略并灌入预填值后打开配置页。
func (p *configPage) open(prefill map[string]string, dismissible bool) {
	p.errText = ""
	p.focus = 0
	p.dismissible = dismissible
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
	if f := p.fields[0]; !f.isChoice() {
		f.input.Focus()
	}
	p.visible = true
}

func (p *configPage) isVisible() bool { return p != nil && p.visible }

// moveFocus 切换配置页焦点（刻意丢弃 Focus 返回的闪烁 cmd 以隐藏光标）。
func (p *configPage) moveFocus(delta int) {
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

// values 收集所有字段当前原始值映射。
func (p *configPage) values() map[string]string {
	vals := make(map[string]string, len(p.fields))
	for _, f := range p.fields {
		vals[f.key] = f.value()
	}
	return vals
}

// View 渲染水平居中的配置表单内容。
func (p *configPage) View(termWidth, termHeight int) string {
	boxW := min(configBoxWidth, termWidth)
	st := overlayBoxStyle.Width(boxW)
	textW := max(boxW-st.GetHorizontalFrameSize(), configMinTextW)
	valueW := max(min(configValueW, textW-configFieldW-configLabelW-1), 10)

	title := configTitleFirst
	hint := configHintFirst
	if p.dismissible {
		title = configTitleRuntime
		hint = configHintRuntime
	}
	lines := []string{title, ""}
	for i, f := range p.fields {
		// 放大内部宽度避免触发横滚；二选一项无 input 不可调用。
		if !f.isChoice() {
			f.input.SetWidth(configInternalW)
		}
		label := fmt.Sprintf("%-*s", configLabelW, f.label)
		if i == p.focus {
			label = lipgloss.NewStyle().Foreground(cPrimary).Bold(true).Render("▶ " + label)
		} else {
			label = lipgloss.NewStyle().Foreground(cFgMuted).Render(strings.Repeat(" ", configFieldW) + label)
		}
		lines = append(lines, label+" "+f.viewValue(i == p.focus, valueW))
	}
	if p.errText != "" {
		// 装配错误可能很长（模型/目录/SQLite 失败），按配置页宽度折行完整展示，
		// 而不是截成一行让用户看不到真正原因。续行悬挂缩进 2 列对齐 ✗ 之后。
		lines = append(lines, "")
		for i, ln := range strings.Split(wrapStatusText(p.errText, textW-2), "\n") {
			prefix := "  "
			if i == 0 {
				prefix = "✗ "
			}
			lines = append(lines, colorText(cError, prefix+ln))
		}
	}
	lines = append(lines, "",
		lipgloss.NewStyle().Foreground(cFgMuted).Render(hint),
		lipgloss.NewStyle().Foreground(cFgMostSubtle).Render(configAdvancedHint),
	)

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

// viewValue 截断并着色渲染字段值（先截断再上色以免切开 ANSI 序列）。
func (f *configField) viewValue(focused bool, valueW int) string {
	if f.isChoice() {
		parts := make([]string, 0, len(f.choices))
		for i, c := range f.choices {
			if i == f.choiceIdx {
				style := lipgloss.NewStyle().Foreground(cSuccess)
				if focused {
					style = style.Bold(true)
				}
				parts = append(parts, style.Render("● "+c))
			} else {
				parts = append(parts, lipgloss.NewStyle().Foreground(cFgMuted).Render("○ "+c))
			}
		}
		return strings.Join(parts, "   ")
	}

	if strings.TrimSpace(f.input.Value()) == "" {
		if f.placeholder == "" {
			return ""
		}
		ph, _ := truncateByWidth(f.placeholder, valueW)
		return lipgloss.NewStyle().Foreground(cFgMostSubtle).Render(ph)
	}

	raw := strings.TrimRight(f.input.View(), " ")
	text, _ := truncateByWidth(raw, valueW)
	color := cFgSubtle
	if focused {
		color = cFgBase
	}
	return lipgloss.NewStyle().Foreground(color).Render(text)
}

// configPageKeyHandler 模态接管配置页的焦点切换、字段编辑与保存提交。
func (t *TUI) configPageKeyHandler(m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := m.String()
	page := t.cfgPage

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
			return t, nil
		}
		return t, tea.Quit
	case "tab", "down":
		page.moveFocus(1)
		return t, nil
	case "shift+tab", "up":
		page.moveFocus(-1)
		return t, nil
	case "enter":
		page.busy = true
		page.errText = ""
		return t, t.updateConfigCmd(t.currentTarget().agentID, page.values())
	default:
		f := page.fields[page.focus]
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

// configPageView 返回配置页当前渲染视图，不可见时返回空串。
func (t *TUI) configPageView() string {
	if t.cfgPage == nil || !t.cfgPage.isVisible() {
		return ""
	}
	return t.cfgPage.View(t.width, t.height)
}
