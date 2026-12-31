package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
)

const (
	// vpFooterHeight 为视口下方常驻的 1 行回底按钮专用留白行高度。
	vpFooterHeight = 1

	scrollBottomLabelFull    = "↓ Bottom"
	scrollBottomLabelCompact = "↓"
)

// renderScrollBottomPill 按可用宽度渲染单行回底胶囊；运行中以主色高亮提示有新输出。
func renderScrollBottomPill(w int, running bool) string {
	if w <= 0 {
		return ""
	}
	style := scrollBottomPillStyle
	if running {
		style = scrollBottomPillActiveStyle
	}
	full := style.Render(scrollBottomLabelFull)
	if lipgloss.Width(full) <= w {
		return full
	}
	compact := style.Render(scrollBottomLabelCompact)
	if lipgloss.Width(compact) <= w {
		return compact
	}
	return ""
}

// scrollBottomButtonRect 返回回底按钮在终端坐标系中的命中区间 [x0, x1) 与所在行 y。
func (t *TUI) scrollBottomButtonRect() (x0, x1, y int, ok bool) {
	if t.vp.AtBottom() || t.vp.TotalLineCount() <= t.vp.Height() {
		return 0, 0, 0, false
	}
	w := t.vp.Width()
	pill := renderScrollBottomPill(w, t.running)
	if pill == "" {
		return 0, 0, 0, false
	}
	pillW := lipgloss.Width(pill)
	if pillW <= 0 || pillW > w {
		return 0, 0, 0, false
	}
	x0 = t.leftPadding + (w - pillW)
	x1 = x0 + pillW
	y = t.vp.Height()
	return x0, x1, y, true
}

// hitScrollBottomButton 判断终端坐标 (x, y) 是否落在可见的回底按钮内。
func (t *TUI) hitScrollBottomButton(x, y int) bool {
	x0, x1, btnY, ok := t.scrollBottomButtonRect()
	return ok && y == btnY && x >= x0 && x < x1
}

// renderViewportFooter 渲染视口下方常驻 1 行；仅在未贴底且有溢出内容时右对齐显示回底胶囊。
func (t *TUI) renderViewportFooter() string {
	w := t.vp.Width()
	if w <= 0 {
		return ""
	}
	if t.vp.AtBottom() || t.vp.TotalLineCount() <= t.vp.Height() {
		return strings.Repeat(" ", w)
	}
	pill := renderScrollBottomPill(w, t.running)
	if pill == "" {
		return strings.Repeat(" ", w)
	}
	pillW := lipgloss.Width(pill)
	if gap := w - pillW; gap > 0 {
		return strings.Repeat(" ", gap) + pill
	}
	return pill
}
