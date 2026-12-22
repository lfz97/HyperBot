package tui

import (
	"strings"
	"testing"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestRenderQueuedBarVisualAndTruncation(t *testing.T) {
	if got := renderQueuedBar(nil, 0, 80); got != "" {
		t.Fatalf("empty queued items must render empty, got %q", got)
	}

	rendered := renderQueuedBar([]string{
		"first\nline\twith  \x1b[31mcolor\x1b[0m",
		strings.Repeat("很长中文", 30),
	}, 0, 40)
	plain := ansi.Strip(rendered)
	lines := strings.Split(plain, "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines (header + 2 items), got %d:\n%s", len(lines), plain)
	}
	for _, ln := range lines {
		if !strings.HasPrefix(ln, "│ ") {
			t.Fatalf("line missing left border alignment: %q", ln)
		}
		if w := ansi.StringWidth(ln); w > 40 {
			t.Fatalf("line width %d exceeds 40: %q", w, ln)
		}
	}
	if !strings.Contains(lines[0], "Queued") || !strings.Contains(lines[0], "2/3") || !strings.Contains(lines[0], "↑ recall") {
		t.Fatalf("header missing expected labels: %q", lines[0])
	}
	if !strings.Contains(lines[1], "1. first line") || !strings.Contains(lines[1], "with color") || strings.Contains(lines[1], "\x1b") {
		t.Fatalf("first line not compacted/stripped: %q", lines[1])
	}
	if !strings.HasSuffix(strings.TrimRight(lines[2], " "), "…") {
		t.Fatalf("long second line should truncate with ellipsis: %q", lines[2])
	}

	// 窄宽度下自动隐藏提示后缀且严格不超宽
	narrow := ansi.Strip(renderQueuedBar([]string{"alpha"}, 0, 14))
	narrowHeader := strings.Split(narrow, "\n")[0]
	if strings.Contains(narrowHeader, "↑ recall") || ansi.StringWidth(narrowHeader) > 14 {
		t.Fatalf("narrow header should degrade cleanly within width 14: %q", narrowHeader)
	}
}

func TestRenderDeferredBarAndRecallIsolation(t *testing.T) {
	// 1. 仅存在后台定时任务时：渲染只读 Scheduled 提示条，绝不出现 Queued / ↑ recall。
	onlyDeferred := ansi.Strip(renderQueuedBar(nil, 2, 60))
	if !strings.Contains(onlyDeferred, "Scheduled") || !strings.Contains(onlyDeferred, "2 pending") || !strings.Contains(onlyDeferred, "runs after turn") {
		t.Fatalf("unexpected deferred-only bar: %q", onlyDeferred)
	}
	if strings.Contains(onlyDeferred, "Queued") || strings.Contains(onlyDeferred, "↑ recall") {
		t.Fatalf("deferred-only bar must not show user steer recall labels: %q", onlyDeferred)
	}

	// 2. 同时存在用户插队与后台定时任务时：分块堆叠，各自职责清晰。
	both := ansi.Strip(renderQueuedBar([]string{"user follow-up"}, 1, 60))
	lines := strings.Split(both, "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 lines (user header + item + scheduled bar), got %d:\n%s", len(lines), both)
	}
	if !strings.Contains(lines[0], "Queued") || !strings.Contains(lines[1], "user follow-up") || !strings.Contains(lines[2], "Scheduled") {
		t.Fatalf("unexpected combined layout:\n%s", both)
	}

	// 3. 仅有 deferred 时，↑ / alt+up / esc 均不会把后台任务抽回输入框。
	tu, e := newSlashTestTUI()
	tu.running = true
	e.deferred = 2
	_, _ = tu.mainKeyHandler(specialKey(tea.KeyUp), "up")
	_, _ = tu.mainKeyHandler(tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt}, "alt+up")
	_, _ = tu.mainKeyHandler(specialKey(tea.KeyEscape), "esc")
	if got := tu.ta.Value(); got != "" {
		t.Fatalf("recall keys must never pull deferred tasks into textarea, got %q", got)
	}
	if e.deferred != 2 {
		t.Fatalf("recall keys must not mutate deferred count, got %d", e.deferred)
	}
}

