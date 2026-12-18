package tui

import (
	"strings"
	"testing"

	"HyperBot/service/api"
	"github.com/charmbracelet/x/ansi"
)

func TestComposeViewRendersEngineTodoSnapshot(t *testing.T) {
	// TUI 不再解析 records，只渲染引擎给出的待办快照。
	eng := &fakeView{todos: []api.TodoItem{
		{Content: "读取配置", ActiveForm: "正在读取配置", Status: api.TodoCompleted},
		{Content: "修复渲染", ActiveForm: "正在修复渲染", Status: api.TodoInProgress},
	}}
	tu := NewTui(eng)
	tu.pull.width = 80
	_, _ = tu.composeView(tu.pull)

	if !strings.Contains(tu.pull.todo, "\x1b[") || !strings.Contains(tu.pull.todo, "9m") {
		t.Fatalf("expected SGR strikethrough sequence for completed item, got %q", tu.pull.todo)
	}
	plain := ansi.Strip(tu.pull.todo)
	for _, want := range []string{"│ Tasks", "1/2", "│ ✓ 读取配置", "│ ◉ 正在修复渲染"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("missing %q in todo bar:\n%s", want, plain)
		}
	}

	// 全部完成：快照仍然渲染（是否隐藏由引擎的 Todo 决定）。
	eng.todos = []api.TodoItem{
		{Content: "读取配置", ActiveForm: "正在读取配置", Status: api.TodoCompleted},
		{Content: "修复渲染", ActiveForm: "正在修复渲染", Status: api.TodoCompleted},
	}
	_, _ = tu.composeView(tu.pull)
	plainDone := ansi.Strip(tu.pull.todo)
	for _, want := range []string{"│ ✓ Tasks", "2/2"} {
		if !strings.Contains(plainDone, want) {
			t.Fatalf("all-done snapshot missing %q:\n%s", want, plainDone)
		}
	}

	// 引擎返回空快照（例如用户已提交下一条输入）时整栏收起。
	eng.todos = nil
	_, _ = tu.composeView(tu.pull)
	if tu.pull.todo != "" {
		t.Fatalf("empty snapshot should collapse todo bar, got %q", ansi.Strip(tu.pull.todo))
	}
}

func TestComposeViewRendersIncompleteTodoUntilEngineClearsIt(t *testing.T) {
	eng := &fakeView{todos: []api.TodoItem{
		{Content: "已完成A", ActiveForm: "A", Status: api.TodoCompleted},
		{Content: "未完成B", ActiveForm: "正在B", Status: api.TodoInProgress},
	}}
	tu := NewTui(eng)
	tu.pull.width = 80
	_, _ = tu.composeView(tu.pull)
	plain := ansi.Strip(tu.pull.todo)
	if !strings.Contains(plain, "│ ✓ 已完成A") || !strings.Contains(plain, "│ ◉ 正在B") {
		t.Fatalf("incomplete todo should render from engine snapshot:\n%s", plain)
	}

	// /new 等引擎侧状态变化通过快照体现，TUI 不做自行清理。
	eng.todos = nil
	_, _ = tu.composeView(tu.pull)
	if tu.pull.todo != "" {
		t.Fatalf("engine-cleared todo must collapse, got %q", ansi.Strip(tu.pull.todo))
	}
}

func TestRenderTodoBarCapsItemsAndFitsWidth(t *testing.T) {
	items := []api.TodoItem{
		{Content: "d1", ActiveForm: "d1", Status: api.TodoCompleted},
		{Content: "d2", ActiveForm: "d2", Status: api.TodoCompleted},
		{Content: "d3", ActiveForm: "d3", Status: api.TodoCompleted},
		{Content: "active " + strings.Repeat("x", 80), ActiveForm: "active " + strings.Repeat("x", 80), Status: api.TodoInProgress},
		{Content: "p1", ActiveForm: "p1", Status: api.TodoPending},
		{Content: "p2", ActiveForm: "p2", Status: api.TodoPending},
		{Content: "p3", ActiveForm: "p3", Status: api.TodoPending},
		{Content: "p4", ActiveForm: "p4", Status: api.TodoPending},
		{Content: "p5", ActiveForm: "p5", Status: api.TodoPending},
		{Content: "p6", ActiveForm: "p6", Status: api.TodoPending},
	}
	out := renderTodoBar(items, 36)
	lines := strings.Split(out, "\n")
	if len(lines) != 9 {
		t.Fatalf("expected 9 lines (header + 8 capped items), got %d:\n%s", len(lines), ansi.Strip(out))
	}
	for i, ln := range lines {
		if w := ansi.StringWidth(ln); w > 36 {
			t.Errorf("line %d overflows width 36 (%d): %q", i, w, ansi.Strip(ln))
		}
	}
	plain := ansi.Strip(out)
	for _, want := range []string{"│ Tasks", "3/10 · +1 more", "│ ✓ d2", "│ ✓ d3", "│ ◉ active", "│ ○ p5"} {
		if !strings.Contains(plain, want) {
			t.Errorf("missing %q in capped todo bar:\n%s", want, plain)
		}
	}
	for _, omit := range []string{"d1", "p6"} {
		if strings.Contains(plain, omit) {
			t.Errorf("unexpected capped item %q in todo bar:\n%s", omit, plain)
		}
	}
}

func TestRenderTodoBarNarrowWidthsAndProgressBar(t *testing.T) {
	items := []api.TodoItem{
		{Content: "清理公网暴露面并对齐杭州节点台账", ActiveForm: "清理公网暴露面", Status: api.TodoCompleted},
		{Content: "验证ALB与NLB托管EIP可见性", ActiveForm: "正在验证EIP可见性", Status: api.TodoInProgress},
		{Content: "铺全量并扩展到其他区域租户", ActiveForm: "铺全量", Status: api.TodoPending},
	}

	for _, w := range []int{24, 12, 4, 2, 1} {
		out := renderTodoBar(items, w)
		for i, ln := range strings.Split(out, "\n") {
			if got := ansi.StringWidth(ln); got > w {
				t.Errorf("w=%d line %d overflows (%d): %q", w, i, got, ansi.Strip(ln))
			}
		}
	}

	compactPlain := ansi.Strip(renderTodoBar(items, 20))
	if !strings.Contains(compactPlain, "│ Tasks  1/3") {
		t.Errorf("expected compact header without progress bar at w=20, got:\n%s", compactPlain)
	}

	cases := []struct {
		done, total int
		want        string
	}{
		{0, 10, "────────"},
		{1, 20, "━───────"},
		{9, 10, "━━━━━━━─"},
		{3, 3, "━━━━━━━━"},
	}
	for _, tc := range cases {
		got := ansi.Strip(renderTodoProgressBar(tc.done, tc.total, 8))
		if got != tc.want {
			t.Errorf("progress(%d/%d) = %q, want %q", tc.done, tc.total, got, tc.want)
		}
	}
}
