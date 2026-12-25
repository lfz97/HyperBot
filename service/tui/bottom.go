package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

const (
	hintSpinnerW       = 12 // 底部 spinner 固定占宽，hint 须扣除该宽度
	bottomAgentMaxW    = 24
	bottomAgentMinW    = 2
	bottomAgentSepText = " · "
	bottomAgentSepW    = 3
)

// bottom 渲染底部单行状态栏（左：spinner；右对齐：notice · 绿色高亮 Agent 名）。
type bottom struct {
	spinner    *spinner
	width      int
	agentLabel string
	notice     string
}

func (b *bottom) SetWidth(w int) {
	b.width = max(0, w)
}

func (b *bottom) setAgentLabel(label string) {
	b.agentLabel = compactLine(label)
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
		budget := (width-hintSpinnerW)/2 - 1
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
	avail := width - hintSpinnerW
	if badge := renderBottomAgentBadge(agentLabel, width); badge != "" {
		avail -= 1 + bottomAgentSepW + lipgloss.Width(badge)
	}
	return avail
}

func fitBottomNotice(notice string, avail int) string {
	if avail <= 0 || notice == "" {
		return ""
	}
	if lipgloss.Width(notice) > avail {
		return ansi.Truncate(notice, avail, "…") + "\x1b[m"
	}
	return notice
}

func (b *bottom) View() string {
	left := b.spinner.View()
	badge := renderBottomAgentBadge(b.agentLabel, b.width)
	notice := b.notice
	if b.width <= 0 {
		switch {
		case notice != "" && badge != "":
			return left + " " + notice + colorText(cFgMostSubtle, bottomAgentSepText) + badge
		case badge != "":
			return left + " " + badge
		case notice != "":
			return left + notice
		default:
			return left
		}
	}

	leftW := lipgloss.Width(left)
	right := ""
	if badge != "" {
		badgeW := lipgloss.Width(badge)
		if b.width-leftW-1 >= badgeW {
			if n := fitBottomNotice(notice, b.width-leftW-1-bottomAgentSepW-badgeW); n != "" {
				right = n + colorText(cFgMostSubtle, bottomAgentSepText) + badge
			} else {
				right = badge
			}
		} else {
			right = fitBottomNotice(notice, b.width-leftW)
		}
	} else {
		right = fitBottomNotice(notice, b.width-leftW)
	}
	if right == "" {
		return left
	}
	gap := max(0, b.width-leftW-lipgloss.Width(right))
	return left + strings.Repeat(" ", gap) + right
}
