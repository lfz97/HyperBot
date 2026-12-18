package tui

import (
	"strings"
	"testing"

	"HyperBot/service/api"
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
	tu.cfgPage.open(prefill)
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
		models: []api.ModelPreset{
			{Preset: "default", Model: "gpt-4o", APIType: "openai", ContextWindow: 128000, Vision: true, Current: true},
		},
		modelPresets: map[string]map[string]string{
			"default": {
				"model":            "gpt-4o",
				"baseurl":          "https://api.openai.com/v1",
				"apikey":           "sk-oai",
				"apitype":          "openai",
				"contextwindow":    "128000",
				"reasoning_effort": "",
				"vision":           "true",
			},
		},
	}
	tu := NewTui(fv)
	ta, _ := NewPrettyTextArea(90, 1, 0)
	tu.ta = ta
	tu.width = 100
	tu.height = 32
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-1"})
	tu.applyViewText("existing chat line")
	tu.recalcComponentSize()

	// 通过 /model 打开选择器，再按 e 进入编辑浮层：保留主视图背景并展示 Edit Model 标题与 esc back 提示
	tu.ta.SetValue("/model")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !tu.modelList.isVisible() {
		t.Fatal("/model must open modelList picker")
	}
	if tu.ta.Value() != "" {
		t.Fatalf("/model must clear input box, got %q", tu.ta.Value())
	}

	tu.keyMsgHandler(tea.KeyPressMsg{Code: 'e', Text: "e"})
	if !tu.cfgPage.isVisible() || !tu.cfgPage.dismissible || tu.cfgPage.mode != configModeEdit {
		t.Fatalf("e on preset must open dismissible edit cfgPage, visible=%v dismissible=%v mode=%v",
			tu.cfgPage.isVisible(), tu.cfgPage.dismissible, tu.cfgPage.mode)
	}
	if tu.modelList.isVisible() {
		t.Fatal("modelList must close when entering edit form")
	}

	pageView := ansi.Strip(tu.cfgPage.View(tu.width, tu.height))
	if !strings.Contains(pageView, "Edit Model · default") || !strings.Contains(pageView, configHintEdit) {
		t.Fatalf("edit configPage View missing title/hint:\n%s", pageView)
	}
	if got := tu.cfgPage.values(); got["model"] != "gpt-4o" || got["vision"] != "true" {
		t.Fatalf("edit prefill = %+v", got)
	}

	screen := ansi.Strip(tu.draw())
	if !strings.Contains(screen, "existing chat line") || !strings.Contains(screen, "Edit Model · default") {
		t.Fatalf("dismissible draw() must overlay edit page on main chat view:\n%s", screen)
	}

	// 从 /model 进入的表单按 Esc 退回 /model 浮层且不退出程序
	tu.cfgPage.errText = "previous error"
	_, cmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEscape})
	if cmd != nil {
		t.Fatal("Esc in edit mode must not quit")
	}
	if tu.cfgPage.isVisible() || tu.cfgPage.errText != "" {
		t.Fatalf("Esc must dismiss cfgPage and clear errText, visible=%v err=%q", tu.cfgPage.isVisible(), tu.cfgPage.errText)
	}
	if !tu.modelList.isVisible() {
		t.Fatal("Esc from edit form opened via /model must return to modelList")
	}
}

