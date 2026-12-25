package tui

import (
	"strings"

	"HyperBot/service/api"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	modelPageBoxWidth      = 84
	modelPageBoxHeight     = 26
	modelPageMinTextW      = 30
	modelPageTitleAdd      = "Add Model"
	modelPageHintAdd       = "←/→ toggle · tab/↑/↓ switch · enter save & switch · esc back"
	modelPageHintAddClose  = "←/→ toggle · tab/↑/↓ switch · enter save · esc close"
	modelPageHintEdit      = "←/→ toggle · tab/↑/↓ switch · enter save · esc back"
	modelPageHintEditClose = "←/→ toggle · tab/↑/↓ switch · enter save · esc close"
	modelPageAdvancedHint  = "advanced (auth_header/langfuse/mcp): gateway.json & agents/<id>/agent.json"

	modelPageLabelW = 15
	modelPageValueW = 54
)

type modelPageMode int

const (
	modelPageModeAdd modelPageMode = iota
	modelPageModeEdit
)

var modelPresetFieldSpec = modalFormFieldSpec{api.ModelFieldPreset, "Preset", "e.g. claude", nil, false}

// modelPageFieldSpecs 定义模型核心配置表单字段及 Tab 焦点顺序。
var modelPageFieldSpecs = []modalFormFieldSpec{
	{api.ModelFieldModel, "Model", "deepseek-reasoner", nil, false},
	{api.ModelFieldBaseURL, "Base URL", "https://api.deepseek.com", nil, false},
	{api.ModelFieldAPIKey, "API Key", "sk-...", nil, false},
	{api.ModelFieldAPIType, "API Type", "", []string{"openai", "anthropic"}, false},
	{api.ModelFieldContextWindow, "Context Window", "1000000", nil, false},
	{api.ModelFieldReasoningEffort, "Reasoning", "low/medium/high/xhigh/max (empty to omit)", nil, false},
	{api.ModelFieldVision, "Vision", "", []string{"false", "true"}, false},
}

func buildModelPageFields(includePreset bool) []*modalFormField {
	n := len(modelPageFieldSpecs)
	if includePreset {
		n++
	}
	fields := make([]*modalFormField, 0, n)
	if includePreset {
		fields = append(fields, newModalFormField(modelPresetFieldSpec))
	}
	for _, spec := range modelPageFieldSpecs {
		fields = append(fields, newModalFormField(spec))
	}
	return fields
}

// modelPage 维护模型配置表单页状态与渲染（首次无模型引导与 /model 新增/编辑浮层共用）。
type modelPage struct {
	fields         []*modalFormField
	focus          int
	errText        string
	visible        bool
	busy           bool // 提交中：引擎装配/保存期间忽略按键
	mode           modelPageMode
	preset         string // modelPageModeEdit 正在编辑的预设名
	returnToModels bool   // true=按 Esc 退回 /model 选择浮层
	vp             viewport.Model
}

// newModelPage 创建默认隐藏的常驻模型配置页。
func newModelPage() *modelPage {
	return &modelPage{
		fields:  buildModelPageFields(false),
		visible: false,
		vp:      newViewport(0, 1),
	}
}

