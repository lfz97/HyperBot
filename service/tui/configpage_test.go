package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestConfigPageSevenFieldsPrefillToggleClearAndView(t *testing.T) {
	tu := NewTui(&fakeView{})
	tu.width = 100
	tu.height = 32

	prefill := map[string]string{
		"model":            "claude-opus-4-6",
		"baseurl":          "https://proxy.example.com",
		"apikey":           "sk-test",
		"apitype":          "anthropic",
		"contextwindow":    "200000",
		"reasoning_effort": "max",
		"vision":           "true",
	}
	tu.cfgPage.open(prefill, false)
	if !tu.cfgPage.isVisible() {
		t.Fatal("configPage must be visible after open")
	}
	if len(tu.cfgPage.fields) != 7 {
		t.Fatalf("fields count = %d, want 7", len(tu.cfgPage.fields))
	}

	got := tu.cfgPage.values()
	for k, want := range prefill {
		if got[k] != want {
			t.Fatalf("values()[%q] = %q, want %q", k, got[k], want)
		}
	}

	// 切换 apitype (index 3) 与 vision (index 6)
	tu.cfgPage.focus = 3
	tu.configPageKeyHandler(tea.KeyPressMsg{Code: tea.KeyRight})
	tu.cfgPage.focus = 6
	tu.configPageKeyHandler(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})

	// 清空 reasoning_effort (index 5)
	tu.cfgPage.fields[5].input.SetValue("")

	after := tu.cfgPage.values()
	if after["apitype"] != "openai" {
		t.Fatalf("toggled apitype = %q, want openai", after["apitype"])
	}
	if after["vision"] != "false" {
		t.Fatalf("toggled vision = %q, want false", after["vision"])
	}
	if after["reasoning_effort"] != "" {
		t.Fatalf("cleared reasoning_effort = %q, want empty string", after["reasoning_effort"])
	}

	view := ansi.Strip(tu.cfgPage.View(tu.width, tu.height))
	for _, wantText := range []string{
		configTitleFirst,
		configHintFirst,
		"Model", "Base URL", "API Key", "API Type", "Context Window", "Reasoning", "Vision",
		configAdvancedHint,
	} {
		if !strings.Contains(view, wantText) {
			t.Fatalf("configPage View missing %q:\n%s", wantText, view)
		}
	}

	// 首次启动不可关闭模式：Esc 触发退出
	_, cmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEscape})
	if cmd == nil {
		t.Fatal("Esc in non-dismissible first startup mode must return quit cmd")
	}
}

func TestConfigPageDismissibleOverlayMode(t *testing.T) {
	fv := &fakeView{
		configJSON: `{"state":"ready","fields":{"model":"gpt-4o","apitype":"openai","contextwindow":"128000","vision":"true"}}`,
	}
	tu := NewTui(fv)
	ta, _ := NewPrettyTextArea(90, 1, 0)
	tu.ta = ta
	tu.width = 100
	tu.height = 32
	tu.applyViewText("existing chat line")
	tu.recalcComponentSize()

	// 通过 /config 打开浮层并确保保留主视图背景 + 展示 runtime 标题与提示
	tu.ta.SetValue("/config")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !tu.cfgPage.isVisible() || !tu.cfgPage.dismissible {
		t.Fatalf("/config must open dismissible cfgPage, visible=%v dismissible=%v", tu.cfgPage.isVisible(), tu.cfgPage.dismissible)
	}
	if tu.ta.Value() != "" {
		t.Fatalf("/config must clear input box, got %q", tu.ta.Value())
	}

	pageView := ansi.Strip(tu.cfgPage.View(tu.width, tu.height))
	if !strings.Contains(pageView, configTitleRuntime) || !strings.Contains(pageView, configHintRuntime) {
		t.Fatalf("dismissible configPage View missing runtime title/hint:\n%s", pageView)
	}
	if got := tu.cfgPage.values(); got["model"] != "gpt-4o" || got["vision"] != "true" {
		t.Fatalf("dismissible prefill = %+v", got)
	}

	screen := ansi.Strip(tu.draw())
	if !strings.Contains(screen, "existing chat line") || !strings.Contains(screen, configTitleRuntime) {
		t.Fatalf("dismissible draw() must overlay config page on main chat view:\n%s", screen)
	}

	// Esc 仅关闭浮层而不退出
	tu.cfgPage.errText = "previous error"
	_, cmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEscape})
	if cmd != nil {
		t.Fatal("Esc in dismissible /config mode must not quit")
	}
	if tu.cfgPage.isVisible() || tu.cfgPage.errText != "" {
		t.Fatalf("Esc must dismiss cfgPage and clear errText, visible=%v err=%q", tu.cfgPage.isVisible(), tu.cfgPage.errText)
	}
}
