package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

const queuedBarMax = 3

// renderQueuedBar 将待发送排队消息渲染为左竖线对齐的单行预览条。
func renderQueuedBar(items []string, w int) string {
	if len(items) == 0 {
		return ""
	}

	framed := w <= 0 || w > queuedBarFrameW
	innerW := w
	if framed && w > 0 {
		innerW = w - queuedBarFrameW
	}

	visible := items
	hidden := 0
	if len(visible) > queuedBarMax {
		hidden = len(visible) - queuedBarMax
		visible = visible[:queuedBarMax]
	}

	itemLines := make([]string, 0, len(visible))
	for i, raw := range visible {
		itemLines = append(itemLines, formatQueuedItemLine(i+1, raw, innerW))
	}

	header := renderQueuedHeader(len(items), hidden, innerW)
	body := strings.Join(append([]string{header}, itemLines...), "\n")
	if !framed {
		return body
	}
	return queuedBarBox().Render(body)
}

func renderQueuedHeader(total, hidden, innerW int) string {
	titlePlain := "Queued"
	titleStyled := boldText(cFgSubtle, titlePlain)

	countPlain := fmt.Sprintf("%d/%d", total, queuedBarMax)
	if hidden > 0 {
		countPlain += fmt.Sprintf(" · +%d more", hidden)
	}
	countStyled := colorText(cFgMuted, countPlain)

	hintPlain := "↑ recall"
	hintStyled := colorText(cFgMostSubtle, hintPlain)

	fullW := ansi.StringWidth(titlePlain) + 2 + ansi.StringWidth(countPlain) + 2 + ansi.StringWidth(hintPlain)
	if innerW <= 0 || fullW <= innerW {
		return titleStyled + "  " + countStyled + "  " + hintStyled
	}
	compactPlain := titlePlain + "  " + countPlain
	if ansi.StringWidth(compactPlain) <= innerW {
		return titleStyled + "  " + countStyled
	}
	return colorText(cFgMuted, ansi.Truncate(compactPlain, innerW, "…"))
}

func formatQueuedItemLine(idx int, raw string, innerW int) string {
	label := compactLine(raw)
	prefixPlain := fmt.Sprintf("%d. ", idx)
	prefixW := ansi.StringWidth(prefixPlain)
	if innerW > 0 {
		if innerW <= prefixW {
			return colorText(cFgSubtle, ansi.Truncate(prefixPlain+label, innerW, "…"))
		}
		label = ansi.Truncate(label, innerW-prefixW, "…")
	}
	return colorText(cFgMuted, prefixPlain) + colorText(cFgSubtle, label)
}