func (p *modelPage) loadFields(includePreset bool, prefill map[string]string) {
	p.fields = buildModelPageFields(includePreset)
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

// openAdd 以新增模型预设模式打开表单（8 字段，顶部包含 Preset 别名，保存后自动切换）。
func (p *modelPage) openAdd(returnToModels bool) {
	p.openAddWithPreset("", returnToModels)
}

// openAddWithPreset 以新增模型预设模式打开表单，可选预填 Preset 别名（如首启默认 "default"）。
func (p *modelPage) openAddWithPreset(defaultPreset string, returnToModels bool) {
	p.mode = modelPageModeAdd
	p.preset = ""
	p.returnToModels = returnToModels
	prefill := map[string]string{
		api.ModelFieldAPIType:       "openai",
		api.ModelFieldContextWindow: "128000",
		api.ModelFieldVision:        "false",
	}
	if name := strings.TrimSpace(defaultPreset); name != "" {
		prefill[api.ModelFieldPreset] = name
	}
	p.loadFields(true, prefill)
	p.visible = true
}

// openEdit 以编辑已有模型预设模式打开表单（7 字段，标题展示预设名）。
func (p *modelPage) openEdit(preset string, prefill map[string]string, returnToModels bool) {
	p.mode = modelPageModeEdit
	p.preset = strings.TrimSpace(preset)
	p.returnToModels = returnToModels
	p.loadFields(false, prefill)
	p.visible = true
}

func (p *modelPage) isVisible() bool { return p.visible }

func (p *modelPage) boxSize() (int, int) { return modelPageBoxWidth, modelPageBoxHeight }

// moveFocus 切换配置页焦点（刻意丢弃 Focus 返回的闪烁 cmd 以隐藏光标）。
func (p *modelPage) moveFocus(delta int) {
	if old := p.fields[p.focus]; !old.isChoice() {
		old.input.Blur()
	}
	p.focus = (p.focus + delta + len(p.fields)) % len(p.fields)
	if f := p.fields[p.focus]; !f.isChoice() {
		f.input.Focus()
	}
}

// values 收集所有字段当前原始值映射。
func (p *modelPage) values() map[string]string {
	fields := make(map[string]string, len(p.fields))
	for _, f := range p.fields {
		fields[f.key] = f.value()
	}
	return fields
}

func (p *modelPage) titleAndHint() (string, string) {
	switch p.mode {
	case modelPageModeEdit:
		title := "Edit Model"
		if p.preset != "" {
			title = "Edit Model · " + p.preset
		}
		if p.returnToModels {
			return title, modelPageHintEdit
		}
		return title, modelPageHintEditClose
	default:
		if p.returnToModels {
			return modelPageTitleAdd, modelPageHintAdd
		}
		return modelPageTitleAdd, modelPageHintAddClose
	}
}

func (p *modelPage) valueWidth(termWidth, termHeight int) int {
	return modalFormValueWidth(modelPageBoxWidth, modelPageBoxHeight, modelPageMinTextW, modelPageLabelW, modelPageValueW, termWidth, termHeight)
}

// View 渲染水平居中的配置表单内容；终端过矮时经 viewport 垂直滚动以保证焦点字段可见。
func (p *modelPage) View(termWidth, termHeight int) string {
	textW, textH := modalTextBounds(modelPageBoxWidth, modelPageBoxHeight, modelPageMinTextW, termWidth, termHeight)
	valueW := p.valueWidth(termWidth, termHeight)

	title, hint := p.titleAndHint()
	styledTitle := lipgloss.NewStyle().Foreground(cFgBase).Bold(true).Render(title)
	lines := []string{styledTitle, ""}
	focusLine := 0
	for i, f := range p.fields {
		// 核心连接项与能力参数项之间留 1 行空行，方便扫视。
		if f.key == api.ModelFieldContextWindow {
			lines = append(lines, "")
		}
		if i == p.focus {
			focusLine = len(lines)
		}
		label := padRightW(f.label, modelPageLabelW)
		if i == p.focus {
			label = lipgloss.NewStyle().Foreground(cPrimary).Bold(true).Render("▶ " + label)
		} else {
			label = lipgloss.NewStyle().Foreground(cFgMuted).Render(strings.Repeat(" ", modalRowPrefixW) + label)
		}
		lines = append(lines, label+" "+f.viewValue(i == p.focus, valueW))
	}
	if p.errText != "" {
		// 装配错误可能很长（模型/目录/SQLite 失败），按配置页宽度折行完整展示，
		// 而不是截成一行让用户看不到真正原因。续行悬挂缩进 2 列对齐 ✗ 之后。
		lines = append(lines, "")
		lines = append(lines, renderModalError(p.errText, textW)...)
	}
	lines = append(lines, "",
		lipgloss.NewStyle().Foreground(cFgMuted).Render(hint),
		lipgloss.NewStyle().Foreground(cFgMostSubtle).Render(modelPageAdvancedHint),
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

// handleKey 模态接管配置页的焦点切换、字段编辑与保存提交。
func (p *modelPage) handleKey(t *TUI, m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := m.String()

	if p.busy {
		return busyModalKey(t, input)
	}

	switch input {
	case "ctrl+c":
		return t, tea.Quit
	case "esc":
		returnBack := p.returnToModels
		p.visible = false
		p.errText = ""
		p.returnToModels = false
		if returnBack {
			t.openModelPicker()
		} else if !t.client.Bootstrap().HasModels {
			t.setLocalNotice(api.NoticeWarning, api.NoticeCodeNoModelConfigured, nil)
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
		fields := p.values()
		if p.mode == modelPageModeEdit {
			return t, t.saveModelPresetCmd(t.currentTarget().AgentID, p.preset, fields, false)
		}
		return t, t.saveModelPresetCmd(t.currentTarget().AgentID, fields[api.ModelFieldPreset], fields, true)
	default:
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
		f.input.SetWidth(max(p.valueWidth(t.width, t.height)-1, 1))
		var cmd tea.Cmd
		f.input, cmd = f.input.Update(m)
		return t, cmd
	}
}

// handlePaste 在非提交态且焦点位于文本字段时清空预填值并粘贴覆盖。
func (p *modelPage) handlePaste(t *TUI, m tea.PasteMsg) (tea.Model, tea.Cmd) {
	if p.busy {
		return t, nil
	}
	if f := p.fields[p.focus]; !f.isChoice() {
		f.input.SetWidth(max(p.valueWidth(t.width, t.height)-1, 1))
		return t, pasteIntoModalInput(&f.input, m)
	}
	return t, nil
}