// 首次启动的配置页必须扛住 pull 链的后续帧：bootField 是「打开页面」的一次性指令，
// 不是幂等状态——每帧重发会让 open() 把焦点与用户输入重置回预填值。
func TestFirstStartupConfigPageSurvivesPullFrames(t *testing.T) {
	fv := &fakeView{
		bootstrap: &api.BootstrapState{State: api.BootConfigNeeded, Agents: []api.AgentSummary{}},
		config: &api.ConfigState{
			State: api.BootConfigNeeded,
			Fields: map[string]string{
				"model":            "deepseek-reasoner",
				"baseurl":          "https://api.deepseek.com",
				"apikey":           "sk-template",
				"apitype":          "openai",
				"contextwindow":    "1000000",
				"reasoning_effort": "max",
				"vision":           "false",
			},
		},
	}
	tu := NewTui(fv)
	tu.ta, _ = NewPrettyTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32

	frame, ok := tu.pullOnce(100)
	if !ok {
		t.Fatal("first pullOnce failed")
	}
	m, _ := tu.applyFrame(frame)
	tu = m.(*TUI)
	if !tu.cfgPage.isVisible() || tu.cfgPage.dismissible {
		t.Fatalf("first startup must open the non-dismissible config page, visible=%v dismissible=%v",
			tu.cfgPage.isVisible(), tu.cfgPage.dismissible)
	}

	// 用户切到第二个字段并输入
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})
	tu.keyMsgHandler(tea.KeyPressMsg{Code: 'X', Text: "X"})
	focusBefore := tu.cfgPage.focus
	valueBefore := tu.cfgPage.values()["baseurl"]
	if focusBefore != 1 || !strings.HasSuffix(valueBefore, "X") {
		t.Fatalf("setup: focus=%d baseurl=%q, want focus 1 and a typed suffix", focusBefore, valueBefore)
	}

	// 后续帧（真实场景每 30ms 一帧）不得重置焦点与已输入内容
	for i := 0; i < 3; i++ {
		next, ok := tu.pullOnce(100)
		if !ok {
			t.Fatalf("pullOnce %d failed", i)
		}
		m, _ := tu.applyFrame(next)
		tu = m.(*TUI)
		if got := tu.cfgPage.focus; got != focusBefore {
			t.Fatalf("frame %d reset focus to %d, want %d", i, got, focusBefore)
		}
		if got := tu.cfgPage.values()["baseurl"]; got != valueBefore {
			t.Fatalf("frame %d reset baseurl to %q, want %q", i, got, valueBefore)
		}
	}
}

// firstRunView 模拟首次启动：config 态 -> 保存成功后转 ready 态。
type firstRunView struct {
	fakeView
	saved map[string]string
}

func (v *firstRunView) Bootstrap() api.BootstrapState {
	if v.saved == nil {
		return api.BootstrapState{State: api.BootConfigNeeded, Agents: []api.AgentSummary{}}
	}
	return api.BootstrapState{
		State:  api.BootReady,
		Agents: []api.AgentSummary{{ID: "main", Name: "HyperBot", Model: "default"}},
	}
}

func (v *firstRunView) ConfigState(agentID string) api.ConfigState {
	if v.saved == nil {
		return api.ConfigState{
			State: api.BootConfigNeeded,
			Fields: map[string]string{
				"model":            "deepseek-reasoner",
				"baseurl":          "https://api.deepseek.com",
				"apikey":           "sk-template",
				"apitype":          "openai",
				"contextwindow":    "1000000",
				"reasoning_effort": "max",
				"vision":           "false",
			},
		}
	}
	return api.ConfigState{State: api.BootReady}
}

func (v *firstRunView) UpdateConfig(agentID string, vals map[string]string) error {
	v.saved = vals
	return nil
}

