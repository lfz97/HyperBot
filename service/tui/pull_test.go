package tui

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

type fatalPullView struct {
	*fakeView
	composeCalls int
}

func (v *fatalPullView) RunStateJSON(agentID, userID, sessionID string) string {
	return `{"running":false,"fatal":{"text":"fatal exploded"}}`
}

func (v *fatalPullView) Records(agentID, userID, sessionID string) []string {
	v.composeCalls++
	return nil
}

func TestPullOnceComposesSameFatalOnlyOnce(t *testing.T) {
	engine := &fatalPullView{fakeView: &fakeView{}}
	tu := NewTui(engine)
	const width = 80

	// 预设版本与宽度，确保首次重组仅由 fatal 触发。
	tu.pull.seenVersion = engine.Version("", "", "")
	tu.pull.composedWidth = width

	first, ok := tu.pullOnce(width)
	if !ok {
		t.Fatal("first pull failed")
	}
	if got := engine.composeCalls; got != 1 {
		t.Fatalf("first fatal triggered %d composes, want 1", got)
	}
	if !strings.Contains(first.view, "fatal exploded") {
		t.Fatalf("first fatal missing from composed view: %q", first.view)
	}

	// 清零上次重组时间使节流窗口立即过期，验证相同 fatal 不再重组。
	tu.pull.lastCompose = time.Time{}
	if _, ok := tu.pullOnce(width); !ok {
		t.Fatal("second pull failed")
	}
	if got := engine.composeCalls; got != 1 {
		t.Fatalf("identical fatal triggered another compose: got %d composes, want 1", got)
	}
	if tu.pull.pending {
		t.Fatal("identical fatal left another compose pending")
	}
}

func TestPullBootstrapsClientOwnedTarget(t *testing.T) {
	fake := &fakeView{}
	tu := NewTui(fake, WithUserID("uid-test"))
	tu.ta, _ = NewPrettyTextArea(0, 1, 0)
	tu.width, tu.height = 100, 30

	// 网关就绪前不建立目标
	if got := tu.currentTarget(); got.valid() {
		t.Fatalf("target must start empty, got %+v", got)
	}

	frame, ok := tu.pullOnce(100)
	if !ok {
		t.Fatal("pullOnce failed")
	}
	if frame.bootAgent != "main" {
		t.Fatalf("frame must carry the gateway default agent: %+v", frame)
	}
	updated, _ := tu.applyFrame(frame)
	tu = updated.(*TUI)

	tgt := tu.currentTarget()
	if !tgt.valid() || tgt.agentID != "main" || tgt.userID != "uid-test" || tgt.sessionID == "" {
		t.Fatalf("applyFrame must establish a client-owned target, got %+v", tgt)
	}
	if tu.cursor["main"] != tgt.sessionID {
		t.Fatal("the first session must be remembered as the agent cursor")
	}

	// 目标建立后停止轮询启动态，且后续提交都带这个三元组
	next, ok := tu.pullOnce(100)
	if !ok {
		t.Fatal("second pullOnce failed")
	}
	if next.bootAgent != "" {
		t.Fatal("boot polling must stop once the target is established")
	}
	if !tu.submitInput("hello") {
		t.Fatal("submitInput failed")
	}
	if fake.lastKey != tgt {
		t.Fatalf("submit addressed %+v, want %+v", fake.lastKey, tgt)
	}
}

func TestPullRecomposesBannerOnTargetSwitch(t *testing.T) {
	eng := &bannerPullView{fakeView: &fakeView{}, info: sampleBannerInfo()}
	tu := NewTui(eng)
	tu.setTarget(sessionTarget{agentID: "main", userID: "uid-test", sessionID: "sess-a"})

	if _, ok := tu.pullOnce(140); !ok {
		t.Fatal("first pull failed")
	}
	if !tu.pull.bannerDone {
		t.Fatal("banner must be composed for a valid target")
	}

	// 换 Agent/会话后横幅必须按新目标重排，而不是沿用旧缓存
	tu.setTarget(sessionTarget{agentID: "ops", userID: "uid-test", sessionID: "sess-b"})
	if _, ok := tu.pullOnce(140); !ok {
		t.Fatal("second pull failed")
	}
	if tu.pull.lastTarget.agentID != "ops" {
		t.Fatalf("pull state must track the new target, got %+v", tu.pull.lastTarget)
	}
	if !tu.pull.bannerDone {
		t.Fatal("banner must be recomposed after a target switch")
	}
}