func TestQueuedRecallKeysConservativeUpAltUpAndEsc(t *testing.T) {
	// 1. 保守派 up：空框抽回队尾，非空框透传 textarea 不抽回
	tu, e := newSlashTestTUI()
	e.queued = []string{"first", "second"}
	tu.running = true

	_, _ = tu.mainKeyHandler(specialKey(tea.KeyUp), "up")
	if got := tu.ta.Value(); got != "second" {
		t.Fatalf("up on empty input = %q, want %q", got, "second")
	}
	if e.popCalls != 1 || len(e.queued) != 1 || e.queued[0] != "first" {
		t.Fatalf("after first up: popCalls=%d queued=%v", e.popCalls, e.queued)
	}

	// 非空框按 up 不应再抽回 "first"
	_, _ = tu.mainKeyHandler(specialKey(tea.KeyUp), "up")
	if got := tu.ta.Value(); got != "second" {
		t.Fatalf("up on non-empty input must not recall: got %q", got)
	}
	if e.popCalls != 1 || len(e.queued) != 1 {
		t.Fatalf("up on non-empty input must not pop queue: popCalls=%d queued=%v", e.popCalls, e.queued)
	}

	// 2. alt+up：有草稿时也抽回并拼在草稿前面
	_, _ = tu.mainKeyHandler(tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModAlt}, "alt+up")
	if got := tu.ta.Value(); got != "first\n\nsecond" {
		t.Fatalf("alt+up with draft = %q, want %q", got, "first\\n\\nsecond")
	}
	if e.popCalls != 2 || len(e.queued) != 0 {
		t.Fatalf("after alt+up: popCalls=%d queued=%v", e.popCalls, e.queued)
	}

	// 3. 运行态 esc：原子调用 InterruptAndDrainQueued，抽回内容拼在草稿前
	tu2, e2 := newSlashTestTUI()
	tu2.running = true
	tu2.ta.SetValue("my draft")
	e2.queued = []string{"q1", "q2"}
	_, _ = tu2.mainKeyHandler(specialKey(tea.KeyEscape), "esc")
	if e2.interruptCalls != 1 || len(e2.queued) != 0 {
		t.Fatalf("running esc calls=%d queued=%v", e2.interruptCalls, e2.queued)
	}
	if got := tu2.ta.Value(); got != "q1\n\nq2\n\nmy draft" {
		t.Fatalf("running esc restored = %q, want %q", got, "q1\\n\\nq2\\n\\nmy draft")
	}

	// 4. 空闲态 esc：若仍有残留队列，调 DrainQueued 回填而不触发 Interrupt
	tu3, e3 := newSlashTestTUI()
	tu3.running = false
	tu3.ta.SetValue("tail draft")
	e3.queued = []string{"leftover"}
	_, _ = tu3.mainKeyHandler(specialKey(tea.KeyEscape), "esc")
	if e3.interruptCalls != 0 || e3.drainCalls != 1 || len(e3.queued) != 0 {
		t.Fatalf("idle esc interruptCalls=%d drainCalls=%d queued=%v", e3.interruptCalls, e3.drainCalls, e3.queued)
	}
	if got := tu3.ta.Value(); got != "leftover\n\ntail draft" {
		t.Fatalf("idle esc restored = %q, want %q", got, "leftover\\n\\ntail draft")
	}
}

func TestQueuedBarLayoutOrderBottomFollowAndNotice(t *testing.T) {
	eng := &fakeView{
		todos:  []api.TodoItem{{Content: "task A", ActiveForm: "doing A", Status: api.TodoInProgress}},
		queued: []string{"queued one", "queued two"},
	}
	tu := NewTui(eng)
	tu.ta, _ = NewPrettyTextArea(90, 1, 0)
	tu.width, tu.height = 100, 24
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-1"})
	tu.recalcComponentSize()
	tu.vp.SetContent(strings.Repeat("line\n", 200))
	tu.vp.GotoBottom()
	if !tu.vp.AtBottom() {
		t.Fatal("precondition: viewport not at bottom")
	}

	frame, ok := tu.pullOnce(96)
	if !ok {
		t.Fatal("pullOnce failed")
	}
	if frame.queued == "" {
		t.Fatal("expected frame.queued to be rendered")
	}

	updated, _ := tu.applyFrame(frame)
	tu = updated.(*TUI)
	if !tu.vp.AtBottom() {
		t.Fatalf("viewport lost bottom follow after queued bar shrank it (offset=%d)", tu.vp.YOffset())
	}

	screen := ansi.Strip(tu.draw())
	todoIdx := strings.Index(screen, "│ Tasks")
	queuedIdx := strings.Index(screen, "│ Queued")
	taIdx := strings.Index(screen, "╭")
	if todoIdx == -1 || queuedIdx == -1 || taIdx == -1 || !(todoIdx < queuedIdx && queuedIdx < taIdx) {
		t.Fatalf("unexpected vertical layout order todo=%d queued=%d ta=%d:\n%s", todoIdx, queuedIdx, taIdx, screen)
	}

	if got := noticeText("queue_full", map[string]string{"max": "3"}); got != "message queue full (max 3)" {
		t.Fatalf("noticeText(queue_full, max=3) = %q", got)
	}
	if got := noticeText("queue_full", nil); got != "message queue full" {
		t.Fatalf("noticeText(queue_full, nil) = %q", got)
	}
}
