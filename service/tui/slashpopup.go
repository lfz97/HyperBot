package tui

import (
	"strings"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

const (
	slashBoxWidth  = 100
	slashBoxHeight = 20

	slashMinTextWidth = 10
	slashTitle        = "Commands  (↑/↓ select · enter complete · esc dismiss)"
)

// slashPopup 管理斜杠命令补全浮层的候选列表与可见性。
type slashPopup struct {
	items   [][2]string
	visible bool
	scrollList
}

func newSlashPopup() *slashPopup { return &slashPopup{scrollList: newScrollList()} }

func (s *slashPopup) isVisible() bool { return s.visible }

func (s *slashPopup) isDismissible() bool { return true }

func (s *slashPopup) boxSize() (int, int) { return slashBoxWidth, slashBoxHeight }

// View 渲染带滚动跟随的斜杠命令补全列表。
func (s *slashPopup) View(termWidth, termHeight int) string {
	textW, textH := modalTextBounds(slashBoxWidth, slashBoxHeight, slashMinTextWidth, termWidth, termHeight)
	contentH := len(s.items) + titleHeight
	content := slashTitle + strings.Repeat("\n", titleHeight) + s.renderItems()
	return s.renderViewport(textW, textH, contentH, s.index+titleHeight, content)
}

// renderItems 将命令名与描述按列对齐渲染为列表行。
func (s *slashPopup) renderItems() string {
	descCol := 0
	for _, v := range s.items {
		descCol = max(descCol, lipgloss.Width(v[0])+2)
	}

	var b strings.Builder
	for i, v := range s.items {
		gap := max(1, descCol-lipgloss.Width(v[0]))
		line := v[0] + strings.Repeat(" ", gap) + v[1]
		b.WriteString(renderSelectableRow(line, i == s.index) + "\n")
	}
	return b.String()
}

// handleKey 处理补全浮层的选择、补全与实时过滤输入。
func (s *slashPopup) handleKey(t *TUI, m tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.String() {
	case "esc", "ctrl+c":
		s.switchVisibility(false)
		return t, nil
	case "down":
		s.moveDown(len(s.items))
		return t, nil
	case "up":
		s.moveUp(len(s.items))
		return t, nil
	case "enter":
		sel, ok := s.selectedCmd()
		if !ok {
			return t, nil
		}
		t.ta.SetValue(sel + " ") // 整段覆盖半截前缀并留空格等待参数
		s.switchVisibility(false)
		t.recalcComponentSize()
		return t, nil
	default:
		return t.updateMainInput(m)
	}
}

func (s *slashPopup) handlePaste(t *TUI, m tea.PasteMsg) (tea.Model, tea.Cmd) {
	return t.updateMainInput(m)
}

func (s *slashPopup) switchVisibility(visible bool) { s.visible = visible }

// setItems 替换候选列表并重置选中索引。
func (s *slashPopup) setItems(items []api.SkillItem) {
	s.items = s.items[:0]
	for _, it := range items {
		s.items = append(s.items, [2]string{it.Cmd, it.Desc})
	}
	s.index = 0
}

// selectedCmd 返回当前选中命令。
func (s *slashPopup) selectedCmd() (string, bool) {
	if s.index < 0 || s.index >= len(s.items) {
		return "", false
	}
	return s.items[s.index][0], true
}