func TestPullStartupAgentPickerFlow(t *testing.T) {
	fake := &fakeView{
		bootstrapJSON: `{"state":"ready","defaultAgent":"main","agents":[{"id":"main","name":"HyperBot","model":"default"},{"id":"ops","name":"OpsBot","model":"fast"}]}`,
	}
	tu := NewTui(fake, WithUserID("uid-boot"))
	tu.ta, _ = NewPrettyTextArea(0, 1, 0)
	tu.width, tu.height = 100, 30

	frame, ok := tu.pullOnce(100)
	if !ok {
		t.Fatal("pullOnce failed")
	}
	if !frame.bootNeedsPick || frame.bootAgent != "" {
		t.Fatalf("startup with >=2 agents must open picker before setting target: %+v", frame)
	}
	updated, _ := tu.applyFrame(frame)
	tu = updated.(*TUI)

	if tu.currentTarget().valid() {
		t.Fatalf("target must remain unset until user selects an agent, got %+v", tu.currentTarget())
	}
	if !tu.agentList.isVisible() || tu.agentList.dismissible {
		t.Fatalf("startup picker must open in non-dismissible mode: visible=%v dismissible=%v", tu.agentList.isVisible(), tu.agentList.dismissible)
	}
	if plain := ansi.Strip(tu.draw()); !strings.Contains(plain, "Select Agent") {
		t.Fatalf("startup picker missing from blank-canvas draw:\n%s", plain)
	}

	// 启动选择器不可取消：按 Esc 触发退出
	_, quitCmd := tu.keyMsgHandler(specialKey(tea.KeyEscape))
	if quitCmd == nil {
		t.Fatal("esc on startup non-dismissible agent picker must return quit cmd")
	}
	if _, isQuit := quitCmd().(tea.QuitMsg); !isQuit {
		t.Fatal("esc cmd on startup picker must yield tea.QuitMsg")
	}

	// 向下移动后，下一轮 pullOnce 不应再次下发 bootNeedsPick 覆盖用户焦点
	tu.keyMsgHandler(specialKey(tea.KeyDown))
	if tu.agentList.index != 1 {
		t.Fatalf("expected cursor on index 1 (ops), got %d", tu.agentList.index)
	}
	second, ok := tu.pullOnce(100)
	if !ok || second.bootNeedsPick {
		t.Fatalf("subsequent frames must not re-send bootNeedsPick: ok=%v bootNeedsPick=%v", ok, second.bootNeedsPick)
	}
	updated, _ = tu.applyFrame(second)
	tu = updated.(*TUI)
	if tu.agentList.index != 1 {
		t.Fatalf("cursor moved by user must survive pull frames, got %d", tu.agentList.index)
	}

	// 回车进入 ops
	tu.keyMsgHandler(specialKey(tea.KeyEnter))
	if tu.agentList.isVisible() {
		t.Fatal("enter on startup picker must close picker")
	}
	tgt := tu.currentTarget()
	if !tgt.valid() || tgt.agentID != "ops" || tgt.userID != "uid-boot" {
		t.Fatalf("entered target = %+v, want ops/uid-boot", tgt)
	}
	third, ok := tu.pullOnce(100)
	if !ok || third.bootNeedsPick || third.bootAgent != "" {
		t.Fatalf("after entering chosen agent, boot polling must stop: %+v", third)
	}
}

