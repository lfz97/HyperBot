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

func newScrollBtnTestTUI(w, h, lineCount int) *TUI {
	tu := NewTUI(&fakeView{})
	tu.ta, _ = newMainTextArea(w-tu.leftPadding-tu.rightPadding, 1, 0)
	tu.width, tu.height = w, h
	tu.recalcComponentSize()
	if lineCount > 0 {
		lines := make([]string, lineCount)
		for i := range lines {
			lines[i] = fmt.Sprintf("msg-line-%02d", i)
		}
		tu.applyViewText(strings.Join(lines, "\n"))
		tu.recalcComponentSize()
	}
	return tu
}

func TestScrollBottomButtonHiddenWhenEmptyShortOrAtBottom(t *testing.T) {
	// Empty
	tu := newScrollBtnTestTUI(60, 20, 0)
	if _, _, _, ok := tu.scrollBottomButtonRect(); ok {
		t.Fatal("button must be hidden when viewport is empty")
	}
	footer := tu.renderViewportFooter()
	if footer != strings.Repeat(" ", tu.vp.Width()) {
		t.Fatalf("empty footer = %q, want %d spaces", footer, tu.vp.Width())
	}

	// Short (fits completely inside viewport)
	tu = newScrollBtnTestTUI(60, 20, 5)
	if _, _, _, ok := tu.scrollBottomButtonRect(); ok {
		t.Fatal("button must be hidden when content fits without scrolling")
	}
	if got := tu.renderViewportFooter(); got != strings.Repeat(" ", tu.vp.Width()) {
		t.Fatalf("short footer = %q, want %d spaces", got, tu.vp.Width())
	}

	// Overflowing but at bottom
	tu = newScrollBtnTestTUI(60, 20, 40)
	tu.vp.GotoBottom()
	if _, _, _, ok := tu.scrollBottomButtonRect(); ok {
		t.Fatal("button must be hidden when viewport is at bottom")
	}
	if got := tu.renderViewportFooter(); got != strings.Repeat(" ", tu.vp.Width()) {
		t.Fatalf("at-bottom footer = %q, want %d spaces", got, tu.vp.Width())
	}
}

func TestScrollBottomButtonGeometryNoOverlapNoJitter(t *testing.T) {
	tu := newScrollBtnTestTUI(60, 20, 40)
	tu.vp.GotoBottom()
	bottomScreen := tu.draw()
	bottomHeight := strings.Count(bottomScreen, "\n") + 1

	tu.vp.GotoTop()
	x0, x1, btnY, ok := tu.scrollBottomButtonRect()
	if !ok {
		t.Fatal("button must be visible when scrolled up")
	}
	if btnY != tu.vp.Height() {
		t.Fatalf("btnY=%d, want vp.Height()=%d", btnY, tu.vp.Height())
	}

	// Capture raw viewport lines before drawing to ensure zero overlap.
	vpLines := strings.Split(tu.vp.View(), "\n")
	scrolledScreen := tu.draw()
	scrolledHeight := strings.Count(scrolledScreen, "\n") + 1
	if scrolledHeight != bottomHeight {
		t.Fatalf("frame height jittered: atBottom=%d scrolled=%d", bottomHeight, scrolledHeight)
	}

	screenLines := strings.Split(scrolledScreen, "\n")
	for i := 0; i < tu.vp.Height(); i++ {
		got := ansi.Strip(screenLines[i])
		want := strings.Repeat(" ", tu.leftPadding) + ansi.Strip(vpLines[i]) + strings.Repeat(" ", tu.rightPadding)
		if got != want {
			t.Fatalf("viewport row %d altered:\ngot:  %q\nwant: %q", i, got, want)
		}
	}

	// Verify footer row aligns pill exactly at [x0, x1) with exact terminal width.
	footerLine := screenLines[btnY]
	if gotW := ansi.StringWidth(footerLine); gotW != tu.width {
		t.Fatalf("footer line width = %d, want %d (%q)", gotW, tu.width, ansi.Strip(footerLine))
	}
	plainFooter := ansi.Strip(footerLine)
	pillSegment := ansi.Cut(plainFooter, x0, x1)
	if !strings.Contains(pillSegment, scrollBottomLabelFull) {
		t.Fatalf("pill segment at [%d,%d) = %q, want %q", x0, x1, pillSegment, scrollBottomLabelFull)
	}
	if strings.TrimSpace(ansi.Cut(plainFooter, 0, x0)) != "" {
		t.Fatalf("expected blank area before x0=%d, got %q", x0, ansi.Cut(plainFooter, 0, x0))
	}
	if strings.TrimSpace(ansi.Cut(plainFooter, x1, tu.width)) != "" {
		t.Fatalf("expected blank right padding from x1=%d, got %q", x1, ansi.Cut(plainFooter, x1, tu.width))
	}
}

