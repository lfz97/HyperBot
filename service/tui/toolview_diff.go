package tui

import (
	"fmt"
	"image/color"
	"regexp"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

var diffHunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

// renderDiffBlock 渲染带单列行号、语法高亮与条纹底色的 unified diff 块。
func renderDiffBlock(b textBlock, path string, avail int) []string {
	all := strings.Split(cleanBlock(b.text), "\n")

	type diffEntry struct {
		num     int // ctx/add 取新文件行号，del 取旧文件行号
		kind    string
		content string
	}
	var entries []diffEntry
	oldLine, newLine := 0, 0
	for _, l := range all {
		if m := diffHunkHeader.FindStringSubmatch(l); m != nil {
			oldLine, _ = strconv.Atoi(m[1])
			newLine, _ = strconv.Atoi(m[2])
			if len(entries) > 0 {
				entries = append(entries, diffEntry{kind: "gap"})
			}
			continue
		}
		if strings.HasPrefix(l, "---") || strings.HasPrefix(l, "+++") ||
			strings.HasPrefix(l, "diff --git") {
			continue
		}
		switch {
		case strings.HasPrefix(l, "-"):
			entries = append(entries, diffEntry{num: oldLine, kind: "del", content: l[1:]})
			oldLine++
		case strings.HasPrefix(l, "+"):
			entries = append(entries, diffEntry{num: newLine, kind: "add", content: l[1:]})
			newLine++
		case strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\\"):
			entries = append(entries, diffEntry{num: newLine, kind: "ctx", content: strings.TrimPrefix(l, " ")})
			oldLine++
			newLine++
		}
	}

	// 截断只计内容行，保留随附 hunk 间隔行。
	contentTotal := 0
	for _, e := range entries {
		if e.kind != "gap" {
			contentTotal++
		}
	}
	shown := entries
	if contentTotal > blockMaxLines {
		kept, n := make([]diffEntry, 0, len(entries)), 0
		for _, e := range entries {
			if e.kind != "gap" {
				if n == blockMaxLines {
					break
				}
				n++
			}
			kept = append(kept, e)
		}
		shown = kept
	}

	maxNum := 1
	for _, e := range shown {
		if e.num > maxNum {
			maxNum = e.num
		}
	}
	numW := len(fmt.Sprintf("%d", maxNum))
	numCol := numW + 3

	numText := func(n int) string {
		if n == 0 {
			return strings.Repeat(" ", numW)
		}
		return fmt.Sprintf("%*d", numW, n)
	}
	markerChar := func(kind string) string {
		switch kind {
		case "add":
			return "+"
		case "del":
			return "-"
		default:
			return " "
		}
	}
	blankCol := colorText(cFgMostSubtle, strings.Repeat(" ", numCol))

	limit := avail - numCol
	if limit < 4 {
		limit = 4
	}
	out := make([]string, 0, len(shown)+1)
	for _, e := range shown {
		if e.kind == "gap" {
			out = append(out, blankCol+colorText(cFgMostSubtle, "…"))
			continue
		}
		gutBg, conBg := diffKindBg(e.kind)
		kindColor := diffKindColor(e.kind)
		bgSeq := ""
		if conBg != nil {
			bgSeq = bgSGRSeq(conBg)
		}

		var chunks []string
		if path == "" {
			chunks = hardWrapIf(e.content, limit)
		} else {
			chunks = hardWrapIf(highlightCode(e.content, path, conBg), limit)
		}
		for i, chunk := range chunks {
			var line string
			switch {
			case conBg != nil && i == 0:
				line = diffCell(kindColor, gutBg, numText(e.num)) +
					diffCell(kindColor, conBg, " "+markerChar(e.kind)+" ")
			case conBg != nil:
				line = bgCell(gutBg, strings.Repeat(" ", numW)) + bgCell(conBg, "   ")
			case i == 0:
				line = colorText(cFgMostSubtle, numText(e.num)) + "   "
			default:
				line = blankCol
			}
			switch {
			case path == "":
				line += diffCell(kindColor, conBg, chunk)
			case i > 0:
				// ansi.Hardwrap 不跨行重发活跃 SGR，续行须手动前置底色序列。
				line += bgSeq + chunk
			default:
				line += chunk
			}
			if conBg != nil {
				if pad := limit - ansi.StringWidth(chunk); pad > 0 {
					line += bgCell(conBg, strings.Repeat(" ", pad))
				}
			}
			out = append(out, line)
		}
	}
	if contentTotal > blockMaxLines {
		note := truncationNote(contentTotal)
		for _, chunk := range hardWrapIf(note, limit) {
			out = append(out, blankCol+colorText(cFgMostSubtle, chunk))
		}
	}
	return out
}

func diffKindColor(kind string) color.Color {
	switch kind {
	case "add":
		return cSuccessSubtle
	case "del":
		return cError
	default:
		return cFgMuted
	}
}
