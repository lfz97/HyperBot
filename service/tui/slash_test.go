package tui

import (
	"errors"
	"strings"
	"testing"

	"HyperBot/service/api"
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

func (r *recordingView) SubmitInput(key api.SessionKey, line string) bool {
	r.key(key)
	r.submitted = line
	return true
}

func (r *recordingView) StartGoal(key api.SessionKey, objective string) error {
	r.key(key)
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
	tu := NewTui(e)
	tu.ta = ta
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-test"})
	return tu, e
}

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

	for _, in := range []string{"/bogus", "/goalkeeper", "/new2", "/agentx", "/add-agent", "/resumeall", "/agentops", "/reloadx", "hello", "/", ""} {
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
	e.resumeItems = []api.ResumeItem{{ID: "s-1", Title: "work item", UpdatedAt: "01-02 15:04", Current: false, Workspace: "/ws/main"}}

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
	e.resumeItems = nil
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

	// 再按 Tab 切回 this workspace，并校验 Running=true 条目渲染 · running 标识（选中与未选中均展示）。
	e.resumeItems = []api.ResumeItem{
		{ID: "s-run", Title: "active background task", UpdatedAt: "01-02 15:05", Running: true, Workspace: "/ws/main"},
		{ID: "s-1", Title: "work item", UpdatedAt: "01-02 15:04", Current: false, Workspace: "/ws/main"},
	}
	m, cmd = tt.keyMsgHandler(specialKey(tea.KeyTab))
	tt = m.(*TUI)
	m, _ = tt.Update(cmd())
	tt = m.(*TUI)
	if tt.resume.allWorkspaces || e.resumeAllWorkspaces {
		t.Fatalf("second tab must restore [this workspace] mode, got all=%v reqAll=%v", tt.resume.allWorkspaces, e.resumeAllWorkspaces)
	}
	if plain := ansi.Strip(tt.resume.View(100, 24)); !strings.Contains(plain, "active background task") || !strings.Contains(plain, "· running") {
		t.Fatalf("resume popup missing running badge for selected active session:\n%s", plain)
	}
	// 下移选中第二项后，第一项未选中态仍应带绿色 · running 标识。
	m, _ = tt.keyMsgHandler(specialKey(tea.KeyDown))
	tt = m.(*TUI)
	if plain := ansi.Strip(tt.resume.View(100, 24)); !strings.Contains(plain, "· running") {
		t.Fatalf("resume popup missing running badge for unselected active session:\n%s", plain)
	}
}

func TestDispatchSlashAgentSwitchAndPicker(t *testing.T) {
	e := &recordingView{}
	tt := NewTui(e, WithUserID("uid-test"))
	tt.ta, _ = NewPrettyTextArea(0, 1, 0)
	e.bootstrap = &api.BootstrapState{
		State: api.BootReady,
		Agents: []api.AgentSummary{
			{ID: "hyperbot", Name: "HyperBot", Model: "qwen4-max"},
			{ID: "ops", Name: "OpsBot", Model: "fast", Running: true},
		},
	}
	tt.setTarget(api.SessionKey{AgentID: "hyperbot", UserID: "uid-test", SessionID: "sess-test"})

	// 裸 /agent 打开可关闭浮层：行首只显示一个名称、列对齐、预选中当前 hyperbot、运行中 Agent 行尾追加 · running
	if res := tt.dispatchSlash("/agent"); !res.handled || !tt.agentList.isVisible() || !tt.agentList.dismissible {
		t.Fatal("bare /agent must open dismissible picker")
	}
	if got := tt.agentList.index; got != 0 {
		t.Fatalf("picker must focus current agent hyperbot, got index %d", got)
	}
	rawView := tt.agentList.View(100, 24)
	plain := ansi.Strip(rawView)
	if !strings.Contains(plain, "Switch Agent") ||
		!strings.Contains(plain, "qwen4-max  · current") ||
		!strings.Contains(plain, "fast  · running") {
		t.Fatalf("unexpected agent picker view:\n%s", plain)
	}
	if strings.Contains(plain, "hyperbot") {
		t.Fatalf("picker must not duplicate agent ID alongside Name:\n%s", plain)
	}
	var mainLine, opsLine string
	for _, ln := range strings.Split(plain, "\n") {
		if strings.Contains(ln, "HyperBot") {
			mainLine = ln
		}
		if strings.Contains(ln, "OpsBot") {
			opsLine = ln
		}
	}
	if mainLine == "" || opsLine == "" {
		t.Fatalf("missing rows in agent picker view:\n%s", plain)
	}
	if strings.HasSuffix(strings.TrimSpace(mainLine), "· running") {
		t.Fatalf("idle agent row must not show · running: %q", mainLine)
	}
	if !strings.HasSuffix(strings.TrimSpace(opsLine), "· running") {
		t.Fatalf("running agent row must end with · running: %q", opsLine)
	}
	// 非选中运行行上的 · running 应带绿色高亮 ANSI 样式
	if opsRaw := func() string {
		for _, ln := range strings.Split(rawView, "\n") {
			if strings.Contains(ansi.Strip(ln), "OpsBot") {
				return ln
			}
		}
		return ""
	}(); opsRaw == opsLine {
		t.Fatalf("expected green ANSI highlight on unselected running marker: %q", opsRaw)
	}
	// 两行模型列起始位置必须对齐
	if ansi.StringWidth(mainLine[:strings.Index(mainLine, "qwen4-max")]) != ansi.StringWidth(opsLine[:strings.Index(opsLine, "fast")]) {
		t.Fatalf("agent picker columns not aligned:\n%q\n%q", mainLine, opsLine)
	}

	// 弹窗打开期间，pull 帧实时刷新各 Agent 的 running 状态且不移动用户焦点
	tt.keyMsgHandler(specialKey(tea.KeyDown))
	if tt.agentList.index != 1 {
		t.Fatalf("expected cursor on ops (index 1), got %d", tt.agentList.index)
	}
	e.bootstrap = &api.BootstrapState{
		State: api.BootReady,
		Agents: []api.AgentSummary{
			{ID: "hyperbot", Name: "HyperBot", Model: "qwen4-max", Running: true},
			{ID: "ops", Name: "OpsBot", Model: "fast", Running: false},
		},
	}
	liveFrame, ok := tt.pullOnce(100)
	if !ok {
		t.Fatal("pullOnce while picker open failed")
	}
	updated, _ := tt.applyFrame(liveFrame)
	tt = updated.(*TUI)
	if tt.agentList.index != 1 {
		t.Fatalf("live bootstrap refresh must preserve cursor on ops, got %d", tt.agentList.index)
	}
	refreshed := ansi.Strip(tt.agentList.View(100, 24))
	if !strings.Contains(refreshed, "qwen4-max  · current  · running") || strings.Contains(refreshed, "fast  · running") {
		t.Fatalf("live refresh did not update running markers:\n%s", refreshed)
	}

	// 键盘回车本地切到 ops（不经过 CheckoutSession）
	tt.keyMsgHandler(specialKey(tea.KeyEnter))
	if tt.agentList.isVisible() {
		t.Fatal("enter on agent picker must close popup")
	}
	if got := tt.currentTarget().AgentID; got != "ops" {
		t.Fatalf("target agent = %q, want ops", got)
	}
	if len(e.openedKeys) != 0 {
		t.Fatalf("agent switch must be client-only without CheckoutSession: %+v", e.openedKeys)
	}
	if got := tt.fetchNotice(tt.currentTarget(), false, 80); !strings.Contains(got, "switched to agent ops") {
		t.Fatalf("local notice = %q, want switched to agent ops", got)
	}

	// 运行中也允许通过 /agent <id> 切回 hyperbot，且复用原会话游标；展示名 /agent OpsBot 同样生效
	tt.running = true
	back := tt.dispatchSlash("/agent hyperbot")
	if !back.handled || back.cmd != nil {
		t.Fatalf("/agent hyperbot must switch synchronously: %+v", back)
	}
	if tgt := tt.currentTarget(); tgt.AgentID != "hyperbot" || tgt.SessionID != "sess-test" {
		t.Fatalf("switching back must reuse cursor, got %+v", tgt)
	}
	if len(e.openedKeys) != 0 {
		t.Fatalf("switching back while running must not call CheckoutSession: %+v", e.openedKeys)
	}
	if got := tt.fetchNotice(tt.currentTarget(), true, 80); !strings.Contains(got, "switched to agent hyperbot") {
		t.Fatalf("local switch-back notice = %q", got)
	}

	byName := tt.dispatchSlash("/agent OpsBot")
	if !byName.handled || tt.currentTarget().AgentID != "ops" {
		t.Fatalf("/agent OpsBot by display name failed: target=%+v", tt.currentTarget())
	}

	// 未知 Agent 停留在原目标并给出提示
	tt.dispatchSlash("/agent missing")
	if got := tt.currentTarget().AgentID; got != "ops" {
		t.Fatalf("unknown agent must keep current target, got %q", got)
	}
	if got := tt.fetchNotice(tt.currentTarget(), false, 80); !strings.Contains(got, "unknown agent missing") {
		t.Fatalf("unknown agent notice = %q", got)
	}
}

func TestNewConversationRejectedWhileRunning(t *testing.T) {
	tt, e := newSlashTestTUI()
	tt.running = true
	before := tt.currentTarget().SessionID

	res := tt.dispatchSlash("/new")
	if !res.handled {
		t.Fatal("/new must be handled")
	}
	if e.newCalls != 0 || tt.currentTarget().SessionID != before {
		t.Fatalf("/new while running must not create new session: calls=%d sid=%q", e.newCalls, tt.currentTarget().SessionID)
	}
	if got := tt.fetchNotice(tt.currentTarget(), true, 80); !strings.Contains(got, "try /new later") {
		t.Fatalf("running /new must show busy_new notice, got %q", got)
	}
}

func TestNewConversationGeneratesClientOwnedSessionID(t *testing.T) {
	tt, e := newSlashTestTUI()
	before := tt.currentTarget().SessionID

	if res := tt.dispatchSlash("/new"); !res.handled {
		t.Fatal("/new must be handled")
	}
	after := tt.currentTarget()
	if after.SessionID == "" || after.SessionID == before {
		t.Fatalf("/new must move to a fresh client-generated session: %q -> %q", before, after.SessionID)
	}
	if after.AgentID != "main" || after.UserID != "uid-test" {
		t.Fatalf("/new must keep agent and user: %+v", after)
	}
	if e.newCalls != 1 || e.clearCalls != 0 {
		t.Fatalf("NewSession owns the fresh room; TUI must not call ClearRecords: new=%d clear=%d", e.newCalls, e.clearCalls)
	}
	if e.lastKey.SessionID != after.SessionID {
		t.Fatalf("NewSession addressed %q, want %q", e.lastKey.SessionID, after.SessionID)
	}
}

func TestSubmitAddressesClientOwnedTriple(t *testing.T) {
	tt, e := newSlashTestTUI()
	tt.setTarget(api.SessionKey{AgentID: "ops", UserID: "user-B", SessionID: "chan-7"})

	if !tt.engine.SubmitInput(tt.currentTarget(), "hello") {
		t.Fatal("SubmitInput failed")
	}
	if e.lastKey != (api.SessionKey{AgentID: "ops", UserID: "user-B", SessionID: "chan-7"}) {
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

func TestDispatchSlashModelAndPopup(t *testing.T) {
	tt, e := newSlashTestTUI()
	tt.ta.SetValue("/mo")
	tt.refilterSlashItems()
	if !tt.slashPopup.isVisible() {
		t.Fatal("/mo should keep slash popup visible")
	}
	if sel, ok := tt.slashPopup.selectedCmd(); !ok || sel != "/model" {
		t.Fatalf("selected=%q ok=%v, want /model", sel, ok)
	}

	// /config 已移除，不再作为内置斜杠命令出现。
	tt.ta.SetValue("/config")
	tt.refilterSlashItems()
	if tt.slashPopup.isVisible() {
		t.Fatal("/config must no longer be registered in slash popup")
	}

	// 运行中按 /model 与 /model <preset> 均应拦下并提示 busy_model，不打开浮层也不调用 SwitchModel。
	tt.running = true
	for _, cmdLine := range []string{"/model", "/model claude"} {
		tt.localNotice.Store(nil)
		res := tt.dispatchSlash(cmdLine)
		if !res.handled || res.keepInput || res.cmd != nil {
			t.Fatalf("busy %q dispatch = %+v, want handled=true keepInput=false cmd=nil", cmdLine, res)
		}
		if tt.modelList.isVisible() {
			t.Fatalf("busy %q must not open modelList", cmdLine)
		}
		if ln := tt.localNotice.Load(); ln == nil || ln.Kind != "warning" || ln.Code != "busy_model" {
			t.Fatalf("local notice after busy %q = %+v, want warning busy_model", cmdLine, ln)
		}
	}
	if len(e.switchModelCalls) != 0 {
		t.Fatalf("busy /model must not call SwitchModel, got %+v", e.switchModelCalls)
	}

	// 空闲裸 /model 打开选择浮层
	tt.running = false
	res := tt.dispatchSlash("/model")
	if !res.handled || res.keepInput || res.cmd != nil {
		t.Fatalf("/model dispatch = %+v, want handled=true keepInput=false cmd=nil", res)
	}
	if !tt.modelList.isVisible() {
		t.Fatal("/model must open modelList")
	}
	tt.modelList.visible = false

	// 空闲 /model <preset> 直接异步触发 SwitchModel
	res = tt.dispatchSlash("/model claude")
	if !res.handled || res.keepInput || res.cmd == nil {
		t.Fatalf("/model claude dispatch = %+v, want handled=true non-nil cmd", res)
	}
	genBefore := tt.bannerGen.Load()
	msg := res.cmd()
	m, _ := tt.Update(msg)
	tt = m.(*TUI)
	if len(e.switchModelCalls) != 1 || e.switchModelCalls[0] != [2]string{"main", "claude"} {
		t.Fatalf("switchModelCalls = %+v, want [[main claude]]", e.switchModelCalls)
	}
	if tt.bannerGen.Load() != genBefore+1 || !tt.forceCompose.Load() {
		t.Fatal("modelSwitchedMsg must bump bannerGen and forceCompose")
	}
}

func TestDispatchSlashReloadAndStateSync(t *testing.T) {
	tt, e := newSlashTestTUI()
	e.bootstrap = &api.BootstrapState{
		State: api.BootReady,
		Agents: []api.AgentSummary{
			{ID: "main", Name: "HyperBot", Model: "default"},
			{ID: "ops", Name: "OpsBot", Model: "fast"},
		},
	}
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

	// 运行期禁止 /reload 与 /reload all，返回 busy_reload 警告且不触发 EngineView.Reload；非法参数仍报 reload_usage
	tt.running = true
	for _, cmdLine := range []string{"/reload", "/reload all"} {
		tt.localNotice.Store(nil)
		res := tt.dispatchSlash(cmdLine)
		if !res.handled || res.keepInput || res.cmd != nil {
			t.Fatalf("busy %q dispatch = %+v, want handled=true keepInput=false cmd=nil", cmdLine, res)
		}
		if ln := tt.localNotice.Load(); ln == nil || ln.Kind != "warning" || ln.Code != "busy_reload" {
			t.Fatalf("local notice after busy %q = %+v, want warning busy_reload", cmdLine, ln)
		}
	}
	if len(e.reloadCalls) != 0 {
		t.Fatalf("busy /reload must not call EngineView.Reload, got %+v", e.reloadCalls)
	}
	res := tt.dispatchSlash("/reload ops")
	if !res.handled || !res.keepInput || res.cmd != nil {
		t.Fatalf("busy /reload ops dispatch = %+v, want handled=true keepInput=true cmd=nil", res)
	}
	if ln := tt.localNotice.Load(); ln == nil || ln.Kind != "warning" || ln.Code != "reload_usage" {
		t.Fatalf("local notice after /reload ops = %+v, want warning reload_usage", ln)
	}

	// 空闲期裸 /reload 默认仅重载当前激活 Agent ("main")
	tt.running = false
	res = tt.dispatchSlash("/reload")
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

	// 若当前激活 Agent 在重载后被移除，自动切回首个可用 Agent
	tt.setTarget(api.SessionKey{AgentID: "ops", UserID: "uid-test", SessionID: "sess-ops"})
	e.bootstrap = &api.BootstrapState{
		State:  api.BootReady,
		Agents: []api.AgentSummary{{ID: "main", Name: "HyperBot", Model: "default"}},
	}
	m, _ = tt.Update(reloadDoneMsg{})
	tt = m.(*TUI)
	if got := tt.currentTarget().AgentID; got != "main" {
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
	if got := noticeText("busy_reload", nil); got != "agent is running, try /reload later" {
		t.Fatalf("noticeText(busy_reload) = %q", got)
	}
	if got := noticeText("busy_reload", map[string]string{"agents": "main, ops"}); got != "agent is running (main, ops), try /reload later" {
		t.Fatalf("noticeText(busy_reload with agents) = %q", got)
	}
	if got := noticeText("busy_model", nil); got != "agent is running, try /model later" {
		t.Fatalf("noticeText(busy_model) = %q", got)
	}
	if got := noticeText("busy_model", map[string]string{"agents": "main, ops"}); got != "agent is running (main, ops), try /model later" {
		t.Fatalf("noticeText(busy_model with agents) = %q", got)
	}
	if got := noticeText("model_switched", map[string]string{"preset": "claude", "model": "claude-sonnet-4-6"}); got != "switched model to claude (claude-sonnet-4-6)" {
		t.Fatalf("noticeText(model_switched) = %q", got)
	}
	if got := noticeText("model_added", map[string]string{"preset": "gpt4o", "model": "gpt-4o"}); got != "added model gpt4o (gpt-4o)" {
		t.Fatalf("noticeText(model_added) = %q", got)
	}
	if got := noticeText("model_updated", map[string]string{"preset": "claude", "model": "claude-opus-4-6"}); got != "updated model claude (claude-opus-4-6)" {
		t.Fatalf("noticeText(model_updated) = %q", got)
	}
	if got := noticeText("model_unknown", map[string]string{"preset": "nope"}); got != "unknown model preset nope, use /model to list them" {
		t.Fatalf("noticeText(model_unknown) = %q", got)
	}
}

func TestAgentPickerAddAgentFlow(t *testing.T) {
	e := &recordingView{
		fakeView: fakeView{
			bootstrap: &api.BootstrapState{
				State:  api.BootReady,
				Agents: []api.AgentSummary{{ID: "main", Name: "HyperBot", Model: "default"}},
			},
		},
	}
	tt := NewTui(e, WithUserID("uid-test"))
	tt.ta, _ = NewPrettyTextArea(0, 1, 0)
	tt.width, tt.height = 100, 30
	tt.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-test"})
	tt.syncBootstrapMeta()

	// 1. /add-agent 已移除：不再出现在命令补全里，dispatchSlash 返回未处理
	tt.ta.SetValue("/ad")
	tt.refilterSlashItems()
	if tt.slashPopup.isVisible() {
		t.Fatal("/ad must no longer match removed /add-agent command")
	}
	if res := tt.dispatchSlash("/add-agent"); res.handled {
		t.Fatalf("/add-agent must be unhandled, got %+v", res)
	}
	tt.ta.Reset()

	// 2. /agent 打开选择器并展示 + Add agent；下移选中 + Add agent 后实时刷新不跳动焦点
	if res := tt.dispatchSlash("/agent"); !res.handled || !tt.agentList.isVisible() {
		t.Fatalf("bare /agent = %+v, want agentList visible", res)
	}
	if plain := ansi.Strip(tt.agentList.View(100, 24)); !strings.Contains(plain, agentAddLabel) {
		t.Fatalf("agent picker missing %q:\n%s", agentAddLabel, plain)
	}
	tt.keyMsgHandler(specialKey(tea.KeyDown))
	if !tt.agentList.isAddSelected() {
		t.Fatalf("Down from last agent must select + Add agent, index=%d", tt.agentList.index)
	}
	e.bootstrap = &api.BootstrapState{
		State: api.BootReady,
		Agents: []api.AgentSummary{
			{ID: "main", Name: "HyperBot", Model: "default", Running: true},
			{ID: "peer", Name: "PeerBot", Model: "fast"},
		},
	}
	liveFrame, ok := tt.pullOnce(100)
	if !ok {
		t.Fatal("pullOnce while agentList open failed")
	}
	updated, _ := tt.applyFrame(liveFrame)
	tt = updated.(*TUI)
	if !tt.agentList.isAddSelected() || tt.agentList.index != 2 {
		t.Fatalf("live bootstrap refresh must keep cursor on + Add agent (index 2), got index=%d", tt.agentList.index)
	}

	// 3. 回车进入 Add Agent 表单，Esc 关闭并返回 /agent 选择器
	tt.keyMsgHandler(specialKey(tea.KeyEnter))
	if tt.agentList.isVisible() {
		t.Fatal("agentList must close when entering Add Agent modal")
	}
	if !tt.agentCreate.isVisible() || !tt.agentCreate.dismissible || !tt.agentCreate.returnToAgents {
		t.Fatalf("agentCreate state = visible:%v dismissible:%v returnToAgents:%v",
			tt.agentCreate.isVisible(), tt.agentCreate.dismissible, tt.agentCreate.returnToAgents)
	}
	if plain := ansi.Strip(tt.draw()); !strings.Contains(plain, agentCreateTitleRuntime) || !strings.Contains(plain, agentCreateHintBack) {
		t.Fatalf("Add Agent opened from /agent missing back hint:\n%s", plain)
	}
	m, escCmd := tt.keyMsgHandler(specialKey(tea.KeyEscape))
	tt = m.(*TUI)
	if escCmd != nil || tt.agentCreate.isVisible() || !tt.agentList.isVisible() || !tt.agentList.dismissible {
		t.Fatalf("esc from Add Agent must return to runtime agentList: cmd=%v createVisible=%v listVisible=%v dismissible=%v",
			escCmd, tt.agentCreate.isVisible(), tt.agentList.isVisible(), tt.agentList.dismissible)
	}

	// 4. 表单提交：重复名报错留弹窗，修正后成功关闭弹窗、切入新 Agent 并写本地通知
	e.createAgent = func(name string) (string, error) {
		switch name {
		case "dup":
			return "", errors.New(`agent "dup" already exists`)
		case "Ops Bot":
			e.bootstrap = &api.BootstrapState{
				State: api.BootReady,
				Agents: []api.AgentSummary{
					{ID: "main", Name: "HyperBot", Model: "default"},
					{ID: "peer", Name: "PeerBot", Model: "fast"},
					{ID: "ops-bot", Name: "Ops Bot", Model: "default"},
				},
			}
			return "ops-bot", nil
		default:
			return "", errors.New("unexpected agent name: " + name)
		}
	}
	// 当前在 main（index 0），上移一次直接回绕到末尾 + Add agent
	tt.keyMsgHandler(specialKey(tea.KeyUp))
	if !tt.agentList.isAddSelected() {
		t.Fatalf("Up from index 0 must wrap to + Add agent, index=%d", tt.agentList.index)
	}
	tt.keyMsgHandler(specialKey(tea.KeyEnter))
	for _, r := range "dup" {
		tt.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	_, cmd := tt.keyMsgHandler(specialKey(tea.KeyEnter))
	m, _ = tt.Update(cmd())
	tt = m.(*TUI)
	if !tt.agentCreate.isVisible() || !strings.Contains(tt.agentCreate.errText, "already exists") {
		t.Fatalf("modal error must stay visible with errText, visible=%v err=%q", tt.agentCreate.isVisible(), tt.agentCreate.errText)
	}
	for range "dup" {
		tt.keyMsgHandler(specialKey(tea.KeyBackspace))
	}
	for _, r := range "Ops Bot" {
		tt.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	_, cmd = tt.keyMsgHandler(specialKey(tea.KeyEnter))
	m, _ = tt.Update(cmd())
	tt = m.(*TUI)
	if tt.agentCreate.isVisible() || tt.agentCreate.returnToAgents || tt.currentTarget().AgentID != "ops-bot" {
		t.Fatalf("after modal create expected ops-bot and closed modal, got visible=%v return=%v target=%+v",
			tt.agentCreate.isVisible(), tt.agentCreate.returnToAgents, tt.currentTarget())
	}
	if ln := tt.localNotice.Load(); ln == nil || ln.Kind != "success" || ln.Code != "agent_created" || ln.Params["id"] != "ops-bot" {
		t.Fatalf("local notice after modal create = %+v", ln)
	}

	// 5. 启动不可取消 Select Agent 选择器也能进入 + Add agent，保持空白画布且 Esc 返回选择器不退出
	tt.openStartupAgentPicker()
	tt.keyMsgHandler(specialKey(tea.KeyUp))
	if !tt.agentList.isAddSelected() {
		t.Fatalf("startup picker Up must wrap to + Add agent, index=%d", tt.agentList.index)
	}
	tt.keyMsgHandler(specialKey(tea.KeyEnter))
	if !tt.agentCreate.isVisible() || tt.agentCreate.isDismissible() || !tt.agentCreate.returnToAgents {
		t.Fatalf("startup + Add agent must open non-dismissible create modal with returnToAgents: visible=%v dismissible=%v return=%v",
			tt.agentCreate.isVisible(), tt.agentCreate.isDismissible(), tt.agentCreate.returnToAgents)
	}
	if plain := ansi.Strip(tt.draw()); !strings.Contains(plain, agentCreateTitleRuntime) || !strings.Contains(plain, agentCreateHintBack) {
		t.Fatalf("startup Add Agent draw missing back copy:\n%s", plain)
	}
	m, bootEscCmd := tt.keyMsgHandler(specialKey(tea.KeyEscape))
	tt = m.(*TUI)
	if bootEscCmd != nil || tt.agentCreate.isVisible() || !tt.agentList.isVisible() || tt.agentList.isDismissible() {
		t.Fatalf("esc from startup Add Agent must return to non-dismissible agentList: cmd=%v createVisible=%v listVisible=%v dismissible=%v",
			bootEscCmd, tt.agentCreate.isVisible(), tt.agentList.isVisible(), tt.agentList.isDismissible())
	}

	if got := noticeText("agent_created", map[string]string{"id": "ops-bot"}); got != "created agent ops-bot" {
		t.Fatalf("noticeText(agent_created) = %q", got)
	}
	if got := noticeText("agent_create_failed", map[string]string{"err": "exists"}); got != "failed to create agent: exists" {
		t.Fatalf("noticeText(agent_create_failed) = %q", got)
	}
}
