package tui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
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

	for _, in := range []string{"/bogus", "/goalkeeper", "/new2", "/agentx", "/resumeall", "/agentops", "/reloadx", "hello", "/", ""} {
		if res := tt.dispatchSlash(in); res.handled {
			t.Errorf("dispatchSlash(%q) handled=true, want false", in)
		}
	}
}

func TestDispatchSlashResumeWorkspaceScope(t *testing.T) {
	tt, e := newSlashTestTUI()
	tt.syncBootstrapMeta()

	res := tt.dispatchSlash("/resume")
	if !res.handled || res.cmd == nil {
		t.Fatal("/resume must be handled and return a load cmd")
	}
	res.cmd()
	if e.resumeAllWorkspaces {
		t.Fatal("bare /resume must pass allWorkspaces=false")
	}

	res = tt.dispatchSlash("/resume all")
	if !res.handled || res.cmd == nil {
		t.Fatal("/resume all must be handled")
	}
	res.cmd()
	if !e.resumeAllWorkspaces {
		t.Fatal("/resume all must pass allWorkspaces=true")
	}
}

func TestResumeTabTogglesWorkspaceScopeAndEmptyHint(t *testing.T) {
	tt, e := newSlashTestTUI()
	tt.syncBootstrapMeta()
	e.resumeJSON = `[{"id":"s-1","title":"work item","updatedAt":"01-02 15:04","current":false,"workspace":"/ws/main"}]`

	res := tt.dispatchSlash("/resume")
	if res.cmd == nil {
		t.Fatal("/resume must return load cmd")
	}
	m, _ := tt.Update(res.cmd())
	tt = m.(*TUI)
	if !tt.resume.isVisible() || tt.resume.allWorkspaces {
		t.Fatalf("resume popup must start visible in [this workspace] mode: visible=%v all=%v", tt.resume.isVisible(), tt.resume.allWorkspaces)
	}
	if plain := ansi.Strip(tt.resume.View(100, 24)); !strings.Contains(plain, "[this workspace]") {
		t.Fatalf("resume title missing [this workspace]:\n%s", plain)
	}

	// 按 Tab 切换到 all workspaces，即使结果为空也保持弹框可见并提示再按 Tab 切回
	e.resumeJSON = "[]"
	m, cmd := tt.keyMsgHandler(specialKey(tea.KeyTab))
	tt = m.(*TUI)
	if !tt.resume.busy || cmd == nil {
		t.Fatal("tab must mark resume busy and return reload cmd")
	}
	m, _ = tt.Update(cmd())
	tt = m.(*TUI)
	if tt.resume.busy || !tt.resume.isVisible() || !tt.resume.allWorkspaces || !e.resumeAllWorkspaces {
		t.Fatalf("after tab toggle to empty scope: busy=%v visible=%v all=%v reqAll=%v", tt.resume.busy, tt.resume.isVisible(), tt.resume.allWorkspaces, e.resumeAllWorkspaces)
	}
	if plain := ansi.Strip(tt.resume.View(100, 24)); !strings.Contains(plain, "[all workspaces]") || !strings.Contains(plain, "no previous sessions") {
		t.Fatalf("empty toggled popup must render [all workspaces] and empty hint:\n%s", plain)
	}

	// 再按 Tab 切回 this workspace
	e.resumeJSON = `[{"id":"s-1","title":"work item","updatedAt":"01-02 15:04","current":false,"workspace":"/ws/main"}]`
	m, cmd = tt.keyMsgHandler(specialKey(tea.KeyTab))
	tt = m.(*TUI)
	m, _ = tt.Update(cmd())
	tt = m.(*TUI)
	if tt.resume.allWorkspaces || e.resumeAllWorkspaces {
		t.Fatalf("second tab must restore [this workspace] mode, got all=%v reqAll=%v", tt.resume.allWorkspaces, e.resumeAllWorkspaces)
	}
}

