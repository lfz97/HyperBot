package tui

import (
	"strings"

	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	modalRowPrefixW     = 2   // "▶ " / "  " 列宽
	modalInputInternalW = 512 // 远大于展示宽度，禁用 textinput 横滚并由渲染层截断
)

// modalOverlay 统一描述居中模态浮层的可见性、尺寸、渲染与按键/粘贴路由。
type modalOverlay interface {
	isVisible() bool
	isDismissible() bool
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
	return scrollList{vp: NewPrettyViewport(0, 1)}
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

func newModalTextInput(charLimit int) textinput.Model {
	input := textinput.New()
	input.SetVirtualCursor(false) // 隐藏自带光标，焦点由 ▶ 与配色指示
	input.Prompt = ""
	input.Placeholder = "" // 占位符由渲染层统一截断上色
	input.CharLimit = charLimit
	input.SetStyles(textinput.Styles{}) // 清除内置样式，由渲染层统一上色
	return input
}

// renderModalTextValue 截断并着色渲染表单输入框值（先截断再上色以免切开 ANSI 序列）。
func renderModalTextValue(input textinput.Model, placeholder string, focused bool, valueW int) string {
	if strings.TrimSpace(input.Value()) == "" {
		if placeholder == "" {
			return ""
		}
		ph, _ := truncateW(placeholder, valueW)
		return lipgloss.NewStyle().Foreground(cFgMostSubtle).Render(ph)
	}
	raw := strings.TrimRight(input.View(), " ")
	text, _ := truncateW(raw, valueW)
	color := cFgSubtle
	if focused {
		color = cFgBase
	}
	return lipgloss.NewStyle().Foreground(color).Render(text)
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
