package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

type bannerPullView struct {
	*fakeView
	info wireStartupInfo
}

func (v *bannerPullView) StartupInfoJSON(agentID, sessionID string) (string, bool) {
	if v.info.Model == "" {
		return "", false
	}
	b, _ := json.Marshal(v.info)
	return string(b), true
}

func sampleBannerInfo() wireStartupInfo {
	return wireStartupInfo{
		Model:         "claude-sonnet-4-5",
		ContextWindow: 200000,
		Endpoint:      "api.anthropic.com",
		CWD:           "~/workspace/very/long/project/directory/path/for/banner/testing",
		Tools:         10,
		Skills:        3,
		MCP:           2,
		Agent:         "main",
		Session:       "9f31c0a2",
	}
}

func TestBannerBorderlessLayoutAndAlignment(t *testing.T) {
	info := sampleBannerInfo()
	b := newBanner(info)

	out := b.compose(236)
	for _, r := range []string{"╭", "╮", "╰", "╯", "│", "Welcome back!"} {
		if strings.Contains(out, r) {
			t.Errorf("borderless banner should not contain %q:\n%s", r, out)
		}
	}

	plain := ansi.Strip(out)
	lines := strings.Split(plain, "\n")
	if len(lines) != 5 {
		t.Fatalf("want 5 vertically aligned rows, got %d:\n%s", len(lines), plain)
	}
	if !strings.Contains(lines[0], bannerTitle+" "+bannerVersion) {
		t.Errorf("row 0 missing brand title: %q", lines[0])
	}
	for _, want := range []string{"model", "endpoint", "cwd", "mcp 2", "session"} {
		if !strings.Contains(plain, want) {
			t.Errorf("banner missing %q:\n%s", want, plain)
		}
	}

	for i, ln := range lines {
		if w := ansi.StringWidth(ln); w > 120 {
			t.Errorf("line %d unexpectedly padded out to %d cols in wide screen: %q", i, w, ln)
		}
	}
}

func TestBannerFitsAllWidthsAndFallbacks(t *testing.T) {
	b := newBanner(sampleBannerInfo())
	for _, w := range []int{236, 120, 80, 60, 46, 45, 36, 24, 15} {
		out := b.compose(w)
		if strings.TrimSpace(out) == "" {
			t.Errorf("width=%d produced empty banner", w)
		}
		for i, ln := range strings.Split(out, "\n") {
			if lw := ansi.StringWidth(ln); lw > w {
				t.Errorf("width=%d line %d overflows (%d > %d): %q", w, i, lw, w, ansi.Strip(ln))
			}
		}
	}
	compact := ansi.Strip(b.compose(45))
	if got := len(strings.Split(compact, "\n")); got != len(bannerLogo) {
		t.Errorf("compact fallback lines = %d, want %d:\n%s", got, len(bannerLogo), compact)
	}
}

func TestPullOnceRecomposesBannerOnResize(t *testing.T) {
	eng := &bannerPullView{
		fakeView: &fakeView{},
		info:     sampleBannerInfo(),
	}
	tu := NewTui(eng)
	tu.setTarget(sessionTarget{agentID: "main", userID: "uid-test", sessionID: "9f31c0a2-0000"})

	narrow, ok := tu.pullOnce(40)
	if !ok {
		t.Fatal("narrow pullOnce failed")
	}
	if strings.Contains(ansi.Strip(narrow.view), "endpoint") {
		t.Fatalf("narrow initial banner should be compact without endpoint row:\n%s", ansi.Strip(narrow.view))
	}

	wide, ok := tu.pullOnce(140)
	if !ok {
		t.Fatal("wide pullOnce failed")
	}
	widePlain := ansi.Strip(wide.view)
	if !strings.Contains(widePlain, "endpoint") || !strings.Contains(widePlain, "~/workspace/very/long/project/directory/path/for/banner/testing") {
		t.Fatalf("resized wide banner did not recompose with full info:\n%s", widePlain)
	}
	if !strings.Contains(widePlain, "mcp 2") {
		t.Fatalf("resized wide banner lost mcp count:\n%s", widePlain)
	}

	shrunk, ok := tu.pullOnce(55)
	if !ok {
		t.Fatal("shrunk pullOnce failed")
	}
	for i, ln := range strings.Split(shrunk.view, "\n") {
		if lw := ansi.StringWidth(ln); lw > 55 {
			t.Errorf("shrunk line %d overflows 55 cols (%d): %q", i, lw, ansi.Strip(ln))
		}
	}
}