func TestDispatchSlashAgentSwitchAndPicker(t *testing.T) {
	tt, e := newSlashTestTUI()
	e.bootstrapJSON = `{"state":"ready","defaultAgent":"main","agents":[{"id":"main","name":"HyperBot","model":"default"},{"id":"ops","name":"OpsBot","model":"fast"}]}`

	// 裸 /agent 打开可关闭浮层，按 Slash UI 列对齐并预选中当前 main
	if res := tt.dispatchSlash("/agent"); !res.handled || !tt.agentList.isVisible() || !tt.agentList.dismissible {
		t.Fatal("bare /agent must open dismissible picker")
	}
	if got := tt.agentList.index; got != 0 {
		t.Fatalf("picker must focus current agent main, got index %d", got)
	}
	plain := ansi.Strip(tt.agentList.View(100, 24))
	if !strings.Contains(plain, "Switch Agent") || !strings.Contains(plain, "HyperBot · default") || !strings.Contains(plain, "· current") || !strings.Contains(plain, "OpsBot · fast") {
		t.Fatalf("unexpected agent picker view:\n%s", plain)
	}
	// 两行描述列起始位置必须对齐
	var mainLine, opsLine string
	for _, ln := range strings.Split(plain, "\n") {
		if strings.Contains(ln, "HyperBot") {
			mainLine = ln
		}
		if strings.Contains(ln, "OpsBot") {
			opsLine = ln
		}
	}
	if ansi.StringWidth(mainLine[:strings.Index(mainLine, "HyperBot")]) != ansi.StringWidth(opsLine[:strings.Index(opsLine, "OpsBot")]) {
		t.Fatalf("agent picker columns not aligned:\n%q\n%q", mainLine, opsLine)
	}

	// 键盘向下+回车本地切到 ops（不经过 CheckoutSession）
	tt.keyMsgHandler(specialKey(tea.KeyDown))
	tt.keyMsgHandler(specialKey(tea.KeyEnter))
	if tt.agentList.isVisible() {
		t.Fatal("enter on agent picker must close popup")
	}
	if got := tt.currentTarget().agentID; got != "ops" {
		t.Fatalf("target agent = %q, want ops", got)
	}
	if len(e.openedKeys) != 0 {
		t.Fatalf("agent switch must be client-only without CheckoutSession: %+v", e.openedKeys)
	}
	if got := tt.fetchNotice(tt.currentTarget(), false, 80); !strings.Contains(got, "switched to agent ops") {
		t.Fatalf("local notice = %q, want switched to agent ops", got)
	}

	// 运行中也允许通过 /agent <id> 切回 main，且复用原会话游标
	tt.running = true
	back := tt.dispatchSlash("/agent main")
	if !back.handled || back.cmd != nil {
		t.Fatalf("/agent main must switch synchronously: %+v", back)
	}
	if tgt := tt.currentTarget(); tgt.agentID != "main" || tgt.sessionID != "sess-test" {
		t.Fatalf("switching back must reuse cursor, got %+v", tgt)
	}
	if len(e.openedKeys) != 0 {
		t.Fatalf("switching back while running must not call CheckoutSession: %+v", e.openedKeys)
	}
	if got := tt.fetchNotice(tt.currentTarget(), true, 80); !strings.Contains(got, "switched to agent main") {
		t.Fatalf("local switch-back notice = %q", got)
	}

	// 未知 Agent 停留在原目标并给出提示
	tt.dispatchSlash("/agent missing")
	if got := tt.currentTarget().agentID; got != "main" {
		t.Fatalf("unknown agent must keep current target, got %q", got)
	}
	if got := tt.fetchNotice(tt.currentTarget(), false, 80); !strings.Contains(got, "unknown agent missing") {
		t.Fatalf("unknown agent notice = %q", got)
	}
}

