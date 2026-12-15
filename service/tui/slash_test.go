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

func (r *recordingView) SubmitInput(agentID, userID, sessionID, line string) bool {
	r.key(agentID, userID, sessionID)
	r.submitted = line
	return true
}

func (r *recordingView) StartGoal(agentID, userID, sessionID, objective string) error {
	r.key(agentID, userID, sessionID)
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
	tu := &TUI{
		engine:     e,
		ta:         ta,
		vp:         NewPrettyViewport(0, 1),
		slashPopup: newSlashPopup(),
		resume:     newResumeList(),
		agentList:  newAgentList(),
		cfgPage:    newConfigPage(),
		expand:     newExpandState(),
	}
	tu.setTarget(sessionTarget{agentID: "main", userID: "uid-test", sessionID: "sess-test"})
	return tu, e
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

	for _, in := range []string{"/bogus", "/goalkeeper", "/new2", "/agentx", "/resumeall", "/agentops", "hello", "/", ""} {
		if res := tt.dispatchSlash(in); res.handled {
			t.Errorf("dispatchSlash(%q) handled=true, want false", in)
		}
	}
}

func TestDispatchSlashResumeWorkspaceScope(t *testing.T) {
	tt, e := newSlashTestTUI()

	res := tt.dispatchSlash("/resume")
	if !res.handled || res.cmd == nil {
		t.Fatal("/resume must be handled and return a load cmd")
	}
	res.cmd()
	if e.resumeAll {
		t.Error("bare /resume must default to the current workspace")
	}

	res = tt.dispatchSlash("/resume all")
	if !res.handled || res.cmd == nil {
		t.Fatal("/resume all must be handled")
	}
	res.cmd()
	if !e.resumeAll {
		t.Error("/resume all must request every workspace")
	}
}

func TestDispatchSlashAgentSwitchAndPicker(t *testing.T) {
	tt, e := newSlashTestTUI()
	tt.agents = []wireAgent{{ID: "main", Name: "HyperBot"}, {ID: "ops", Name: "OpsBot"}}

	// 裸 /agent 打开选择浮层
	if res := tt.dispatchSlash("/agent"); !res.handled || !tt.agentList.isVisible() {
		t.Fatal("bare /agent must open the picker")
	}
	tt.agentList.visible = false

	// 带参直接切换：目标 Agent + 该 Agent 的会话游标
	res := tt.dispatchSlash("/agent ops")
	if !res.handled || res.cmd == nil {
		t.Fatal("/agent ops must be handled and return a switch cmd")
	}
	msg := res.cmd()
	checked, ok := msg.(sessionCheckedOutMsg)
	if !ok {
		t.Fatalf("cmd returned %T, want sessionCheckedOutMsg", msg)
	}
	if checked.target.agentID != "ops" || checked.target.userID != "uid-test" || checked.target.sessionID == "" {
		t.Fatalf("switch target = %+v", checked.target)
	}
	if len(e.openedKeys) != 1 || e.openedKeys[0].agentID != "ops" {
		t.Fatalf("OpenSession must be addressed to ops: %+v", e.openedKeys)
	}
	updated, _ := tt.Update(checked)
	tt = updated.(*TUI)
	if got := tt.currentTarget().agentID; got != "ops" {
		t.Fatalf("target agent = %q, want ops", got)
	}

	// 切回 main 沿用原会话游标，无缝续上
	back := tt.dispatchSlash("/agent main")
	backMsg := back.cmd().(sessionCheckedOutMsg)
	if backMsg.target.sessionID != "sess-test" {
		t.Fatalf("switching back must reuse the cursor, got %q", backMsg.target.sessionID)
	}
}

func TestNewConversationGeneratesClientOwnedSessionID(t *testing.T) {
	tt, e := newSlashTestTUI()
	before := tt.currentTarget().sessionID

	if res := tt.dispatchSlash("/new"); !res.handled {
		t.Fatal("/new must be handled")
	}
	after := tt.currentTarget()
	if after.sessionID == "" || after.sessionID == before {
		t.Fatalf("/new must move to a fresh client-generated session: %q -> %q", before, after.sessionID)
	}
	if after.agentID != "main" || after.userID != "uid-test" {
		t.Fatalf("/new must keep agent and user: %+v", after)
	}
	if e.newCalls != 1 || e.clearCalls != 0 {
		t.Fatalf("NewSession owns the fresh room; TUI must not call ClearRecords: new=%d clear=%d", e.newCalls, e.clearCalls)
	}
	if e.lastKey.sessionID != after.sessionID {
		t.Fatalf("NewSession addressed %q, want %q", e.lastKey.sessionID, after.sessionID)
	}
}

func TestSubmitAddressesClientOwnedTriple(t *testing.T) {
	tt, e := newSlashTestTUI()
	tt.setTarget(sessionTarget{agentID: "ops", userID: "user-B", sessionID: "chan-7"})

	if !tt.submitInput("hello") {
		t.Fatal("submitInput failed")
	}
	if e.lastKey != (sessionTarget{agentID: "ops", userID: "user-B", sessionID: "chan-7"}) {
		t.Fatalf("submit addressed %+v, want the TUI-owned triple", e.lastKey)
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
