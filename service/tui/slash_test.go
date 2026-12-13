package tui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// recordingView 记录斜杠命令触发的引擎提交与 goal 参数。
type recordingView struct {
	fakeView
	submitted     string
	goalObjective string
	goalErr       error
}

func (r *recordingView) SubmitInput(line string) bool {
	r.submitted = line
	return true
}

func (r *recordingView) StartGoal(objective string) error {
	r.goalObjective = objective
	if r.goalErr != nil {
		return r.goalErr
	}
	if strings.TrimSpace(objective) == "" {
		return errors.New("goal objective is required")
	}
	return nil
}

// newSlashTestTUI 构造用于按键与斜杠命令测试的最小 TUI。
func newSlashTestTUI() (*TUI, *recordingView) {
	e := &recordingView{}
	ta, _ := NewPrettyTextArea(0, 1, 0)
	return &TUI{
		engine:     e,
		ta:         ta,
		vp:         NewPrettyViewport(0, 1),
		slashPopup: newSlashPopup(),
		resume:     newResumeList(),
		cfgPage:    newConfigPage(),
		expand:     newExpandState(),
	}, e
}

func specialKey(code rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: code} }

func TestDispatchSlashGoal(t *testing.T) {
	tt, e := newSlashTestTUI()

	res := tt.dispatchSlash("/goal investigate 10.0.0.1")
	if !res.handled || res.prompt != "investigate 10.0.0.1" {
		t.Fatalf("/goal handled=%v prompt=%q, want true/objective", res.handled, res.prompt)
	}
	if e.goalObjective != "investigate 10.0.0.1" {
		t.Fatalf("StartGoal objective=%q, want %q", e.goalObjective, "investigate 10.0.0.1")
	}

	res = tt.dispatchSlash("/goal")
	if !res.handled || res.prompt != "" || !res.keepInput {
		t.Fatalf("/goal(empty) handled=%v prompt=%q keep=%v, want true/empty/true",
			res.handled, res.prompt, res.keepInput)
	}

	for _, in := range []string{"/bogus", "/goalkeeper", "/new2", "hello", "/", ""} {
		if res := tt.dispatchSlash(in); res.handled {
			t.Errorf("dispatchSlash(%q) handled=true, want false", in)
		}
	}
}

func TestKeyHandlerGoalStartsAndSubmitsObjective(t *testing.T) {
	tt, e := newSlashTestTUI()
	tt.ta.SetValue("/goal investigate 10.0.0.1")

	m, _ := tt.keyMsgHandler(specialKey(tea.KeyEnter))
	tt = m.(*TUI)

	if e.goalObjective != "investigate 10.0.0.1" {
		t.Fatalf("StartGoal objective=%q, want %q", e.goalObjective, "investigate 10.0.0.1")
	}
	if e.submitted != "investigate 10.0.0.1" {
		t.Fatalf("submitted=%q, want objective", e.submitted)
	}
	if got := tt.ta.Value(); got != "" {
		t.Fatalf("textarea=%q, want empty after submit", got)
	}
}

func TestKeyHandlerGoalEmptyKeepsCommandInput(t *testing.T) {
	tt, e := newSlashTestTUI()
	tt.ta.SetValue("/goal")

	m, _ := tt.keyMsgHandler(specialKey(tea.KeyEnter))
	tt = m.(*TUI)

	if e.submitted != "" {
		t.Fatalf("empty /goal must not submit, got %q", e.submitted)
	}
	if got := tt.ta.Value(); got != "/goal" {
		t.Fatalf("textarea=%q, want /goal kept for completion", got)
	}
}

func TestSlashPopupFindsGoal(t *testing.T) {
	tt, _ := newSlashTestTUI()
	tt.ta.SetValue("/g")
	tt.refilterSlashItems()

	if !tt.slashPopup.isVisible() {
		t.Fatal("/g should keep slash popup visible")
	}
	sel, ok := tt.slashPopup.selectedCmd()
	if !ok || sel != "/goal" {
		t.Fatalf("selected=%q ok=%v, want /goal", sel, ok)
	}
}

func TestDispatchSlashConfigAndPopup(t *testing.T) {
	tt, _ := newSlashTestTUI()
	tt.ta.SetValue("/co")
	tt.refilterSlashItems()
	if !tt.slashPopup.isVisible() {
		t.Fatal("/co should keep slash popup visible")
	}
	if sel, ok := tt.slashPopup.selectedCmd(); !ok || sel != "/config" {
		t.Fatalf("selected=%q ok=%v, want /config", sel, ok)
	}

	res := tt.dispatchSlash("/config")
	if !res.handled || res.keepInput {
		t.Fatalf("/config dispatch = %+v, want handled=true keepInput=false", res)
	}
	if !tt.cfgPage.isVisible() || !tt.cfgPage.dismissible {
		t.Fatalf("/config must open dismissible configPage, got visible=%v dismissible=%v",
			tt.cfgPage.isVisible(), tt.cfgPage.dismissible)
	}
}