func TestNewConversationRejectedWhileRunning(t *testing.T) {
	tt, e := newSlashTestTUI()
	tt.running = true
	before := tt.currentTarget().sessionID

	res := tt.dispatchSlash("/new")
	if !res.handled {
		t.Fatal("/new must be handled")
	}
	if e.newCalls != 0 || tt.currentTarget().sessionID != before {
		t.Fatalf("/new while running must not create new session: calls=%d sid=%q", e.newCalls, tt.currentTarget().sessionID)
	}
	if got := tt.fetchNotice(tt.currentTarget(), true, 80); !strings.Contains(got, "try /new later") {
		t.Fatalf("running /new must show busy_new notice, got %q", got)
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

func TestDispatchSlashReloadAndStateSync(t *testing.T) {
	tt, e := newSlashTestTUI()
	e.bootstrapJSON = `{"state":"ready","defaultAgent":"main","agents":[{"id":"main","name":"HyperBot","model":"default"},{"id":"ops","name":"OpsBot","model":"fast"}]}`
	tt.syncBootstrapMeta()

	// /re 仍优先命中 /resume，/rel 唯一命中 /reload
	tt.ta.SetValue("/re")
	tt.refilterSlashItems()
	if sel, ok := tt.slashPopup.selectedCmd(); !ok || sel != "/resume" {
		t.Fatalf("/re selected=%q ok=%v, want /resume", sel, ok)
	}
	tt.ta.SetValue("/rel")
	tt.refilterSlashItems()
	if sel, ok := tt.slashPopup.selectedCmd(); !ok || sel != "/reload" {
		t.Fatalf("/rel selected=%q ok=%v, want /reload", sel, ok)
	}

	// 运行期亦允许裸 /reload，默认仅重载当前激活 Agent ("main")
	tt.running = true
	res := tt.dispatchSlash("/reload")
	if !res.handled || res.keepInput || res.cmd == nil {
		t.Fatalf("/reload dispatch = %+v, want handled=true keepInput=false non-nil cmd", res)
	}
	genBefore := tt.bannerGen.Load()
	msg := res.cmd()
	m, _ := tt.Update(msg)
	tt = m.(*TUI)
	if len(e.reloadCalls) != 1 || e.reloadCalls[0] != "main" {
		t.Fatalf("bare /reload on main reloadCalls = %+v, want [\"main\"]", e.reloadCalls)
	}
	if tt.bannerGen.Load() != genBefore+1 || !tt.forceCompose.Load() {
		t.Fatalf("reloadDoneMsg must bump bannerGen and forceCompose")
	}

	// 切换当前 Agent 为 ops 后再运行裸 /reload，应仅重载 ops
	tt.switchAgentByID("ops")
	res = tt.dispatchSlash("/reload")
	if !res.handled || res.keepInput || res.cmd == nil {
		t.Fatalf("/reload on ops dispatch = %+v", res)
	}
	res.cmd()
	if len(e.reloadCalls) != 2 || e.reloadCalls[1] != "ops" {
		t.Fatalf("bare /reload on ops reloadCalls = %+v, want [\"main\", \"ops\"]", e.reloadCalls)
	}

	// /reload all 与 /reload ALL：透传 "" 重载全部 Agent
	for _, cmdLine := range []string{"/reload all", "/reload  ALL "} {
		res = tt.dispatchSlash(cmdLine)
		if !res.handled || res.keepInput || res.cmd == nil {
			t.Fatalf("%q dispatch = %+v", cmdLine, res)
		}
		res.cmd()
	}
	if len(e.reloadCalls) != 4 || e.reloadCalls[2] != "" || e.reloadCalls[3] != "" {
		t.Fatalf("/reload all reloadCalls = %+v, want [\"main\", \"ops\", \"\", \"\"]", e.reloadCalls)
	}

	// 非 all 的多余参数按 reload_usage 警告保留输入且不调用网关 Reload
	res = tt.dispatchSlash("/reload ops")
	if !res.handled || !res.keepInput || res.cmd != nil {
		t.Fatalf("/reload ops dispatch = %+v, want handled=true keepInput=true cmd=nil", res)
	}
	if len(e.reloadCalls) != 4 {
		t.Fatalf("invalid /reload arg must not call EngineView.Reload, got %+v", e.reloadCalls)
	}
	if ln := tt.localNotice.Load(); ln == nil || ln.Kind != "warning" || ln.Code != "reload_usage" {
		t.Fatalf("local notice after /reload ops = %+v, want warning reload_usage", ln)
	}

	// 若当前激活 Agent 在重载后被移除，自动切回 defaultAgent
	tt.setTarget(sessionTarget{agentID: "ops", userID: "uid-test", sessionID: "sess-ops"})
	e.bootstrapJSON = `{"state":"ready","defaultAgent":"main","agents":[{"id":"main","name":"HyperBot","model":"default"}]}`
	m, _ = tt.Update(reloadDoneMsg{agentID: ""})
	tt = m.(*TUI)
	if got := tt.currentTarget().agentID; got != "main" {
		t.Fatalf("current agent after disappearing on reload = %q, want main", got)
	}

	// 重载失败时不递增 bannerGen、不破坏已有 agents
	genErrBefore := tt.bannerGen.Load()
	tt.forceCompose.Store(false)
	m, _ = tt.Update(reloadDoneMsg{err: errors.New("reload failed")})
	tt = m.(*TUI)
	if tt.bannerGen.Load() != genErrBefore || tt.forceCompose.Load() {
		t.Fatal("failed reload must not bump bannerGen or forceCompose")
	}

	if got := noticeText("config_reloaded", nil); got != "config reloaded" {
		t.Fatalf("noticeText(config_reloaded) = %q", got)
	}
	if got := noticeText("agent_reloaded", map[string]string{"id": "ops"}); got != "agent ops reloaded" {
		t.Fatalf("noticeText(agent_reloaded) = %q", got)
	}
	if got := noticeText("reload_usage", nil); got != "usage: /reload [all]" {
		t.Fatalf("noticeText(reload_usage) = %q", got)
	}
}
