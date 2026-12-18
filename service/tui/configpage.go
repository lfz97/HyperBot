package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	configBoxWidth     = 84
	configBoxHeight    = 26
	configMinTextW     = 30
	configTitleFirst   = "First Startup · Model Config"
	configTitleAdd     = "Add Model"
	configTitleRuntime = "Model Config"
	configHintFirst    = "←/→ toggle · tab/↑/↓ switch · enter save & start · esc quit"
	configHintAdd      = "←/→ toggle · tab/↑/↓ switch · enter save & switch · esc back"
	configHintEdit     = "←/→ toggle · tab/↑/↓ switch · enter save · esc back"
	configHintRuntime  = "←/→ toggle · tab/↑/↓ switch · enter save · esc close"
	configAdvancedHint = "advanced (auth_header/langfuse/mcp): gateway.json & agents/<id>/agent.json"

	configLabelW    = 15
	configFieldW    = 2
	configValueW    = 54
	configInternalW = 512 // 远大于展示宽度，禁用 textinput 横滚并由 viewValue 截断
	configCharLimit = 512
)

type configPageMode int

const (
	configModeFirst configPageMode = iota
	configModeAdd
	configModeEdit
)

type configFieldSpec struct {
	key         string
	label       string
	placeholder string
	choices     []string
}

var presetFieldSpec = configFieldSpec{"preset", "Preset", "e.g. claude", nil}

// configFieldSpecs 定义模型核心配置表单字段及 Tab 焦点顺序。
var configFieldSpecs = []configFieldSpec{
	{"model", "Model", "deepseek-reasoner", nil},
	{"baseurl", "Base URL", "https://api.deepseek.com", nil},
	{"apikey", "API Key", "sk-...", nil},
	{"apitype", "API Type", "", []string{"openai", "anthropic"}},
	{"contextwindow", "Context Window", "1000000", nil},
	{"reasoning_effort", "Reasoning", "low/medium/high/xhigh/max (empty to omit)", nil},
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

func newConfigField(spec configFieldSpec) *configField {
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
	return f
}

func buildConfigFields(includePreset bool) []*configField {
	n := len(configFieldSpecs)
	if includePreset {
		n++
	}
	fields := make([]*configField, 0, n)
	if includePreset {
		fields = append(fields, newConfigField(presetFieldSpec))
	}
	for _, spec := range configFieldSpecs {
		fields = append(fields, newConfigField(spec))
	}
	return fields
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

// configPage 维护模型配置表单页状态与渲染（首次启动强制配置 / /model 新增与编辑浮层共用）。
type configPage struct {
	fields         []*configField
	focus          int
	errText        string
	visible        bool
	busy           bool // 提交中：引擎装配/保存期间忽略按键
	dismissible    bool // false=首次启动强制配置（Esc 退出）；true=运行期浮层（Esc 返回或关闭）
	mode           configPageMode
	preset         string // configModeEdit 正在编辑的预设名
	returnToModels bool   // true=按 Esc 退回 /model 选择浮层
}

// newConfigPage 创建默认隐藏的常驻模型配置页。
func newConfigPage() *configPage {
	return &configPage{
		fields:  buildConfigFields(false),
		visible: false,
	}
}

func (p *configPage) loadFields(includePreset bool, prefill map[string]string) {
	p.fields = buildConfigFields(includePreset)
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
}

// open 清空旧状态、设置可关闭策略并灌入预填值后打开配置页（用于首次启动强制配置）。
func (p *configPage) open(prefill map[string]string, dismissible bool) {
	p.dismissible = dismissible
	p.preset = ""
	p.returnToModels = false
	if dismissible {
		p.mode = configModeEdit
	} else {
		p.mode = configModeFirst
	}
	p.loadFields(false, prefill)
	p.visible = true
}

// openAdd 以新增模型预设模式打开表单（8 字段，顶部包含 Preset 别名，保存后自动切换）。
func (p *configPage) openAdd(returnToModels bool) {
	p.dismissible = true
	p.mode = configModeAdd
	p.preset = ""
	p.returnToModels = returnToModels
	p.loadFields(true, map[string]string{
		"apitype":       "openai",
		"contextwindow": "128000",
		"vision":        "false",
	})
	p.visible = true
}

// openEdit 以编辑已有模型预设模式打开表单（7 字段，标题展示预设名）。
func (p *configPage) openEdit(preset string, prefill map[string]string, returnToModels bool) {
	p.dismissible = true
	p.mode = configModeEdit
	p.preset = strings.TrimSpace(preset)
	p.returnToModels = returnToModels
	p.loadFields(false, prefill)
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

func (p *configPage) titleAndHint() (string, string) {
	switch p.mode {
	case configModeAdd:
		return configTitleAdd, configHintAdd
	case configModeEdit:
		title := configTitleRuntime
		if p.preset != "" {
			title = "Edit Model · " + p.preset
		}
		hint := configHintRuntime
		if p.returnToModels {
			hint = configHintEdit
		}
		return title, hint
	default:
		if p.dismissible {
			return configTitleRuntime, configHintRuntime
		}
		return configTitleFirst, configHintFirst
	}
}

// View 渲染水平居中的配置表单内容。
func (p *configPage) View(termWidth, termHeight int) string {
	boxW := min(configBoxWidth, termWidth)
	st := overlayBoxStyle.Width(boxW)
	textW := max(boxW-st.GetHorizontalFrameSize(), configMinTextW)
	valueW := max(min(configValueW, textW-configFieldW-configLabelW-1), 10)

	title, hint := p.titleAndHint()
	styledTitle := lipgloss.NewStyle().Foreground(cFgBase).Bold(true).Render(title)
	lines := []string{styledTitle, ""}
	for i, f := range p.fields {
		// 核心连接项与能力参数项之间留 1 行空行，方便扫视。
		if f.key == "contextwindow" {
			lines = append(lines, "")
		}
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
			returnBack := page.returnToModels
			page.visible = false
			page.errText = ""
			page.returnToModels = false
			if returnBack {
				t.openModelPicker()
			}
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
		vals := page.values()
		switch page.mode {
		case configModeAdd:
			return t, t.saveModelPresetCmd(t.currentTarget().agentID, vals["preset"], vals, true)
		case configModeEdit:
			if page.preset != "" {
				return t, t.saveModelPresetCmd(t.currentTarget().agentID, page.preset, vals, false)
			}
			return t, t.updateConfigCmd(t.currentTarget().agentID, vals)
		default:
			return t, t.updateConfigCmd(t.currentTarget().agentID, vals)
		}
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
