package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

const (
	bottomAgentMaxW = 24
	bottomAgentMinW = 2
)

// bottom 渲染底部单行状态栏（spinner + 当前 Agent 徽章 + 间距 + notice）。
type bottom struct {
	spinner *spinner
	width   int
	agent   string
	notice  string
}

func (b *bottom) SetWidth(w int) {
	b.width = max(0, w)
}

func (b *bottom) SetAgent(label string) {
	b.agent = compactLine(label)
}

func (b *bottom) SetNotice(notice string) {
	b.notice = notice
}

func renderBottomAgentBadge(label string, width int) string {
	label = compactLine(label)
	if label == "" {
		return ""
	}
	if width > 0 {
		budget := (width-hintSpinnerW)/2 - 3
		if budget < bottomAgentMinW {
			return ""
		}
		maxLabel := min(bottomAgentMaxW, budget)
		if ansi.StringWidth(label) > maxLabel {
			label = ansi.Truncate(label, maxLabel, "…")
		}
	}
	return agentBadge(label)
}

func bottomRightAvailWidth(width int, agentLabel string) int {
	leftW := hintSpinnerW
	minGap := 0
	if badge := renderBottomAgentBadge(agentLabel, width); badge != "" {
		leftW += 1 + lipgloss.Width(badge)
		minGap = 1
	}
	return width - leftW - minGap
}

func (b *bottom) View() string {
	left := b.spinner.View()
	badge := renderBottomAgentBadge(b.agent, b.width)
	if badge != "" {
		left += " " + badge
	}
	notice := b.notice
	if b.width <= 0 {
		if notice == "" {
			return left
		}
		if badge != "" {
			return left + " " + notice
		}
		return left + notice
	}

	leftW := lipgloss.Width(left)
	minGap := 0
	if badge != "" && notice != "" {
		minGap = 1
	}
	avail := b.width - leftW - minGap
	if avail <= 0 || notice == "" {
		return left
	}
	if lipgloss.Width(notice) > avail {
		notice = ansi.Truncate(notice, avail, "…") + "\x1b[m"
	}
	gap := max(minGap, b.width-leftW-lipgloss.Width(notice))
	return left + strings.Repeat(" ", gap) + notice
}
