package tui

import (
	"bytes"
	"fmt"
	"image/color"
	"regexp"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/sourcegraph/go-diff/diff"
)

var diffHunkHeader = regexp.MustCompile(`^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

type diffEntry struct {
	num     int // ctx/add 取新文件行号，del 取旧文件行号
	kind    string
	content string
}

func appendHunkBodyEntries(entries []diffEntry, body []byte, oldLine, newLine int) []diffEntry {
	trimmed := bytes.TrimSuffix(body, []byte("\n"))
	if len(trimmed) == 0 {
		return entries
	}
	for _, rawLine := range bytes.Split(trimmed, []byte("\n")) {
		l := string(rawLine)
		switch {
		case strings.HasPrefix(l, "-"):
			entries = append(entries, diffEntry{num: oldLine, kind: "del", content: l[1:]})
			oldLine++
		case strings.HasPrefix(l, "+"):
			entries = append(entries, diffEntry{num: newLine, kind: "add", content: l[1:]})
			newLine++
		case strings.HasPrefix(l, " "):
			entries = append(entries, diffEntry{num: newLine, kind: "ctx", content: l[1:]})
			oldLine++
			newLine++
		case strings.HasPrefix(l, `\`):
			// "\ No newline at end of file" 不占源文件行号，直接跳过。
		}
	}
	return entries
}

func parseDiffEntries(raw string) []diffEntry {
	data := []byte(raw + "\n")

	// 1. 优先用 go-diff 解析完整的 multi-file unified diff。
	if fds, err := diff.ParseMultiFileDiff(data); err == nil {
		var entries []diffEntry
		for _, fd := range fds {
			for _, h := range fd.Hunks {
				if len(entries) > 0 {
					entries = append(entries, diffEntry{kind: "gap"})
				}
				entries = appendHunkBodyEntries(entries, h.Body, int(h.OrigStartLine), int(h.NewStartLine))
			}
		}
		if len(entries) > 0 {
			return entries
		}
	}

	// 2. 尝试解析无文件头的纯 hunk 片段。
	if hunks, err := diff.ParseHunks(data); err == nil && len(hunks) > 0 {
		var entries []diffEntry
		for _, h := range hunks {
			if len(entries) > 0 {
				entries = append(entries, diffEntry{kind: "gap"})
			}
			entries = appendHunkBodyEntries(entries, h.Body, int(h.OrigStartLine), int(h.NewStartLine))
		}
		if len(entries) > 0 {
			return entries
		}
	}

	// 3. 兜底扫描（兼容计数不完整的合成 hunk 或无 @@ 头的裸 +/- 片段）：
	// 仅在首个 @@ 之前跳过文件头；进入 hunk 正文后绝不丢弃 ---/+++ 行，也不因 \ 标记递增行号。
	var entries []diffEntry
	oldLine, newLine := 0, 0
	inHunk := false
	for _, l := range strings.Split(raw, "\n") {
		if m := diffHunkHeader.FindStringSubmatch(l); m != nil {
			oldLine, _ = strconv.Atoi(m[1])
			newLine, _ = strconv.Atoi(m[2])
			inHunk = true
			if len(entries) > 0 {
				entries = append(entries, diffEntry{kind: "gap"})
			}
			continue
		}
		if !inHunk && (strings.HasPrefix(l, "---") || strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "diff --git")) {
			continue
		}
		switch {
		case strings.HasPrefix(l, "-"):
			entries = append(entries, diffEntry{num: oldLine, kind: "del", content: l[1:]})
			oldLine++
		case strings.HasPrefix(l, "+"):
			entries = append(entries, diffEntry{num: newLine, kind: "add", content: l[1:]})
			newLine++
		case strings.HasPrefix(l, " "):
			entries = append(entries, diffEntry{num: newLine, kind: "ctx", content: l[1:]})
			oldLine++
			newLine++
		case strings.HasPrefix(l, `\`):
			// "\ No newline at end of file" 不递增行号。
		}
	}
	return entries
}

// wrapStyledLine 使用 ansi.Hardwrap 折行，再经 lipgloss.NewWrapWriter 自动跨行续接前景色与底色 SGR。
func wrapStyledLine(s string, limit int) []string {
	if limit < 1 {
		limit = 1
	}
	wrapped := ansi.Hardwrap(s, limit, true)
	var wb bytes.Buffer
	ww := lipgloss.NewWrapWriter(&wb)
	_, _ = ww.Write([]byte(wrapped))
	_ = ww.Close()
	return strings.Split(wb.String(), "\n")
}

// renderDiffBlock 渲染带单列行号、语法高亮与条纹底色的 unified diff 块。
func renderDiffBlock(b textBlock, path string, avail int) []string {
	// 仅剥离首尾换行，保留首个上下文行的前导空格。
	normalized := strings.Trim(normalizePlainText(b.text), "\n")
	entries := parseDiffEntries(normalized)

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

		var chunks []string
		if path == "" {
			chunks = hardWrapIf(e.content, limit)
		} else {
			chunks = wrapStyledLine(highlightCode(e.content, path, conBg), limit)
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
			if path == "" {
				line += diffCell(kindColor, conBg, chunk)
			} else {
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
