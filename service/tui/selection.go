package tui

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf8"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"github.com/atotto/clipboard"
	"github.com/charmbracelet/x/ansi"
)

// selPos 表示视口文档坐标系中的单元格位置（行号含 YOffset，列号已扣除 leftPadding）。
type selPos struct {
	line int
	col  int
}

func selPosLess(a, b selPos) bool {
	return a.line < b.line || (a.line == b.line && a.col < b.col)
}

// vpSelection 管理视口鼠标左键拖拽选区：按下记起点、拖动更新终点、松开提取复制并清空。
// 所有字段仅在 bubbletea 事件循环 goroutine 内读写。
type vpSelection struct {
	anchor       selPos // 按下时的文档起点
	focus        selPos // 当前拖拽到的文档终点
	pressed      bool
	dragging     bool // 移动离开起点后置 true，用于区分拖拽与原地单击
	headerPress  bool // 按下落在可折叠块首行，供松开无拖拽时切换折叠态
	pressScreenY int
}

func (s *vpSelection) isDragging() bool   { return s.pressed && s.dragging }
func (s *vpSelection) hasSelection() bool { return s.isDragging() }

func (s *vpSelection) clear() {
	*s = vpSelection{}
}

// bounds 返回归一化后的起止点（start <= end）。
func (s *vpSelection) bounds() (start, end selPos) {
	if selPosLess(s.focus, s.anchor) {
		return s.focus, s.anchor
	}
	return s.anchor, s.focus
}

// lineSelectionCols 计算文档行 docLine 在有效宽度 trimW 内的半开列区间 [c0, c1)。
func (s *vpSelection) lineSelectionCols(docLine, trimW int) (int, int, bool) {
	if !s.hasSelection() || trimW <= 0 {
		return 0, 0, false
	}
	start, end := s.bounds()
	if docLine < start.line || docLine > end.line {
		return 0, 0, false
	}
	var c0, c1 int
	switch {
	case start.line == end.line:
		c0, c1 = max(0, start.col), min(end.col+1, trimW)
	case docLine == start.line:
		c0, c1 = max(0, start.col), trimW
	case docLine == end.line:
		c0, c1 = 0, min(end.col+1, trimW)
	default:
		c0, c1 = 0, trimW
	}
	if c0 >= c1 {
		return 0, 0, false
	}
	return c0, c1, true
}

// highlightView 对 viewport.View() 当前可见行叠加选区高亮，严格保持原行显示宽度。
func (s *vpSelection) highlightView(vpView string, yOffset int) string {
	if !s.hasSelection() || vpView == "" {
		return vpView
	}
	start, end := s.bounds()
	lines := strings.Split(vpView, "\n")
	changed := false
	for i, line := range lines {
		docLine := yOffset + i
		if docLine < start.line || docLine > end.line {
			continue
		}
		plain := ansi.Strip(line)
		trimPlain := strings.TrimRight(plain, " ")
		c0, c1, ok := s.lineSelectionCols(docLine, ansi.StringWidth(trimPlain))
		if !ok {
			continue
		}
		lines[i] = highlightRenderedLine(line, plain, trimPlain, c0, c1)
		changed = true
	}
	if !changed {
		return vpView
	}
	return strings.Join(lines, "\n")
}

// extractText 从视口全量行中提取选区纯文本（剥除 ANSI 与行尾填充空格，保留段落空行）。
func (s *vpSelection) extractText(lines []string) string {
	if !s.hasSelection() || len(lines) == 0 {
		return ""
	}
	start, end := s.bounds()
	startLine := clampInt(start.line, 0, len(lines)-1)
	endLine := clampInt(end.line, 0, len(lines)-1)
	if startLine > endLine {
		return ""
	}

	parts := make([]string, 0, endLine-startLine+1)
	hasNonEmpty := false
	for l := startLine; l <= endLine; l++ {
		plain := strings.TrimRight(ansi.Strip(lines[l]), " ")
		trimW := ansi.StringWidth(plain)
		c0, c1, ok := s.lineSelectionCols(l, trimW)
		if !ok {
			if startLine < endLine {
				// 首行起点落在有效文本右侧空白处时跳过，避免凭空多出前导换行。
				if l == startLine && trimW > 0 {
					continue
				}
				parts = append(parts, "")
			}
			continue
		}
		_, _, b0, b1, ok := snapPlainRange(plain, c0, c1)
		if !ok {
			if startLine < endLine {
				parts = append(parts, "")
			}
			continue
		}
		if seg := plain[b0:b1]; seg != "" {
			hasNonEmpty = true
			parts = append(parts, seg)
		} else if startLine < endLine {
			parts = append(parts, "")
		}
	}
	if !hasNonEmpty {
		return ""
	}
	return strings.Join(parts, "\n")
}

