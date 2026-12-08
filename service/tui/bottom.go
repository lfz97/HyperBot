package tui

import (
	"strings"
)

// bottom 渲染底部单行状态栏（spinner + 间距 + notice）。
type bottom struct {
	spinner *spinner
	gap     int
	notice  string
}

func (b *bottom) UpdateGap(gap int) {
	b.gap = gap
}

func (b *bottom) SetNotice(notice string) {
	b.notice = notice
}

func (b *bottom) spinnerView() string {
	return b.spinner.View()
}

func (b *bottom) View() string {
	gap := max(0, b.gap) // 防止窄终端下负 gap 触发 strings.Repeat panic
	return b.spinner.View() + strings.Repeat(" ", gap) + b.notice
}
