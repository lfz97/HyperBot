package tui

import (
	"strings"
	"testing"

	"HyperBot/service/api"
	"github.com/charmbracelet/x/ansi"
)

func TestPullBootstrapsClientOwnedTarget(t *testing.T) {
	fake := &fakeView{}
	tu := NewTui(fake, WithUserID("uid-test"))
	tu.ta, _ = NewPrettyTextArea(0, 1, 0)
	tu.width, tu.height = 100, 30

	// 网关就绪前不建立目标
	if got := tu.currentTarget(); got.Valid() {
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
	if !tgt.Valid() || tgt.AgentID != "main" || tgt.UserID != "uid-test" || tgt.SessionID == "" {
		t.Fatalf("applyFrame must establish a client-owned target, got %+v", tgt)
	}
	if tu.cursor["main"] != tgt.SessionID {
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
	if !tu.engine.SubmitInput(tu.currentTarget(), "hello") {
		t.Fatal("SubmitInput failed")
	}
	if fake.lastKey != tgt {
		t.Fatalf("submit addressed %+v, want %+v", fake.lastKey, tgt)
	}
}

func TestPullRecomposesBannerOnTargetSwitch(t *testing.T) {
	eng := &bannerPullView{fakeView: &fakeView{}, info: sampleBannerInfo()}
	tu := NewTui(eng)
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-a"})

	if _, ok := tu.pullOnce(140); !ok {
		t.Fatal("first pull failed")
	}
	if !tu.pull.bannerDone {
		t.Fatal("banner must be composed for a valid target")
	}

	// 换 Agent/会话后横幅必须按新目标重排，而不是沿用旧缓存
	tu.setTarget(api.SessionKey{AgentID: "ops", UserID: "uid-test", SessionID: "sess-b"})
	if _, ok := tu.pullOnce(140); !ok {
		t.Fatal("second pull failed")
	}
	if tu.pull.lastTarget.AgentID != "ops" {
		t.Fatalf("pull state must track the new target, got %+v", tu.pull.lastTarget)
	}
	if !tu.pull.bannerDone {
		t.Fatal("banner must be recomposed after a target switch")
	}
}

func TestPullMultiAgentDirectEntryRespectsLastAgentAndFallback(t *testing.T) {
	agents := []api.AgentSummary{
		{ID: "alpha", Name: "Alpha", Model: "default"},
		{ID: "main", Name: "HyperBot", Model: "default"},
		{ID: "ops", Name: "OpsBot", Model: "fast"},
	}

	// 1. 存在有效 last_agent 时直接进入该 Agent（不弹启动选择器，且不触发冗余写盘）
	var saved1 []string
	fake1 := &fakeView{bootstrap: &api.BootstrapState{Ready: true, HasModels: true, Agents: agents}}
	tu1 := NewTui(fake1, WithUserID("uid-1"), WithLastAgent("ops"), WithOnAgentChange(func(id string) {
		saved1 = append(saved1, id)
	}))
	tu1.ta, _ = NewPrettyTextArea(0, 1, 0)
	tu1.width, tu1.height = 100, 30

	frame, ok := tu1.pullOnce(100)
	if !ok || frame.bootAgent != "ops" || frame.bootPromptModel {
		t.Fatalf("expected direct bootAgent=ops, got %+v (ok=%v)", frame, ok)
	}
	m, _ := tu1.applyFrame(frame)
	tu1 = m.(*TUI)
	if tu1.agentList.isVisible() || tu1.currentTarget().AgentID != "ops" {
		t.Fatalf("expected ops active without picker, visible=%v target=%+v", tu1.agentList.isVisible(), tu1.currentTarget())
	}
	if len(saved1) != 0 {
		t.Fatalf("entering remembered last_agent must not redundantly invoke onAgentChange, got %v", saved1)
	}
	// 运行期切换 Agent 触发 onAgentChange 持久化
	tu1.enterAgent("alpha")
	if len(saved1) != 1 || saved1[0] != "alpha" {
		t.Fatalf("switching agent must persist new last_agent, got %v", saved1)
	}

	// 2. last_agent 不存在或为空时回退到 main，并更新持久化记录
	var saved2 []string
	fake2 := &fakeView{bootstrap: &api.BootstrapState{Ready: true, HasModels: true, Agents: agents}}
	tu2 := NewTui(fake2, WithUserID("uid-2"), WithLastAgent("deleted-agent"), WithOnAgentChange(func(id string) {
		saved2 = append(saved2, id)
	}))
	tu2.ta, _ = NewPrettyTextArea(0, 1, 0)
	tu2.width, tu2.height = 100, 30
	f2, _ := tu2.pullOnce(100)
	m, _ = tu2.applyFrame(f2)
	tu2 = m.(*TUI)
	if tu2.currentTarget().AgentID != "main" {
		t.Fatalf("stale last_agent must fallback to main, got %+v", tu2.currentTarget())
	}
	if len(saved2) != 1 || saved2[0] != "main" {
		t.Fatalf("fallback to main must persist updated last_agent, got %v", saved2)
	}

	// 3. 无 main 时回退到列表首个 Agent
	fake3 := &fakeView{bootstrap: &api.BootstrapState{
		Ready:     true,
		HasModels: true,
		Agents:    []api.AgentSummary{{ID: "ops", Name: "OpsBot", Model: "fast"}, {ID: "qa", Name: "QABot", Model: "default"}},
	}}
	tu3 := NewTui(fake3, WithUserID("uid-3"))
	tu3.ta, _ = NewPrettyTextArea(0, 1, 0)
	tu3.width, tu3.height = 100, 30
	f3, _ := tu3.pullOnce(100)
	m, _ = tu3.applyFrame(f3)
	tu3 = m.(*TUI)
	if tu3.currentTarget().AgentID != "ops" || tu3.agentList.isVisible() {
		t.Fatalf("without main must fallback to first agent ops directly, target=%+v list=%v", tu3.currentTarget(), tu3.agentList.isVisible())
	}
}

func TestPullStartupSingleAgentEntersDirectly(t *testing.T) {
	fake := &fakeView{
		bootstrap: &api.BootstrapState{
			Ready:     true,
			HasModels: true,
			Agents:    []api.AgentSummary{{ID: "ops", Name: "OpsBot", Model: "default"}},
		},
	}
	tu := NewTui(fake, WithUserID("uid-single"))
	tu.ta, _ = NewPrettyTextArea(0, 1, 0)
	tu.width, tu.height = 100, 30

	frame, ok := tu.pullOnce(100)
	if !ok {
		t.Fatal("pullOnce failed")
	}
	if frame.bootAgent != "ops" || frame.bootPromptModel {
		t.Fatalf("single agent startup must set bootAgent=ops directly: %+v", frame)
	}
	updated, _ := tu.applyFrame(frame)
	tu = updated.(*TUI)
	if tu.agentList.isVisible() || tu.agentCreate.isVisible() {
		t.Fatal("single agent startup must not open picker or create modal")
	}
	if tgt := tu.currentTarget(); !tgt.Valid() || tgt.AgentID != "ops" || tgt.UserID != "uid-single" {
		t.Fatalf("entered target = %+v, want ops/uid-single", tgt)
	}
}

type refreshBannerView struct {
	*fakeView
	info    api.StartupInfo
	running bool
}

func (v *refreshBannerView) StartupInfo(agentID, sessionID string) (api.StartupInfo, bool) {
	info := v.info
	info.Agent = agentID
	return info, true
}

func (v *refreshBannerView) RunState(key api.SessionKey) api.RunState {
	return api.RunState{Running: v.running}
}

func TestPullRefreshesBannerOnModelSaveRunningDoneAndEmptyTarget(t *testing.T) {
	eng := &refreshBannerView{
		fakeView: &fakeView{},
		info:     sampleBannerInfo(),
	}
	eng.info.Endpoint = "ep-1"
	tu := NewTui(eng)
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-main"})

	f1, ok := tu.pullOnce(140)
	if !ok || !strings.Contains(ansi.Strip(f1.view), "ep-1") {
		t.Fatalf("initial frame missing ep-1: ok=%v view=%q", ok, ansi.Strip(f1.view))
	}

	// /model 保存成功后递增 bannerGen，下一帧即按新信息重排横幅
	eng.info.Endpoint = "ep-2"
	m, _ := tu.Update(modelSavedMsg{})
	tu = m.(*TUI)
	f2, ok := tu.pullOnce(140)
	if !ok || !strings.Contains(ansi.Strip(f2.view), "ep-2") {
		t.Fatalf("modelSavedMsg must refresh banner: ok=%v view=%q", ok, ansi.Strip(f2.view))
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

	// 切换到未建房的空白 Agent 时也必须立即重排，不能残存上一 Agent 画面
	tu.setTarget(api.SessionKey{AgentID: "ops", UserID: "uid-test", SessionID: "sess-ops"})
	f4, ok := tu.pullOnce(140)
	if !ok || !strings.Contains(ansi.Strip(f4.view), "ops") {
		t.Fatalf("switching to empty target must recompose view immediately: ok=%v view=%q", ok, ansi.Strip(f4.view))
	}
}
