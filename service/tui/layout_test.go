package tui

import (
	"strings"
	"testing"
	"time"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestRecalcComponentSizeKeepsBottomFollow(t *testing.T) {
	tu := NewTUI(&fakeView{})
	ta, _ := newMainTextArea(90, 1, 0)
	tu.ta = ta
	tu.width, tu.height = 100, 24
	tu.recalcComponentSize()

	tu.vp.SetContent(strings.Repeat("line\n", 200))
	tu.vp.GotoBottom()
	if !tu.vp.AtBottom() {
		t.Fatalf("precondition: viewport not at bottom")
	}

	tu.todoText = strings.Repeat("[TODO] item\n", 8)
	tu.recalcComponentSize()
	if !tu.vp.AtBottom() {
		t.Fatalf("viewport lost bottom follow after todo bar shrank it (offset=%d)", tu.vp.YOffset())
	}
}

func TestRecalcComponentSizeShrinksToContentAndCapsAtAvailable(t *testing.T) {
	tu := NewTUI(&fakeView{})
	ta, _ := newMainTextArea(90, 1, 0)
	tu.ta = ta
	tu.width, tu.height = 100, 30

	tu.recalcComponentSize()
	if got := tu.vp.Height(); got != 1 {
		t.Fatalf("empty viewport height = %d, want 1", got)
	}

	tu.applyViewText("\nline1\nline2\nline3\nline4\nline5")
	tu.recalcComponentSize()
	if got := tu.vp.Height(); got != 6 {
		t.Fatalf("banner viewport height = %d, want 6 (footer provides the 1 gap row)", got)
	}
	if !tu.vp.AtBottom() || tu.vp.YOffset() != 0 {
		t.Fatalf("banner state broken: atBottom=%v yOffset=%d", tu.vp.AtBottom(), tu.vp.YOffset())
	}

	tu.applyViewText(strings.Repeat("msg\n", 40))
	tu.recalcComponentSize()
	if got := tu.vp.Height(); got != 25 {
		t.Fatalf("full viewport height = %d, want 25 (30 - 3 ta - 1 bottom - 1 footer)", got)
	}
	if !tu.vp.AtBottom() {
		t.Fatalf("full viewport lost bottom follow (offset=%d)", tu.vp.YOffset())
	}
	if screenH := strings.Count(tu.draw(), "\n") + 1; screenH != 30 {
		t.Fatalf("full rendered frame height = %d, want 30", screenH)
	}

	tu.applyViewText("")
	tu.recalcComponentSize()
	if got := tu.vp.Height(); got != 1 {
		t.Fatalf("cleared viewport height = %d, want 1", got)
	}
	if screenH := strings.Count(tu.draw(), "\n") + 1; screenH != 30 {
		t.Fatalf("full rendered frame height = %d, want 30", screenH)
	}
}

func TestRecalcPaddingFullWidth(t *testing.T) {
	cases := []struct {
		width  int
		wantCW int
	}{
		{100, 96},
		{170, 166},
		{184, 180},
		{240, 236},
		{241, 237},
		{300, 296},
	}
	for _, c := range cases {
		tt := &TUI{leftPadding: 2, rightPadding: 2}
		tt.width = c.width
		if tt.leftPadding != 2 || tt.rightPadding != 2 {
			t.Errorf("width=%d: paddings=(%d,%d), want (2,2)",
				c.width, tt.leftPadding, tt.rightPadding)
		}
		if got := tt.componentWidth(); got != c.wantCW {
			t.Errorf("width=%d: componentWidth=%d, want %d", c.width, got, c.wantCW)
		}
	}
}

func TestFullWidthRendering(t *testing.T) {
	const fullW = 236

	longSentence := strings.Repeat("alpha beta gamma delta ", 16)
	for name, rendered := range map[string]string{
		"thinking": renderThinking(longSentence, fullW),
		"warn":     warnView(longSentence, fullW),
		"error":    errView(longSentence, fullW),
		"summary":  summaryView(longSentence, fullW),
		"body":     renderBody(longSentence, fullW),
		"user":     userBlock(longSentence, fullW),
	} {
		maxW := 0
		for _, ln := range strings.Split(rendered, "\n") {
			lw := ansi.StringWidth(ln)
			if lw > maxW {
				maxW = lw
			}
			if lw > fullW {
				t.Errorf("%s line width = %d > %d: %q", name, lw, fullW, ansi.Strip(ln))
			}
		}
		if maxW <= 180 {
			t.Errorf("%s did not utilize full width beyond 180 cols (max width=%d)", name, maxW)
		}
	}

	longCodeLine := "var longIdentifier = \"" + strings.Repeat("x", 180) + "\""
	wideFence := "```go\n" + longCodeLine + "\n```"
	bodyOut := renderBody(wideFence, fullW)
	maxBodyW := 0
	for _, ln := range strings.Split(bodyOut, "\n") {
		lw := ansi.StringWidth(ln)
		if lw > maxBodyW {
			maxBodyW = lw
		}
		if lw > fullW {
			t.Errorf("wide renderBody line width = %d > %d: %q", lw, fullW, ansi.Strip(ln))
		}
	}
	if maxBodyW <= 180 {
		t.Errorf("wide fenced renderBody did not expand beyond 180 cols (max width=%d)", maxBodyW)
	}

	out := (&toolRenderer{}).toolView("read_file", []byte(`{"Path":"x.go"}`), `{"Content":`+`"`+strings.ReplaceAll(longCodeLine, `"`, `\"`)+`"}`, fullW)
	if strings.Contains(ansi.Strip(out), "…") {
		t.Errorf("203-col code line should not truncate at w=%d:\n%s", fullW, ansi.Strip(out))
	}

	fake := &fakeView{records: []api.Record{
		{Type: api.RecMessage, Msg: &api.Message{Role: "assistant", Content: longSentence}},
	}}
	tu := NewTUI(fake)
	tu.pull.width = fullW
	view, _ := tu.composeView(tu.pull)
	maxComposeW := 0
	for _, ln := range strings.Split(view, "\n") {
		lw := ansi.StringWidth(ln)
		if lw > maxComposeW {
			maxComposeW = lw
		}
		if lw > fullW {
			t.Errorf("composeView line width = %d > %d: %q", lw, fullW, ansi.Strip(ln))
		}
	}
	if maxComposeW <= 180 {
		t.Errorf("composeView did not expand beyond 180 cols (max width=%d)", maxComposeW)
	}
}

func TestComposeHintFitsWidth(t *testing.T) {
	for _, w := range []int{120, 80, 71, 70, 60, 52, 51, 40, 24, 20, 0} {
		for _, running := range []bool{false, true} {
			h := ansi.Strip(composeHintForWidth(running, w-hintSpinnerW))
			limit := max(1, w-hintSpinnerW)
			if got := ansi.StringWidth(h); got > limit {
				t.Errorf("w=%d running=%v: hint width %d > %d: %q", w, running, got, limit, h)
			}
			if h == "" {
				t.Errorf("w=%d running=%v: empty hint", w, running)
			}
		}
	}
}

func TestBottomBarAgentBadgeAndResponsiveWidths(t *testing.T) {
	newTestBottom := func(agent, notice string, width int) *bottom {
		b := &bottom{
			spinner: newSpinner(defaultDynamicSpinner, defaultStaticSpinner, 60*time.Millisecond),
		}
		b.SetWidth(width)
		b.setAgentLabel(agent)
		b.SetNotice(notice)
		return b
	}

	names := []string{
		"",
		"HyperBot",
		"代码审计助手",
		"ultra-long-engineering-assistant-name",
		"这是一个非常非常长超过限制的中文智能体名称",
	}
	widths := []int{120, 72, 44, 36, 20, 14, 12}

	for _, name := range names {
		for _, w := range widths {
			for _, notice := range []string{
				"",
				composeHintForWidth(false, bottomRightAvailWidth(w, name)),
				composeHintForWidth(true, bottomRightAvailWidth(w, name)),
				noticeWarning(strings.Repeat("warning detail ", 10)),
			} {
				b := newTestBottom(name, notice, w)
				view := b.View()
				if strings.Contains(view, "\n") {
					t.Fatalf("agent=%q w=%d: bottom view spans multiple lines: %q", name, w, view)
				}
				if got := ansi.StringWidth(view); got > w {
					t.Fatalf("agent=%q w=%d: bottom width %d > %d (%q)", name, w, got, w, ansi.Strip(view))
				}
			}
		}
	}

	// 正常宽度下右对齐绿色高亮展示目标名，且不带背景色块样式
	for _, name := range []string{"HyperBot", "代码审计助手"} {
		for _, n := range []string{"", composeHintForWidth(false, bottomRightAvailWidth(120, name))} {
			b := newTestBottom(name, n, 120)
			view := b.View()
			stripped := ansi.Strip(view)
			if view == stripped {
				t.Fatalf("agent=%q: expected ANSI green highlight styling on bottom view", name)
			}
			if strings.Contains(view, "\x1b[4") || strings.Contains(view, ";48;") {
				t.Fatalf("agent=%q: agent badge must use foreground highlight without background pill: %q", name, view)
			}
			if !strings.HasSuffix(stripped, name) {
				t.Fatalf("agent=%q notice=%q: expected agent name right-aligned, got %q", name, n, stripped)
			}
			if w := ansi.StringWidth(view); w != 120 {
				t.Fatalf("agent=%q notice=%q: bottom width = %d, want 120", name, n, w)
			}
		}
	}

	// 超长名称在宽终端按 bottomAgentMaxW 截断
	longName := "ultra-long-engineering-assistant-name"
	bLong := newTestBottom(longName, "", 120)
	badge := renderBottomAgentBadge(longName, 120)
	if strings.Contains(badge, "\x1b[4") || strings.Contains(badge, ";48;") {
		t.Fatalf("badge must not set background color: %q", badge)
	}
	if !strings.Contains(ansi.Strip(badge), "…") {
		t.Fatalf("expected long agent badge to truncate with ellipsis, got %q", ansi.Strip(badge))
	}
	if w := ansi.StringWidth(badge); w > bottomAgentMaxW {
		t.Fatalf("badge width = %d > max %d", w, bottomAgentMaxW)
	}
	if !strings.HasSuffix(ansi.Strip(bLong.View()), ansi.Strip(badge)) {
		t.Fatalf("expected bottom view to right-align truncated badge, got %q", ansi.Strip(bLong.View()))
	}

	// 极窄终端（如 w=14）自动隐藏徽章，保证 spinner 与单行约束不溢出
	if badge := renderBottomAgentBadge("HyperBot", 14); badge != "" {
		t.Fatalf("expected badge hidden at w=14, got %q", ansi.Strip(badge))
	}

	// 控制字符/换行折叠
	bCtrl := newTestBottom("  Ops\nBot\t01  ", "", 100)
	if !strings.Contains(ansi.Strip(bCtrl.View()), "Ops Bot 01") {
		t.Fatalf("expected compacted agent name, got %q", ansi.Strip(bCtrl.View()))
	}
}

func TestBottomBarFollowsCurrentAgentLifecycle(t *testing.T) {
	// 1. 单 Agent 启动经 pullOnce -> applyFrame 自动选中并同步高亮徽章
	singleFake := &fakeView{
		bootstrap: &api.BootstrapState{
			Ready:     true,
			HasModels: true,
			Agents:    []api.AgentSummary{{ID: "solo", Name: "Solo Bot", Model: "default"}},
		},
	}
	tu := NewTUI(singleFake)
	ta, _ := newMainTextArea(96, 1, 0)
	tu.ta = ta
	tu.width, tu.height = 100, 30
	tu.recalcComponentSize()

	frame, ok := tu.pullOnce(tu.componentWidth())
	if !ok {
		t.Fatal("first pullOnce failed")
	}
	tu.applyFrame(frame)

	view := tu.bottom.View()
	if view == ansi.Strip(view) || !strings.Contains(ansi.Strip(view), "Solo Bot") {
		t.Fatalf("expected highlighted Solo Bot badge after single-agent boot, got %q", ansi.Strip(view))
	}
	if strings.Contains(view, "\n") || ansi.StringWidth(view) > tu.componentWidth() {
		t.Fatalf("bottom view exceeded single-line or componentWidth (%d): %q", tu.componentWidth(), ansi.Strip(view))
	}

	// 下一帧 pullOnce 经原子快照扣除徽章宽度后重新计算提示文本，整行不越界
	tu.pull.lastCompose = time.Time{}
	next, ok := tu.pullOnce(tu.componentWidth())
	if !ok {
		t.Fatal("second pullOnce failed")
	}
	tu.applyFrame(next)
	if got := ansi.StringWidth(tu.bottom.View()); got > tu.componentWidth() {
		t.Fatalf("second frame bottom width %d > %d", got, tu.componentWidth())
	}

	// 2. 切换 Agent、重载改名、无展示名回退 agentID 及清空目标
	tu.recordBootstrapMeta(api.BootstrapState{
		Ready:     true,
		HasModels: true,
		Agents: []api.AgentSummary{
			{ID: "main", Name: "HyperBot", Model: "default"},
			{ID: "ops", Name: "Ops Bot", Model: "default"},
			{ID: "raw", Name: "", Model: "default"},
		},
	})
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-1"})
	if got := ansi.Strip(tu.bottom.View()); !strings.Contains(got, "HyperBot") {
		t.Fatalf("expected HyperBot badge, got %q", got)
	}

	tu.enterAgent("ops")
	if got := ansi.Strip(tu.bottom.View()); !strings.Contains(got, "Ops Bot") {
		t.Fatalf("expected Ops Bot badge after enterAgent, got %q", got)
	}

	tu.recordBootstrapMeta(api.BootstrapState{
		Ready:     true,
		HasModels: true,
		Agents: []api.AgentSummary{
			{ID: "main", Name: "HyperBot", Model: "default"},
			{ID: "ops", Name: "Ops Renamed", Model: "default"},
			{ID: "raw", Name: "", Model: "default"},
		},
	})
	if got := ansi.Strip(tu.bottom.View()); !strings.Contains(got, "Ops Renamed") {
		t.Fatalf("expected Ops Renamed badge after recordBootstrapMeta, got %q", got)
	}

	tu.enterAgent("raw")
	if got := ansi.Strip(tu.bottom.View()); !strings.Contains(got, "raw") {
		t.Fatalf("expected fallback to agentID 'raw' when Name empty, got %q", got)
	}

	tu.setTarget(api.SessionKey{AgentID: "unknown-id", UserID: "uid-test", SessionID: "sess-2"})
	if got := ansi.Strip(tu.bottom.View()); !strings.Contains(got, "unknown-id") {
		t.Fatalf("expected fallback to unknown agentID, got %q", got)
	}

	tu.setTarget(api.SessionKey{})
	if tu.bottom.agentLabel != "" || tu.currentAgentLabelSnapshot() != "" {
		t.Fatalf("expected empty bottom agent when target cleared, got bottom=%q snap=%q", tu.bottom.agentLabel, tu.currentAgentLabelSnapshot())
	}
}

func TestUserBlockPlainTextPreservesRawContentAndColor(t *testing.T) {
	longURL := "https://long.example.com/" + strings.Repeat("segment/", 8)
	raw := strings.Join([]string{
		"看下报错 https://api.example.com/v1/user_info?a=1_2",
		"# heading",
		"**bold** and `inline`",
		"",
		"```go",
		"  if err != nil {}",
		"```",
		"tag \x1b[31mred\x1b[0m",
		longURL,
	}, "\n")

	const w = 60
	rendered := userBlock(raw, w)
	if !strings.Contains(rendered, "38;2;221;216;255") {
		t.Fatalf("expected #DDD8FF foreground SGR in userBlock, got %q", rendered)
	}
	if !strings.Contains(rendered, "38;2;107;80;255") {
		t.Fatalf("expected #6B50FF border SGR in userBlock, got %q", rendered)
	}
	if strings.Contains(rendered, "\x1b[4m") || strings.Contains(rendered, ";4m") {
		t.Fatalf("plain userBlock must not apply underline SGR, got %q", rendered)
	}

	plain := ansi.Strip(rendered)
	lines := strings.Split(plain, "\n")
	for i, ln := range lines {
		if !strings.HasPrefix(ln, "│ ") {
			t.Fatalf("line %d missing left bar prefix: %q", i, ln)
		}
		if lw := ansi.StringWidth(ln); lw > w {
			t.Fatalf("line %d width %d exceeds %d: %q", i, lw, w, ln)
		}
	}

	for _, want := range []string{
		"https://api.example.com/v1/user_info?a=1_2",
		"# heading",
		"**bold** and `inline`",
		"```go",
		"│   if err != nil {}",
		"tag red",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("expected raw substring %q in plain output:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "\x1b") {
		t.Fatalf("unexpected escape sequence left after Strip: %q", plain)
	}
	// 第 4 行应为空行（仅保留左竖线与内边距，不被折叠掉）。
	if strings.TrimSpace(strings.TrimPrefix(lines[3], "│")) != "" {
		t.Fatalf("expected preserved internal blank line at index 3, got %q", lines[3])
	}

	// 超宽无空格 URL 按窄宽度折行不截断、不越界。
	narrow := ansi.Strip(userBlock(longURL, 40))
	narrowLines := strings.Split(narrow, "\n")
	if len(narrowLines) < 2 {
		t.Fatalf("expected long unbroken URL to wrap at w=40, got %d line(s):\n%s", len(narrowLines), narrow)
	}
	var joined strings.Builder
	for i, ln := range narrowLines {
		if !strings.HasPrefix(ln, "│ ") {
			t.Fatalf("narrow line %d missing prefix: %q", i, ln)
		}
		if lw := ansi.StringWidth(ln); lw > 40 {
			t.Fatalf("narrow line %d width %d > 40: %q", i, lw, ln)
		}
		joined.WriteString(strings.TrimRight(strings.TrimPrefix(ln, "│ "), " "))
	}
	if joined.String() != longURL {
		t.Fatalf("wrapped URL mismatch: got %q, want %q", joined.String(), longURL)
	}
}

func TestMainTextAreaNewlineAfterMultiLinePaste(t *testing.T) {
	ta, _ := newMainTextArea(60, 1, 0)

	ta, _ = ta.Update(tea.PasteMsg{Content: "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nl10"})
	if ta.Height() != 5 {
		t.Fatalf("Height after 10-line paste = %d, want 5", ta.Height())
	}
	if ta.LineCount() != 10 {
		t.Fatalf("LineCount after 10-line paste = %d, want 10", ta.LineCount())
	}

	ta, _ = ta.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt})
	if ta.LineCount() != 11 || ta.Height() != 5 {
		t.Fatalf("after alt+enter: LineCount=%d Height=%d, want 11 and 5", ta.LineCount(), ta.Height())
	}

	ta, _ = ta.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
	if ta.LineCount() != 12 || ta.Height() != 5 {
		t.Fatalf("after shift+enter: LineCount=%d Height=%d, want 12 and 5", ta.LineCount(), ta.Height())
	}

	ta, _ = ta.Update(tea.KeyPressMsg{Code: 'j', Mod: tea.ModCtrl})
	if ta.LineCount() != 13 || ta.Height() != 5 {
		t.Fatalf("after ctrl+j: LineCount=%d Height=%d, want 13 and 5", ta.LineCount(), ta.Height())
	}

	ta, _ = ta.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	if !strings.HasSuffix(ta.Value(), "\n\n\nx") {
		t.Fatalf("expected Value() to end with \\n\\n\\nx, got %q", ta.Value())
	}
}
