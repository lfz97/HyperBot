package tui

import (
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	slashBoxWidth  = 100
	slashBoxHeight = 20

	slashMinTextWidth = 10
	slashTitle        = "Commands  (↑/↓ select · enter complete · esc dismiss)"
)

// slashTextSize 扣除浮层边框与内边距后返回内容区可用宽高。
func slashTextSize(boxW, boxH int) (textW, textH int) {
	st := overlayBoxStyle.Width(boxW).Height(boxH)
	return boxW - st.GetHorizontalFrameSize(), boxH - st.GetVerticalFrameSize()
}

// slashPopup 管理斜杠命令补全浮层的候选列表与可见性。
type slashPopup struct {
	items   [][2]string
	index   int
	visible bool
	vp      viewport.Model
}

func newSlashPopup() *slashPopup { return &slashPopup{vp: NewPrettyViewport(0, 1)} }

// View 渲染带滚动跟随的斜杠命令补全列表。
func (s *slashPopup) View(termWidth, termHeight int) string {
	boxW := min(slashBoxWidth, termWidth)
	boxH := min(slashBoxHeight, termHeight)
	textW, textH := slashTextSize(boxW, boxH)
	textW = max(textW, slashMinTextWidth)

	contentH := len(s.items) + titleHeight
	vpH := min(contentH, textH)

	// vp 高度不超过盒子文本区，因 lipgloss Height 为最小高度且不自动截断。
	s.vp.SetWidth(textW)
	s.vp.SetHeight(vpH)
	s.vp.SetContent(slashTitle + strings.Repeat("\n", titleHeight) + s.renderItems())
	s.vp.EnsureVisible(s.index+titleHeight, 0, 0)
	return s.vp.View()
}

// renderItems 将命令名与描述按列对齐渲染为列表行。
func (s *slashPopup) renderItems() string {
	descCol := 0
	for _, v := range s.items {
		descCol = max(descCol, lipgloss.Width(v[0])+2)
	}

	var b strings.Builder
	for i, v := range s.items {
		prefix := "  "
		if i == s.index {
			prefix = "▶ "
		}
		gap := max(1, descCol-lipgloss.Width(v[0]))
		line := v[0] + strings.Repeat(" ", gap) + v[1]
		if i == s.index {
			// Render 后再拼换行，避免样式污染行尾。
			line = prefix + lipgloss.NewStyle().Foreground(lipgloss.Color("62")).Bold(true).Render(line)
		} else {
			line = prefix + line
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

func (s *slashPopup) isVisible() bool { return s.visible }

// slashPopupKeyHandler 处理补全浮层的选择、补全与实时过滤输入。
func (t *TUI) slashPopupKeyHandler(m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := m.String()

	switch input {
	case "esc", "ctrl+c":
		t.slashPopup.switchVisibility(false)
		return t, nil
	case "down":
		t.slashPopup.moveDown()
		return t, nil
	case "up":
		t.slashPopup.moveUp()
		return t, nil
	case "enter":
		sel, ok := t.slashPopup.selectedCmd()
		if !ok {
			return t, nil
		}
		t.ta.SetValue(sel + " ") // 整段覆盖半截前缀并留空格等待参数
		t.slashPopup.switchVisibility(false)
		t.recalcComponentSize()
		return t, nil
	default:
		var cmd tea.Cmd
		t.ta, cmd = t.ta.Update(m)
		t.refilterSlashItems()
		t.recalcComponentSize()
		return t, cmd
	}
}

func (s *slashPopup) switchVisibility(visible bool) { s.visible = visible }

// setItems 替换候选列表并重置选中索引。
func (s *slashPopup) setItems(items []slashItem) {
	s.items = s.items[:0]
	for _, it := range items {
		s.items = append(s.items, [2]string{it.Cmd, it.Desc})
	}
	s.index = 0
}

func (s *slashPopup) moveUp() {
	if len(s.items) == 0 {
		return
	}
	s.index = (s.index - 1 + len(s.items)) % len(s.items)
}

func (s *slashPopup) moveDown() {
	if len(s.items) == 0 {
		return
	}
	s.index = (s.index + 1) % len(s.items)
}

// selectedCmd 返回当前选中命令。
func (s *slashPopup) selectedCmd() (string, bool) {
	if s.index < 0 || s.index >= len(s.items) {
		return "", false
	}
	return s.items[s.index][0], true
}