// 首次启动完整走通：开页 -> 改字段 -> 提交 -> 关页 -> 建立目标 -> 能提交对话。
func TestFirstRunConfigToChatFlow(t *testing.T) {
	fv := &firstRunView{}
	tu := NewTui(fv, WithUserID("uid-new"))
	tu.ta, _ = NewPrettyTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32

	pull := func() {
		t.Helper()
		frame, ok := tu.pullOnce(100)
		if !ok {
			t.Fatal("pullOnce failed")
		}
		m, _ := tu.applyFrame(frame)
		tu = m.(*TUI)
	}

	pull()
	if !tu.cfgPage.isVisible() || tu.cfgPage.dismissible {
		t.Fatal("first run must open the non-dismissible config page")
	}

	// 逐字段输入：焦点移动与文本都必须在后续帧中存活
	// （预填值是可编辑文本，键入追加在光标处；只有粘贴才清空预填，见 tui.go 的 PasteMsg 分支）
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // baseurl
	for _, r := range "https://aigw.example/v1" {
		tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	typed := tu.cfgPage.values()["baseurl"]
	if !strings.HasSuffix(typed, "https://aigw.example/v1") {
		t.Fatalf("typed text not accepted: %q", typed)
	}
	pull()
	if got := tu.cfgPage.values()["baseurl"]; got != typed {
		t.Fatalf("typed baseurl lost across frames: %q, want %q", got, typed)
	}
	if tu.cfgPage.focus != 1 {
		t.Fatalf("focus lost across frames: %d", tu.cfgPage.focus)
	}

	// 提交保存
	_, cmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("enter must return the async save cmd")
	}
	m, _ := tu.Update(cmd())
	tu = m.(*TUI)
	if tu.cfgPage.isVisible() {
		t.Fatal("config page must close after a successful save")
	}
	if fv.saved["baseurl"] != typed {
		t.Fatalf("saved values = %+v, want baseurl %q", fv.saved, typed)
	}

	// 网关转 ready 后，TUI 建立自己的三元组并能提交对话
	pull()
	tgt := tu.currentTarget()
	if !tgt.Valid() || tgt.AgentID != "main" || tgt.UserID != "uid-new" {
		t.Fatalf("target after first run = %+v", tgt)
	}
	if !tu.submitInput("hello") {
		t.Fatal("submitInput after first run failed")
	}
	if fv.lastKey != tgt {
		t.Fatalf("submit addressed %+v, want %+v", fv.lastKey, tgt)
	}
}

type configToPickerView struct {
	fakeView
	saved map[string]string
}

func (v *configToPickerView) Bootstrap() api.BootstrapState {
	agents := []api.AgentSummary{
		{ID: "main", Name: "HyperBot", Model: "default"},
		{ID: "ops", Name: "OpsBot", Model: "fast"},
	}
	if v.saved == nil {
		return api.BootstrapState{State: api.BootConfigNeeded, Agents: agents}
	}
	return api.BootstrapState{State: api.BootReady, Agents: agents}
}

func (v *configToPickerView) ConfigState(agentID string) api.ConfigState {
	if v.saved == nil {
		return api.ConfigState{
			State: api.BootConfigNeeded,
			Fields: map[string]string{
				"model":            "deepseek-reasoner",
				"baseurl":          "https://api.deepseek.com",
				"apikey":           "",
				"apitype":          "openai",
				"contextwindow":    "1000000",
				"reasoning_effort": "max",
				"vision":           "false",
			},
		}
	}
	return api.ConfigState{State: api.BootReady}
}

func (v *configToPickerView) UpdateConfig(agentID string, vals map[string]string) error {
	v.saved = vals
	return nil
}

// 启动时模型未配且已配置多 Agent：先填 /config -> 保存 -> 再弹启动 Agent 选择 -> 选定进入对话。
func TestFirstRunConfigToAgentPickerFlow(t *testing.T) {
	fv := &configToPickerView{}
	tu := NewTui(fv, WithUserID("uid-new"))
	tu.ta, _ = NewPrettyTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32

	pull := func() {
		t.Helper()
		frame, ok := tu.pullOnce(100)
		if !ok {
			t.Fatal("pullOnce failed")
		}
		m, _ := tu.applyFrame(frame)
		tu = m.(*TUI)
	}

	pull()
	if !tu.cfgPage.isVisible() || tu.cfgPage.dismissible {
		t.Fatal("must open config page first when core model fields are incomplete")
	}

	// 填写 apikey 并保存
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // baseurl
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // apikey
	for _, r := range "sk-real-key" {
		tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	_, cmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ := tu.Update(cmd())
	tu = m.(*TUI)
	if tu.cfgPage.isVisible() {
		t.Fatal("config page must close after save")
	}

	// 保存后进入启动 Agent 选择浮层，尚未建立会话目标
	pull()
	if tu.currentTarget().Valid() {
		t.Fatalf("must wait for user agent selection, got %+v", tu.currentTarget())
	}
	if !tu.agentList.isVisible() || tu.agentList.dismissible {
		t.Fatal("must show non-dismissible startup agent picker when configured agents exist")
	}

	// 选择 ops 并回车进入
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyDown})
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	tgt := tu.currentTarget()
	if !tgt.Valid() || tgt.AgentID != "ops" || tgt.UserID != "uid-new" {
		t.Fatalf("target after picking agent = %+v", tgt)
	}
	if !tu.submitInput("hello ops") {
		t.Fatal("submitInput failed after picking agent")
	}
	if fv.lastKey != tgt {
		t.Fatalf("submit addressed %+v, want %+v", fv.lastKey, tgt)
	}
}