func TestPullStartupSingleAgentEntersDirectly(t *testing.T) {
	fake := &fakeView{
		bootstrapJSON: `{"state":"ready","defaultAgent":"ops","agents":[{"id":"ops","name":"OpsBot","model":"default"}]}`,
	}
	tu := NewTui(fake, WithUserID("uid-single"))
	tu.ta, _ = NewPrettyTextArea(0, 1, 0)
	tu.width, tu.height = 100, 30

	frame, ok := tu.pullOnce(100)
	if !ok {
		t.Fatal("pullOnce failed")
	}
	if frame.bootAgent != "ops" || frame.bootNeedsPick || frame.bootCreateAgent {
		t.Fatalf("single agent startup must set bootAgent=ops directly: %+v", frame)
	}
	updated, _ := tu.applyFrame(frame)
	tu = updated.(*TUI)
	if tu.agentList.isVisible() || tu.agentCreate.isVisible() {
		t.Fatal("single agent startup must not open picker or create modal")
	}
	if tgt := tu.currentTarget(); !tgt.valid() || tgt.agentID != "ops" || tgt.userID != "uid-single" {
		t.Fatalf("entered target = %+v, want ops/uid-single", tgt)
	}
}

func TestPullStartupEmptyAgentsOpensCreateFlow(t *testing.T) {
	created := false
	fake := &fakeView{
		bootstrapJSON: `{"state":"ready","defaultAgent":"","agents":[]}`,
	}
	fake.createAgent = func(name string) (string, error) {
		if name == "dup" {
			return "", errors.New(`agent "dup" already exists`)
		}
		created = true
		fake.bootstrapJSON = `{"state":"ready","defaultAgent":"ops-bot","agents":[{"id":"ops-bot","name":"Ops Bot","model":"default"}]}`
		return "ops-bot", nil
	}
	tu := NewTui(fake, WithUserID("uid-create"))
	tu.ta, _ = NewPrettyTextArea(0, 1, 0)
	tu.width, tu.height = 100, 30

	frame, ok := tu.pullOnce(100)
	if !ok {
		t.Fatal("pullOnce failed")
	}
	if !frame.bootCreateAgent || frame.bootAgent != "" || frame.bootNeedsPick {
		t.Fatalf("0-agent startup must emit bootCreateAgent: %+v", frame)
	}
	updated, _ := tu.applyFrame(frame)
	tu = updated.(*TUI)
	if !tu.agentCreate.isVisible() || tu.agentCreate.dismissible || tu.currentTarget().valid() {
		t.Fatalf("expected non-dismissible visible create modal without active target")
	}
	if plain := ansi.Strip(tu.draw()); !strings.Contains(plain, agentCreateTitle) {
		t.Fatalf("blank canvas missing create modal:\n%s", plain)
	}
	_, quitCmd := tu.keyMsgHandler(specialKey(tea.KeyEscape))
	if quitCmd == nil {
		t.Fatal("esc on non-dismissible startup create modal must return quit cmd")
	}
	if _, isQuit := quitCmd().(tea.QuitMsg); !isQuit {
		t.Fatal("esc cmd on startup create modal must yield tea.QuitMsg")
	}

	// 空名称提交不触发 Gateway，直接在本地提示必填
	_, emptyCmd := tu.keyMsgHandler(specialKey(tea.KeyEnter))
	if emptyCmd != nil || tu.agentCreate.errText == "" {
		t.Fatalf("empty submit must stay local with validation error, got cmd=%v err=%q", emptyCmd, tu.agentCreate.errText)
	}

	// 输入名称后后续 pullOnce 不得重发 bootCreateAgent 清空输入
	for _, r := range "dup" {
		tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	second, ok := tu.pullOnce(100)
	if !ok || second.bootCreateAgent {
		t.Fatalf("subsequent frames must not re-send bootCreateAgent: %+v", second)
	}
	updated, _ = tu.applyFrame(second)
	tu = updated.(*TUI)
	if got := tu.agentCreate.input.Value(); got != "dup" {
		t.Fatalf("user input lost across pull frame: %q", got)
	}

	// 后端返回冲突错误时停留在创建页展示错误并可改名重试
	_, cmd := tu.keyMsgHandler(specialKey(tea.KeyEnter))
	if cmd == nil {
		t.Fatal("expected createAgentCmd on non-empty submit")
	}
	m, _ := tu.Update(cmd())
	tu = m.(*TUI)
	if !tu.agentCreate.isVisible() || tu.agentCreate.busy || !strings.Contains(tu.agentCreate.errText, "already exists") {
		t.Fatalf("expected error displayed cleanly on create modal: visible=%v busy=%v err=%q", tu.agentCreate.isVisible(), tu.agentCreate.busy, tu.agentCreate.errText)
	}

	// 清空并重填有效名称，创建成功后自动进入新 Agent
	for range "dup" {
		tu.keyMsgHandler(specialKey(tea.KeyBackspace))
	}
	for _, r := range "Ops Bot" {
		tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	_, cmd = tu.keyMsgHandler(specialKey(tea.KeyEnter))
	m, _ = tu.Update(cmd())
	tu = m.(*TUI)
	if !created || tu.agentCreate.isVisible() {
		t.Fatalf("create must succeed and close modal: created=%v visible=%v", created, tu.agentCreate.isVisible())
	}
	if tgt := tu.currentTarget(); !tgt.valid() || tgt.agentID != "ops-bot" || tgt.userID != "uid-create" {
		t.Fatalf("target after creating first agent = %+v, want ops-bot/uid-create", tgt)
	}
}

type refreshBannerView struct {
	*fakeView
	info     wireStartupInfo
	running  bool
	versions map[string]uint64
}

func (v *refreshBannerView) StartupInfoJSON(agentID, sessionID string) (string, bool) {
	info := v.info
	info.Agent = agentID
	b, _ := json.Marshal(info)
	return string(b), true
}

func (v *refreshBannerView) RunStateJSON(agentID, userID, sessionID string) string {
	if v.running {
		return `{"running":true}`
	}
	return `{"running":false}`
}

func (v *refreshBannerView) Version(agentID, userID, sessionID string) uint64 {
	return v.versions[agentID]
}

func TestPullRefreshesBannerOnConfigSaveRunningDoneAndVersionZero(t *testing.T) {
	eng := &refreshBannerView{
		fakeView: &fakeView{},
		info:     sampleBannerInfo(),
		versions: map[string]uint64{"main": 1, "ops": 0},
	}
	eng.info.Endpoint = "ep-1"
	tu := NewTui(eng)
	tu.setTarget(sessionTarget{agentID: "main", userID: "uid-test", sessionID: "sess-main"})

	f1, ok := tu.pullOnce(140)
	if !ok || !strings.Contains(ansi.Strip(f1.view), "ep-1") {
		t.Fatalf("initial frame missing ep-1: ok=%v view=%q", ok, ansi.Strip(f1.view))
	}

	// /config 保存成功后递增 bannerGen，下一帧即按新信息重排横幅
	eng.info.Endpoint = "ep-2"
	m, _ := tu.Update(configAppliedMsg{})
	tu = m.(*TUI)
	f2, ok := tu.pullOnce(140)
	if !ok || !strings.Contains(ansi.Strip(f2.view), "ep-2") {
		t.Fatalf("configAppliedMsg must refresh banner: ok=%v view=%q", ok, ansi.Strip(f2.view))
	}

	// 运行结束（running -> idle）后也应刷新横幅计数
	eng.running = true
	if _, ok := tu.pullOnce(140); !ok {
		t.Fatal("running pullOnce failed")
	}
	eng.running = false
	eng.info.MCP = 7
	f3, ok := tu.pullOnce(140)
	if !ok || !strings.Contains(ansi.Strip(f3.view), "mcp 7") {
		t.Fatalf("running->idle must refresh banner mcp count: ok=%v view=%q", ok, ansi.Strip(f3.view))
	}

	// 切换到 Version()==0 的未建房 Agent 时也必须立即重排，不能残存上一 Agent 画面
	tu.setTarget(sessionTarget{agentID: "ops", userID: "uid-test", sessionID: "sess-ops"})
	f4, ok := tu.pullOnce(140)
	if !ok || !strings.Contains(ansi.Strip(f4.view), "ops") {
		t.Fatalf("switching to Version()==0 target must recompose view immediately: ok=%v view=%q", ok, ansi.Strip(f4.view))
	}
}