// highlightRenderedLine 将单行已渲染文本按 [左原色]+[选中高亮]+[右原色] 三段重拼。
func highlightRenderedLine(line, plain, trimPlain string, colStart, colEnd int) string {
	snapStart, snapEnd, b0, b1, ok := snapPlainRange(trimPlain, colStart, colEnd)
	if !ok {
		return line
	}
	totalW := ansi.StringWidth(plain)

	var sb strings.Builder
	if snapStart > 0 {
		sb.WriteString(ansi.Cut(line, 0, snapStart))
		sb.WriteString("\x1b[0m")
	}
	sb.WriteString(selectionStyle.Render(trimPlain[b0:b1]))
	if snapEnd < totalW {
		sb.WriteString(ansi.TruncateLeft(line, snapEnd, ""))
	}
	return sb.String()
}

// snapPlainRange 将显示列区间 [colStart, colEnd) 对齐到完整 grapheme 边界并返回对应字节区间。
func snapPlainRange(plain string, colStart, colEnd int) (snapStart, snapEnd, byteStart, byteEnd int, ok bool) {
	if colStart >= colEnd || plain == "" {
		return 0, 0, 0, 0, false
	}
	cellPos, bytePos := 0, 0
	for bytePos < len(plain) {
		cluster, w := ansi.FirstGraphemeCluster(plain[bytePos:], ansi.GraphemeWidth)
		if len(cluster) == 0 {
			break
		}
		nextCell, nextByte := cellPos+w, bytePos+len(cluster)
		if w == 0 {
			if ok && cellPos < colEnd {
				byteEnd = nextByte
			}
		} else {
			if cellPos >= colEnd {
				break
			}
			if nextCell > colStart {
				if !ok {
					ok = true
					snapStart, byteStart = cellPos, bytePos
				}
				snapEnd, byteEnd = nextCell, nextByte
			}
		}
		cellPos, bytePos = nextCell, nextByte
	}
	return snapStart, snapEnd, byteStart, byteEnd, ok
}

func (t *TUI) vpContentLines() []string {
	if t.vp.TotalLineCount() == 0 {
		return nil
	}
	return strings.Split(t.vp.GetContent(), "\n")
}

func (t *TUI) screenToDocPos(x, y, totalLines int) selPos {
	maxCol := max(0, t.vp.Width()-1)
	if totalLines <= 0 {
		return selPos{}
	}
	if y < 0 {
		return selPos{line: clampInt(t.vp.YOffset(), 0, totalLines-1), col: 0}
	}
	if y >= t.vp.Height() {
		return selPos{line: clampInt(t.vp.YOffset()+max(0, t.vp.Height()-1), 0, totalLines-1), col: maxCol}
	}
	rawLine := y + t.vp.YOffset()
	if rawLine >= totalLines {
		return selPos{line: totalLines - 1, col: maxCol}
	}
	return selPos{
		line: clampInt(rawLine, 0, totalLines-1),
		col:  clampInt(x-t.leftPadding, 0, maxCol),
	}
}

