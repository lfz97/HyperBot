package tui

import (
	"fmt"
	"strings"
	"testing"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func newSelectionTestTUI(content string, w, h int) (*TUI, *[]string) {
	tu := NewTUI(&fakeView{})
	var copied []string
	tu.clipboardWrite = func(s string) {
		copied = append(copied, s)
	}
	tu.ta, _ = newMainTextArea(w, 1, 0)
	tu.width = w + tu.leftPadding + tu.rightPadding
	tu.height = h + vpFooterHeight + lipgloss.Height(tu.ta.View()) + lipgloss.Height(tu.bottom.View())
	tu.vp.SetWidth(w)
	tu.vp.SetHeight(h)
	tu.applyViewText(content)
	tu.vp.GotoTop()
	return tu, &copied
}

// execCopyCmd 同步执行复制返回的 Cmd 树，触发本地剪贴板回调并检查是否包含 OSC 52 命令。
func execCopyCmd(cmd tea.Cmd) (hasClipboardMsg bool) {
	if cmd == nil {
		return false
	}
	var walk func(tea.Cmd)
	walk = func(c tea.Cmd) {
		if c == nil {
			return
		}
		switch m := c().(type) {
		case tea.BatchMsg:
			for _, sub := range m {
				walk(sub)
			}
		case nil:
		default:
			if strings.Contains(fmt.Sprintf("%T", m), "Clipboard") {
				hasClipboardMsg = true
			}
		}
	}
	walk(cmd)
	return hasClipboardMsg
}

func TestSelectionSingleLineDragAndCopy(t *testing.T) {
	tu, copied := newSelectionTestTUI("  hello world\n  second line", 40, 6)
	pad := tu.leftPadding

	// 同格重复移动不应误触发拖拽
	tu.Update(tea.MouseClickMsg{X: pad + 2, Y: 0, Button: tea.MouseLeft})
	tu.Update(tea.MouseMotionMsg{X: pad + 2, Y: 0, Button: tea.MouseLeft})
	if tu.sel.isDragging() {
		t.Fatalf("same-cell motion must not enter dragging state")
	}

	// 从 'h' (col 2) 拖到 'o' (col 6)
	tu.Update(tea.MouseMotionMsg{X: pad + 6, Y: 0, Button: tea.MouseLeft})
	if !tu.sel.hasSelection() {
		t.Fatalf("expected active dragging selection")
	}

	// 验证高亮层与整屏 draw() 保持行列尺寸和纯文本严格不变
	highlighted := tu.sel.highlightView(tu.vp.View(), tu.vp.YOffset())
	rawLines := strings.Split(tu.vp.View(), "\n")
	hlLines := strings.Split(highlighted, "\n")
	if ansi.StringWidth(hlLines[0]) != ansi.StringWidth(rawLines[0]) {
		t.Fatalf("highlight broke line width: %d vs %d", ansi.StringWidth(hlLines[0]), ansi.StringWidth(rawLines[0]))
	}
	if ansi.Strip(hlLines[0]) != ansi.Strip(rawLines[0]) {
		t.Fatalf("highlight altered plain text: %q vs %q", ansi.Strip(hlLines[0]), ansi.Strip(rawLines[0]))
	}
	if hlLines[0] == rawLines[0] {
		t.Fatalf("expected ANSI highlight styling on selected line")
	}
	hlDraw := tu.draw()
	tu.sel.dragging = false
	plainDraw := tu.draw()
	tu.sel.dragging = true
	if lipgloss.Width(hlDraw) != lipgloss.Width(plainDraw) || lipgloss.Height(hlDraw) != lipgloss.Height(plainDraw) {
		t.Fatalf("draw() dimensions changed during selection")
	}

	_, cmd := tu.Update(tea.MouseReleaseMsg{X: pad + 6, Y: 0, Button: tea.MouseLeft})
	if tu.sel.hasSelection() {
		t.Fatalf("selection must clear immediately on release")
	}
	if !execCopyCmd(cmd) {
		t.Fatalf("expected OSC52 clipboard cmd on release")
	}
	if len(*copied) != 1 || (*copied)[0] != "hello" {
		t.Fatalf("copied=%q, want [hello]", *copied)
	}
	if got := ansi.Strip(tu.bottom.notice); got != "copied 5 chars" {
		t.Fatalf("bottom notice=%q, want 'copied 5 chars'", got)
	}
	if n := tu.localNotice.Load(); n == nil || n.Code != api.NoticeCodeCopied || n.Params["chars"] != "5" {
		t.Fatalf("localNotice=%+v, want copied 5", n)
	}

	// 反向拖选（右向左，含 X10 Button=MouseNone 兼容）
	tu.Update(tea.MouseClickMsg{X: pad + 12, Y: 0, Button: tea.MouseLeft})
	tu.Update(tea.MouseMotionMsg{X: pad + 8, Y: 0, Button: tea.MouseLeft})
	_, cmd = tu.Update(tea.MouseReleaseMsg{X: pad + 8, Y: 0, Button: tea.MouseNone})
	execCopyCmd(cmd)
	if len(*copied) != 2 || (*copied)[1] != "world" {
		t.Fatalf("reverse drag copied=%q, want world", *copied)
	}

	// 快速划选（无中间 MouseMotionMsg，直接 Click -> Release）
	tu.Update(tea.MouseClickMsg{X: pad + 2, Y: 1, Button: tea.MouseLeft})
	_, cmd = tu.Update(tea.MouseReleaseMsg{X: pad + 7, Y: 1, Button: tea.MouseLeft})
	execCopyCmd(cmd)
	if len(*copied) != 3 || (*copied)[2] != "second" {
		t.Fatalf("fast swipe copied=%q, want second", *copied)
	}
}

func TestSelectionMultiLineAndBlankParagraph(t *testing.T) {
	content := "  alpha line\n\n  beta line\n  gamma end"
	tu, copied := newSelectionTestTUI(content, 40, 6)
	pad := tu.leftPadding

	tu.Update(tea.MouseClickMsg{X: pad + 4, Y: 0, Button: tea.MouseLeft})
	tu.Update(tea.MouseMotionMsg{X: pad + 5, Y: 2, Button: tea.MouseLeft})
	_, cmd := tu.Update(tea.MouseReleaseMsg{X: pad + 5, Y: 2, Button: tea.MouseLeft})
	execCopyCmd(cmd)

	want := "pha line\n\n  beta"
	if len(*copied) != 1 || (*copied)[0] != want {
		t.Fatalf("multi-line copied=%q, want %q", *copied, want)
	}

	// 首行起点落在右侧空白区并向下拖选，不凭空多出前导换行
	tu.Update(tea.MouseClickMsg{X: pad + 30, Y: 0, Button: tea.MouseLeft})
	tu.Update(tea.MouseMotionMsg{X: pad + 5, Y: 2, Button: tea.MouseLeft})
	_, cmd = tu.Update(tea.MouseReleaseMsg{X: pad + 5, Y: 2, Button: tea.MouseLeft})
	execCopyCmd(cmd)
	if len(*copied) != 2 || (*copied)[1] != "\n  beta" {
		t.Fatalf("right-void start copied=%q, want %q", *copied, "\n  beta")
	}

	// 纯空白区拖拽不覆盖剪贴板
	tu.Update(tea.MouseClickMsg{X: pad + 25, Y: 0, Button: tea.MouseLeft})
	tu.Update(tea.MouseMotionMsg{X: pad + 35, Y: 0, Button: tea.MouseLeft})
	_, cmd = tu.Update(tea.MouseReleaseMsg{X: pad + 35, Y: 0, Button: tea.MouseLeft})
	if cmd != nil || len(*copied) != 2 {
		t.Fatalf("dragging over blank padding must not copy, cmd=%v copied=%q", cmd, *copied)
	}
}

func TestSelectionWideCJKAndANSIInvariants(t *testing.T) {
	styled := colorText(cInfo, "你好") + " " +
		lipgloss.NewStyle().Background(cDiffAddBg).Foreground(cSuccess).Render("HyperBot世界🚀") +
		" " + colorText(cError, "结束")

	tu, copied := newSelectionTestTUI(styled, 40, 4)
	pad := tu.leftPadding

	// 从 "你" 右半格 (col 1) 拖到 "世" 左半格 (col 13)，完整对齐为 "你好 HyperBot世"
	tu.Update(tea.MouseClickMsg{X: pad + 1, Y: 0, Button: tea.MouseLeft})
	tu.Update(tea.MouseMotionMsg{X: pad + 13, Y: 0, Button: tea.MouseLeft})
	_, cmd := tu.Update(tea.MouseReleaseMsg{X: pad + 13, Y: 0, Button: tea.MouseLeft})
	execCopyCmd(cmd)
	if len(*copied) != 1 || (*copied)[0] != "你好 HyperBot世" {
		t.Fatalf("CJK snap copied=%q", *copied)
	}

	// 穷举所有 [c0, c1) 区间验证高亮恒保持显示宽度与纯文本不变量
	rawLine0 := strings.Split(tu.vp.View(), "\n")[0]
	plain := ansi.Strip(rawLine0)
	trimPlain := strings.TrimRight(plain, " ")
	trimW := ansi.StringWidth(trimPlain)
	rawW := ansi.StringWidth(rawLine0)
	for c0 := 0; c0 < trimW; c0++ {
		for c1 := c0 + 1; c1 <= trimW; c1++ {
			got := highlightRenderedLine(rawLine0, plain, trimPlain, c0, c1)
			if ansi.StringWidth(got) != rawW {
				t.Fatalf("range [%d,%d) width=%d, want %d", c0, c1, ansi.StringWidth(got), rawW)
			}
			if ansi.Strip(got) != plain {
				t.Fatalf("range [%d,%d) plain=%q, want %q", c0, c1, ansi.Strip(got), plain)
			}
		}
	}
}

func TestSelectionDragOnHeaderCopiesWithoutToggling(t *testing.T) {
	tu, copied := newSelectionTestTUI("  ▸ bash  go test ./...\n  body", 40, 4)
	pad := tu.leftPadding
	tu.spans = []blockSpan{{start: 0, id: "tool:0"}}

	tu.Update(tea.MouseClickMsg{X: pad + 10, Y: 0, Button: tea.MouseLeft})
	tu.Update(tea.MouseMotionMsg{X: pad + 16, Y: 0, Button: tea.MouseLeft})
	_, cmd := tu.Update(tea.MouseReleaseMsg{X: pad + 16, Y: 0, Button: tea.MouseLeft})
	execCopyCmd(cmd)

	if tu.expand.expanded("tool:0") {
		t.Fatalf("dragging across collapsible header must not toggle expansion")
	}
	if len(*copied) != 1 || (*copied)[0] != "go test" {
		t.Fatalf("header drag copied=%q, want [go test]", *copied)
	}

	clickViewport(tu, pad+2, 0, tea.MouseLeft)
	if !tu.expand.expanded("tool:0") {
		t.Fatalf("pure click on header must expand")
	}
	clickViewport(tu, pad+2, 0, tea.MouseLeft)
	if tu.expand.expanded("tool:0") {
		t.Fatalf("second pure click on header must collapse")
	}
}

func TestSelectionWheelScrollAndStreamingGuard(t *testing.T) {
	var lines []string
	for i := 0; i < 20; i++ {
		lines = append(lines, fmt.Sprintf("line-%02d content", i))
	}
	tu, copied := newSelectionTestTUI(strings.Join(lines, "\n"), 30, 5)
	pad := tu.leftPadding

	tu.Update(tea.MouseClickMsg{X: pad + 0, Y: 1, Button: tea.MouseLeft})
	tu.Update(tea.MouseMotionMsg{X: pad + 6, Y: 3, Button: tea.MouseLeft})
	tu.Update(tea.MouseWheelMsg{X: pad + 6, Y: 3, Button: tea.MouseWheelDown})
	if tu.vp.YOffset() == 0 {
		t.Fatalf("expected wheel to scroll viewport")
	}

	// 流式输出刷新期间保持拖选不强行跳底
	savedOffset := tu.vp.YOffset()
	tu.applyViewText(strings.Join(append(lines, "line-20 new"), "\n"))
	if tu.vp.YOffset() != savedOffset {
		t.Fatalf("applyViewText jumped scroll during drag: %d -> %d", savedOffset, tu.vp.YOffset())
	}

	_, cmd := tu.Update(tea.MouseReleaseMsg{X: pad + 6, Y: 3, Button: tea.MouseLeft})
	execCopyCmd(cmd)
	if len(*copied) != 1 || !strings.HasPrefix((*copied)[0], "line-01") || !strings.Contains((*copied)[0], "line-06") {
		t.Fatalf("scrolled drag copied unexpected text: %q", *copied)
	}
}

func TestSelectionCancelOnEscAndResize(t *testing.T) {
	tu, copied := newSelectionTestTUI("hello world\nsecond line", 40, 4)
	pad := tu.leftPadding

	tu.Update(tea.MouseClickMsg{X: pad + 0, Y: 0, Button: tea.MouseLeft})
	tu.Update(tea.MouseMotionMsg{X: pad + 4, Y: 0, Button: tea.MouseLeft})
	tu.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if tu.sel.pressed || tu.sel.hasSelection() {
		t.Fatalf("Esc must cancel active drag")
	}
	_, cmd := tu.Update(tea.MouseReleaseMsg{X: pad + 4, Y: 0, Button: tea.MouseLeft})
	if cmd != nil || len(*copied) != 0 {
		t.Fatalf("release after Esc cancel must not copy")
	}

	tu.Update(tea.MouseClickMsg{X: pad + 0, Y: 0, Button: tea.MouseLeft})
	tu.Update(tea.MouseMotionMsg{X: pad + 4, Y: 0, Button: tea.MouseLeft})
	tu.Update(tea.WindowSizeMsg{Width: 60, Height: 20})
	if tu.sel.pressed || tu.sel.hasSelection() {
		t.Fatalf("resize must clear selection")
	}
}

func TestShouldUseLocalClipboardEnvGuards(t *testing.T) {
	t.Setenv("SSH_TTY", "")
	t.Setenv("SSH_CONNECTION", "")
	t.Setenv("SSH_CLIENT", "")
	t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
	t.Setenv("WSL_INTEROP", "")
	t.Setenv("DISPLAY", ":0")
	if shouldUseLocalClipboard() {
		t.Fatalf("WSL must skip local clipboard fallback to avoid clip.exe GBK corruption")
	}

	t.Setenv("WSL_DISTRO_NAME", "")
	t.Setenv("SSH_TTY", "/dev/pts/1")
	if shouldUseLocalClipboard() {
		t.Fatalf("SSH session must skip local clipboard fallback")
	}
}
