package tui

import (
	"strings"

	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const modalRowPrefixW = 2 // "▶ " / "  " 列宽

// modalOverlay 统一描述居中模态浮层的可见性、尺寸、渲染与按键/粘贴路由。
type modalOverlay interface {
	isVisible() bool
	boxSize() (int, int)
	View(termWidth, termHeight int) string
	handleKey(t *TUI, m tea.KeyPressMsg) (tea.Model, tea.Cmd)
	handlePaste(t *TUI, m tea.PasteMsg) (tea.Model, tea.Cmd)
}

func (t *TUI) activeModal() modalOverlay {
	for _, m := range t.modals {
		if m.isVisible() {
			return m
		}
	}
	return nil
}

// modalTextBounds 扣除浮层边框与内边距后返回内容区可用宽高。
func modalTextBounds(maxW, maxH, minTextW, termW, termH int) (textW, textH int) {
	boxW := min(maxW, termW)
	boxH := min(maxH, termH)
	textW = max(boxW-overlayBoxStyle.GetHorizontalFrameSize(), minTextW)
	textH = max(1, boxH-overlayBoxStyle.GetVerticalFrameSize())
	return textW, textH
}

// scrollList 封装列表型浮层共享的选中索引、视口滚动与循环移动。
type scrollList struct {
	index int
	vp    viewport.Model
}

func newScrollList() scrollList {
	return scrollList{vp: newViewport(0, 1)}
}

func (l *scrollList) moveUp(n int) {
	if n <= 0 {
		return
	}
	l.index = (l.index - 1 + n) % n
}

func (l *scrollList) moveDown(n int) {
	if n <= 0 {
		return
	}
	l.index = (l.index + 1) % n
}

func (l *scrollList) renderViewport(textW, textH, contentH, focusLine int, content string) string {
	// vp 高度不超过盒子文本区，因 lipgloss Height 为最小高度且不自动截断。
	l.vp.SetWidth(textW)
	l.vp.SetHeight(min(contentH, textH))
	l.vp.SetContent(content)
	l.vp.EnsureVisible(focusLine, 0, 0)
	return l.vp.View()
}

func renderSelectableRow(line string, selected bool) string {
	if selected {
		// Render 后再由调用方拼换行，避免样式污染行尾。
		return "▶ " + selectedItemStyle.Render(line)
	}
	return "  " + line
}

// busyModalKey 在异步提交期间拦截除 ctrl+c 外的所有按键（包括 esc）。
func busyModalKey(t *TUI, input string) (tea.Model, tea.Cmd) {
	if input == "ctrl+c" {
		return t, tea.Quit
	}
	return t, nil
}

const modalFormCharLimit = 512

// modalFormFieldSpec 描述模态表单中单个配置字段的静态元数据。
type modalFormFieldSpec struct {
	key         string
	label       string
	placeholder string
	choices     []string
	appendPaste bool
}

// modalFormField 表示模态表单中的单个配置项（文本输入或选项切换）。
type modalFormField struct {
	key         string
	label       string
	placeholder string
	input       textinput.Model
	choices     []string
	choiceIdx   int
	appendPaste bool
}

func newModalFormField(spec modalFormFieldSpec) *modalFormField {
	f := &modalFormField{
		key:         spec.key,
		label:       spec.label,
		placeholder: spec.placeholder,
		choices:     spec.choices,
		appendPaste: spec.appendPaste,
	}
	if !f.isChoice() {
		f.input = newModalTextInput(modalFormCharLimit)
	}
	return f
}

func (f *modalFormField) isChoice() bool { return len(f.choices) > 0 }

func (f *modalFormField) moveChoice(delta int) {
	f.choiceIdx = (f.choiceIdx + delta + len(f.choices)) % len(f.choices)
}

func (f *modalFormField) value() string {
	if f.isChoice() {
		return f.choices[f.choiceIdx]
	}
	return f.input.Value()
}

// viewValue 按真实宽度渲染字段值（文本输入框保留 1 列虚拟光标，支持长文本横滚）。
func (f *modalFormField) viewValue(focused bool, valueW int) string {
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

	return renderModalTextValue(&f.input, f.placeholder, focused, valueW)
}

// modalFormValueWidth 计算模态表单值列可用宽度（扣除前缀列宽、标签列宽与中间空格）。
func modalFormValueWidth(boxW, boxH, minTextW, labelW, maxValueW, termWidth, termHeight int) int {
	if termWidth <= 0 {
		termWidth = boxW
	}
	if termHeight <= 0 {
		termHeight = boxH
	}
	textW, _ := modalTextBounds(boxW, boxH, minTextW, termWidth, termHeight)
	return max(min(maxValueW, textW-modalRowPrefixW-labelW-1), 10)
}

func newModalTextInput(charLimit int) textinput.Model {
	input := textinput.New()
	input.SetVirtualCursor(true)
	input.Prompt = ""
	input.CharLimit = charLimit
	styles := textinput.DefaultDarkStyles()
	styles.Focused.Text = lipgloss.NewStyle().Foreground(cFgBase)
	styles.Focused.Placeholder = lipgloss.NewStyle().Foreground(cFgMostSubtle)
	styles.Blurred.Text = lipgloss.NewStyle().Foreground(cFgSubtle)
	styles.Blurred.Placeholder = lipgloss.NewStyle().Foreground(cFgMostSubtle)
	styles.Cursor.Color = cPrimary
	styles.Cursor.Blink = false
	input.SetStyles(styles)
	input.SetWidth(40)
	return input
}

// renderModalTextValue 以真实展示宽度渲染表单输入框（保留 1 列给行尾虚拟光标，支持长文本横滚与光标定位）。
func renderModalTextValue(input *textinput.Model, placeholder string, focused bool, valueW int) string {
	ph := ""
	if placeholder != "" {
		ph, _ = truncateW(placeholder, valueW)
	}
	input.Placeholder = ph
	input.SetWidth(max(valueW-1, 1))
	if !focused && strings.TrimSpace(input.Value()) == "" {
		if ph == "" {
			return ""
		}
		return lipgloss.NewStyle().Foreground(cFgMostSubtle).Render(ph)
	}
	return strings.TrimRight(input.View(), " ")
}

func centerModalLines(lines []string, textW int) string {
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

func pasteIntoModalInput(input *textinput.Model, m tea.PasteMsg) tea.Cmd {
	var cmd tea.Cmd
	input.Reset()
	*input, cmd = input.Update(m)
	return cmd
}