// mouseClickHandler 记录拖拽起点；若落在折叠块首行则留待松开无拖拽时再切换。
func (t *TUI) mouseClickHandler(m tea.MouseClickMsg) (tea.Model, tea.Cmd) {
	if m.Button != tea.MouseLeft || t.hasVisibleModal() {
		return t, nil
	}
	if t.hitScrollBottomButton(m.X, m.Y) {
		t.sel.clear()
		t.anchor = nil
		t.vp.GotoBottom()
		return t, nil
	}
	if m.Y < 0 || m.Y >= t.vp.Height() || t.vp.TotalLineCount() == 0 {
		t.sel.clear()
		return t, nil
	}
	pos := t.screenToDocPos(m.X, m.Y, t.vp.TotalLineCount())
	_, isHeader := headerIDAt(t.spans, m.Y+t.vp.YOffset())
	t.sel = vpSelection{
		anchor:       pos,
		focus:        pos,
		pressed:      true,
		headerPress:  isHeader,
		pressScreenY: m.Y,
	}
	return t, nil
}

// mouseMotionHandler 仅在坐标跨入新单元格时更新终点，避免重复刷新。
func (t *TUI) mouseMotionHandler(m tea.MouseMotionMsg) (tea.Model, tea.Cmd) {
	if !t.sel.pressed || t.hasVisibleModal() {
		return t, nil
	}
	t.updateSelectionFocus(m.X, m.Y)
	return t, nil
}

// mouseReleaseHandler 松开左键时自动复制并清空选区；原地单击则转交折叠块切换。
func (t *TUI) mouseReleaseHandler(m tea.MouseReleaseMsg) (tea.Model, tea.Cmd) {
	if !t.sel.pressed {
		return t, nil
	}
	if m.Button != tea.MouseLeft && m.Button != tea.MouseNone {
		return t, nil
	}
	if t.hasVisibleModal() {
		t.sel.clear()
		return t, nil
	}
	// 快速划选时终端可能省略中间 Motion，按松手坐标补齐终点。
	t.updateSelectionFocus(m.X, m.Y)

	wasDragging := t.sel.dragging
	wasHeader := t.sel.headerPress
	pressY := t.sel.pressScreenY

	var text string
	if wasDragging {
		text = t.sel.extractText(t.vpContentLines())
	}
	t.sel.clear()

	if !wasDragging {
		if wasHeader {
			t.toggleHeaderAt(pressY)
		}
		return t, nil
	}
	if text == "" {
		return t, nil
	}

	params := map[string]string{"chars": strconv.Itoa(utf8.RuneCountInString(text))}
	t.setLocalNotice(api.NoticeSuccess, api.NoticeCodeCopied, params)
	t.bottom.SetNotice(renderNotice(api.NoticeSuccess, api.NoticeCodeCopied, params))
	return t, t.copyToClipboardCmd(text)
}

func (t *TUI) updateSelectionFocus(x, y int) {
	totalLines := t.vp.TotalLineCount()
	if totalLines == 0 {
		return
	}
	pos := t.screenToDocPos(x, y, totalLines)
	if pos == t.sel.focus {
		return
	}
	t.sel.focus = pos
	t.sel.dragging = true
}

// copyToClipboardCmd 通过 OSC 52（SSH/WSL/现代终端通吃）并附带本机桌面静默兜底写入剪贴板。
func (t *TUI) copyToClipboardCmd(text string) tea.Cmd {
	osc52 := tea.SetClipboard(text)
	writeFn := t.clipboardWrite
	if writeFn == nil {
		return osc52
	}
	return tea.Batch(osc52, func() tea.Msg {
		writeFn(text)
		return nil
	})
}

func writeLocalClipboard(text string) {
	if !shouldUseLocalClipboard() {
		return
	}
	_ = clipboard.WriteAll(text)
}

// shouldUseLocalClipboard 跳过 SSH 与 WSL（避免覆盖远端剪贴板或经 clip.exe 破坏中文 UTF-8）。
func shouldUseLocalClipboard() bool {
	if os.Getenv("SSH_TTY") != "" || os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_CLIENT") != "" {
		return false
	}
	if os.Getenv("WSL_DISTRO_NAME") != "" || os.Getenv("WSL_INTEROP") != "" {
		return false
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("DISPLAY") == "" {
			return false
		}
	}
	return true
}

func clampInt(v, lo, hi int) int {
	if hi < lo {
		return lo
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