func TestScrollBottomButtonClickJumpsClearsAnchorAndResumesFollow(t *testing.T) {
	tu := newScrollBtnTestTUI(60, 20, 40)
	tu.vp.GotoTop()
	tu.anchor = &scrollAnchor{id: "tool:1", row: 2, ver: 1}
	x0, x1, btnY, ok := tu.scrollBottomButtonRect()
	if !ok {
		t.Fatal("expected visible scroll-to-bottom button")
	}

	// Click right inside the pill.
	tu.Update(tea.MouseClickMsg{X: (x0 + x1) / 2, Y: btnY, Button: tea.MouseLeft})
	if !tu.vp.AtBottom() {
		t.Fatalf("left-click on button must jump to bottom (offset=%d)", tu.vp.YOffset())
	}
	if tu.anchor != nil {
		t.Fatal("left-click on button must clear pending collapse anchor")
	}
	if tu.sel.pressed {
		t.Fatal("button click must not leave selection pressed")
	}
	if _, _, _, stillOK := tu.scrollBottomButtonRect(); stillOK {
		t.Fatal("button must hide immediately after jumping to bottom")
	}

	// Paired release must be ignored cleanly.
	_, cmd := tu.Update(tea.MouseReleaseMsg{X: (x0 + x1) / 2, Y: btnY, Button: tea.MouseLeft})
	if cmd != nil {
		t.Fatalf("paired release after button click must return nil cmd, got %v", cmd)
	}

	// Streaming updates must auto-follow the bottom again.
	lines := make([]string, 45)
	for i := range lines {
		lines[i] = fmt.Sprintf("msg-line-%02d", i)
	}
	tu.applyViewText(strings.Join(lines, "\n"))
	tu.recalcComponentSize()
	if !tu.vp.AtBottom() {
		t.Fatalf("viewport failed to resume auto-follow after jumping to bottom (offset=%d)", tu.vp.YOffset())
	}
}

func TestScrollBottomButtonNonHitsAndModalGuards(t *testing.T) {
	tu := newScrollBtnTestTUI(60, 20, 40)
	tu.vp.GotoTop()
	x0, x1, btnY, ok := tu.scrollBottomButtonRect()
	if !ok {
		t.Fatal("expected visible button")
	}

	nonHits := []struct {
		name string
		msg  tea.MouseClickMsg
	}{
		{"left blank footer", tea.MouseClickMsg{X: x0 - 1, Y: btnY, Button: tea.MouseLeft}},
		{"right padding past pill", tea.MouseClickMsg{X: x1, Y: btnY, Button: tea.MouseLeft}},
		{"row above footer", tea.MouseClickMsg{X: x0, Y: btnY - 1, Button: tea.MouseLeft}},
		{"row below footer", tea.MouseClickMsg{X: x0, Y: btnY + 1, Button: tea.MouseLeft}},
		{"right click on pill", tea.MouseClickMsg{X: x0, Y: btnY, Button: tea.MouseRight}},
	}
	for _, tc := range nonHits {
		tu.vp.GotoTop()
		tu.Update(tc.msg)
		tu.Update(tea.MouseReleaseMsg{X: tc.msg.X, Y: tc.msg.Y, Button: tc.msg.Button})
		if tu.vp.AtBottom() {
			t.Fatalf("%s must not jump to bottom", tc.name)
		}
	}

	// Modal guards: statusModal and slashPopup must block clicks on the button.
	tu.vp.GotoTop()
	tu.statusModal.visible = true
	tu.Update(tea.MouseClickMsg{X: x0, Y: btnY, Button: tea.MouseLeft})
	if tu.vp.AtBottom() {
		t.Fatal("click with visible statusModal must not jump to bottom")
	}
	tu.statusModal.visible = false

	tu.slashPopup.setItems([]api.SkillItem{{Cmd: "/help", Desc: "help"}})
	tu.slashPopup.switchVisibility(true)
	tu.Update(tea.MouseClickMsg{X: x0, Y: btnY, Button: tea.MouseLeft})
	if tu.vp.AtBottom() {
		t.Fatal("click with visible slashPopup must not jump to bottom")
	}
}