type configToCreateView struct {
	fakeView
	saved   map[string]string
	created string
}

func (v *configToCreateView) Bootstrap() api.BootstrapState {
	if v.saved == nil {
		return api.BootstrapState{State: api.BootConfigNeeded, Agents: []api.AgentSummary{}}
	}
	if v.created == "" {
		return api.BootstrapState{State: api.BootReady, Agents: []api.AgentSummary{}}
	}
	return api.BootstrapState{
		State:  api.BootReady,
		Agents: []api.AgentSummary{{ID: "ops-bot", Name: "Ops Bot", Model: "default"}},
	}
}

func (v *configToCreateView) ConfigState(agentID string) api.ConfigState {
	if v.saved == nil {
		return api.ConfigState{
			State: api.BootConfigNeeded,
			Fields: map[string]string{
				"model":            "deepseek-reasoner",
				"baseurl":          "https://api.deepseek.com",
				"apikey":           "",
				"apitype":          "openai",
				"contextwindow":    "1000000",
				"reasoning_effort": "max",
				"vision":           "false",
			},
		}
	}
	return api.ConfigState{State: api.BootReady}
}

func (v *configToCreateView) UpdateConfig(agentID string, vals map[string]string) error {
	v.saved = vals
	return nil
}

func (v *configToCreateView) CreateAgent(name string) (string, error) {
	v.created = name
	return "ops-bot", nil
}

// 启动时模型未配且无 Agent：先填 /config -> 保存 -> 再弹空白画布创建 Agent -> 创建后进入对话。
func TestFirstRunConfigToCreateAgentFlow(t *testing.T) {
	fv := &configToCreateView{}
	tu := NewTui(fv, WithUserID("uid-zero"))
	tu.ta, _ = NewPrettyTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32

	pull := func() {
		t.Helper()
		frame, ok := tu.pullOnce(100)
		if !ok {
			t.Fatal("pullOnce failed")
		}
		m, _ := tu.applyFrame(frame)
		tu = m.(*TUI)
	}

	pull()
	if !tu.cfgPage.isVisible() || tu.cfgPage.dismissible {
		t.Fatal("must open config page first when core model fields are incomplete")
	}

	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})
	for _, r := range "sk-real-key" {
		tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	_, cmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ := tu.Update(cmd())
	tu = m.(*TUI)
	if tu.cfgPage.isVisible() {
		t.Fatal("config page must close after save")
	}

	pull()
	if tu.currentTarget().Valid() {
		t.Fatalf("must wait for agent creation, got %+v", tu.currentTarget())
	}
	if !tu.agentCreate.isVisible() {
		t.Fatal("must open agent creation modal when no agents exist")
	}

	for _, r := range "Ops Bot" {
		tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	_, createCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if createCmd == nil {
		t.Fatal("expected createAgentCmd on enter")
	}
	m, _ = tu.Update(createCmd())
	tu = m.(*TUI)
	if tu.agentCreate.isVisible() {
		t.Fatal("create modal must close after creation")
	}
	tgt := tu.currentTarget()
	if !tgt.Valid() || tgt.AgentID != "ops-bot" || tgt.UserID != "uid-zero" {
		t.Fatalf("target after creating agent = %+v", tgt)
	}
	if !tu.submitInput("hello created") {
		t.Fatal("submitInput failed after creating agent")
	}
	if fv.lastKey != tgt {
		t.Fatalf("submit addressed %+v, want %+v", fv.lastKey, tgt)
	}
}