func TestScrollBottomButtonDragAcrossDoesNotJump(t *testing.T) {
	tu := newScrollBtnTestTUI(60, 20, 40)
	var copied []string
	tu.clipboardWrite = func(s string) {
		copied = append(copied, s)
	}
	tu.vp.GotoTop()
	x0, _, btnY, ok := tu.scrollBottomButtonRect()
	if !ok {
		t.Fatal("expected visible button")
	}

	pad := tu.leftPadding
	tu.Update(tea.MouseClickMsg{X: pad + 0, Y: 0, Button: tea.MouseLeft})
	tu.Update(tea.MouseMotionMsg{X: x0, Y: btnY, Button: tea.MouseLeft})
	_, cmd := tu.Update(tea.MouseReleaseMsg{X: x0, Y: btnY, Button: tea.MouseLeft})
	execCopyCmd(cmd)

	if tu.vp.AtBottom() {
		t.Fatal("dragging from viewport and releasing on button must not jump to bottom")
	}
	if len(copied) != 1 || copied[0] == "" {
		t.Fatalf("expected dragged text copied, got %q", copied)
	}
}

func TestScrollBottomPillStylesAndResponsiveWidths(t *testing.T) {
	idle := renderScrollBottomPill(40, false)
	active := renderScrollBottomPill(40, true)
	if idle == active {
		t.Fatal("running=true must render a distinct active style from running=false")
	}
	for name, s := range map[string]string{"idle": idle, "active": active} {
		if strings.Contains(s, "\x1b[4") || strings.Contains(s, ";48;") {
			t.Fatalf("%s button must not set background fill: %q", name, s)
		}
	}
	if !strings.Contains(active, "0;164;255") {
		t.Fatalf("expected active button to use cInfo (#00A4FF), got %q", active)
	}

	fullW := lipgloss.Width(idle)
	if got := ansi.Strip(renderScrollBottomPill(fullW, false)); !strings.Contains(got, scrollBottomLabelFull) {
		t.Fatalf("exact full width %d should render full label, got %q", fullW, got)
	}
	narrow := renderScrollBottomPill(fullW-1, false)
	if got := ansi.Strip(narrow); !strings.Contains(got, scrollBottomLabelCompact) || strings.Contains(got, "Bottom") {
		t.Fatalf("narrow width %d should fall back to compact label, got %q", fullW-1, got)
	}
	if got := renderScrollBottomPill(0, false); got != "" {
		t.Fatalf("width 0 should return empty pill, got %q", got)
	}

	// Ultra-narrow TUI draw must not overflow.
	tu := newScrollBtnTestTUI(4, 20, 40)
	tu.vp.GotoTop()
	if _, _, _, ok := tu.scrollBottomButtonRect(); ok {
		t.Fatal("expected button hidden at viewport width 0")
	}
	if got := ansi.StringWidth(tu.renderViewportFooter()); got > tu.vp.Width() {
		t.Fatalf("footer width %d > vp width %d", got, tu.vp.Width())
	}
}

func TestScrollBottomButtonLayoutOrderWithTodoAndQueued(t *testing.T) {
	tu := newScrollBtnTestTUI(80, 24, 50)
	tu.todoText = renderTodoBar([]api.TodoItem{{Content: "task A", ActiveForm: "doing A", Status: api.TodoInProgress}}, tu.componentWidth())
	tu.queuedText = renderQueuedBar([]string{"queued item"}, 0, tu.componentWidth())
	tu.recalcComponentSize()
	tu.vp.GotoTop()

	screen := ansi.Strip(tu.draw())
	pillIdx := strings.Index(screen, scrollBottomLabelFull)
	todoIdx := strings.Index(screen, "│ Tasks")
	queuedIdx := strings.Index(screen, "│ Queued")
	taIdx := strings.Index(screen, "╭")
	if pillIdx == -1 || todoIdx == -1 || queuedIdx == -1 || taIdx == -1 {
		t.Fatalf("missing layout elements pill=%d todo=%d queued=%d ta=%d:\n%s", pillIdx, todoIdx, queuedIdx, taIdx, screen)
	}
	if !(pillIdx < todoIdx && todoIdx < queuedIdx && queuedIdx < taIdx) {
		t.Fatalf("unexpected layout order pill=%d todo=%d queued=%d ta=%d:\n%s", pillIdx, todoIdx, queuedIdx, taIdx, screen)
	}

	x0, x1, btnY, ok := tu.scrollBottomButtonRect()
	if !ok {
		t.Fatal("expected visible button with todo and queued bars")
	}
	lines := strings.Split(screen, "\n")
	if !strings.Contains(ansi.Cut(lines[btnY], x0, x1), scrollBottomLabelFull) {
		t.Fatalf("button rect [%d,%d)@%d does not match drawn line %q", x0, x1, btnY, lines[btnY])
	}
	tu.Update(tea.MouseClickMsg{X: (x0 + x1) / 2, Y: btnY, Button: tea.MouseLeft})
	if !tu.vp.AtBottom() {
		t.Fatalf("click with todo+queued bars must jump to bottom (offset=%d)", tu.vp.YOffset())
	}
}
