package tui

import (
	"maps"
	"strings"
	"testing"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestModelPageSevenFieldsPrefillToggleClearAndView(t *testing.T) {
	tu := NewTUI(&fakeView{})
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
	tu.modelPage.openEdit("default", prefill, false)
	if !tu.modelPage.isVisible() {
		t.Fatal("modelPage must be visible after openEdit")
	}
	if len(tu.modelPage.fields) != 7 {
		t.Fatalf("fields count = %d, want 7", len(tu.modelPage.fields))
	}

	got := tu.modelPage.values()
	for k, want := range prefill {
		if got[k] != want {
			t.Fatalf("values()[%q] = %q, want %q", k, got[k], want)
		}
	}

	// 切换 apitype (index 3) 与 vision (index 6)
	tu.modelPage.focus = 3
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight})
	tu.modelPage.focus = 6
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})

	// 清空 reasoning_effort (index 5)
	tu.modelPage.fields[5].input.SetValue("")

	after := tu.modelPage.values()
	if after["apitype"] != "openai" {
		t.Fatalf("toggled apitype = %q, want openai", after["apitype"])
	}
	if after["vision"] != "false" {
		t.Fatalf("toggled vision = %q, want false", after["vision"])
	}
	if after["reasoning_effort"] != "" {
		t.Fatalf("cleared reasoning_effort = %q, want empty string", after["reasoning_effort"])
	}

	view := ansi.Strip(tu.modelPage.View(tu.width, tu.height))
	for _, wantText := range []string{
		"Edit Model · default",
		modelPageHintEditClose,
		"Model", "Base URL", "API Key", "API Type", "Context Window", "Reasoning", "Vision",
		modelPageAdvancedHint,
	} {
		if !strings.Contains(view, wantText) {
			t.Fatalf("modelPage View missing %q:\n%s", wantText, view)
		}
	}

	// 所有浮层统一可取消：按 Esc 关闭表单而非退出程序
	_, cmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEscape})
	if cmd != nil {
		t.Fatal("Esc on modelPage must dismiss overlay without quitting")
	}
	if tu.modelPage.isVisible() {
		t.Fatal("Esc must close modelPage")
	}
}

func TestModelPageDismissibleOverlayMode(t *testing.T) {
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
	tu := NewTUI(fv)
	ta, _ := newMainTextArea(90, 1, 0)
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
	if !tu.modelPage.isVisible() || tu.modelPage.mode != modelPageModeEdit {
		t.Fatalf("e on preset must open edit modelPage, visible=%v mode=%v",
			tu.modelPage.isVisible(), tu.modelPage.mode)
	}
	if tu.modelList.isVisible() {
		t.Fatal("modelList must close when entering edit form")
	}

	pageView := ansi.Strip(tu.modelPage.View(tu.width, tu.height))
	if !strings.Contains(pageView, "Edit Model · default") || !strings.Contains(pageView, modelPageHintEdit) {
		t.Fatalf("edit modelPage View missing title/hint:\n%s", pageView)
	}
	if got := tu.modelPage.values(); got["model"] != "gpt-4o" || got["vision"] != "true" {
		t.Fatalf("edit prefill = %+v", got)
	}

	screen := ansi.Strip(tu.draw())
	if !strings.Contains(screen, "existing chat line") || !strings.Contains(screen, "Edit Model · default") {
		t.Fatalf("draw() must overlay edit page on main chat view:\n%s", screen)
	}

	// 从 /model 进入的表单按 Esc 退回 /model 浮层且不退出程序
	tu.modelPage.errText = "previous error"
	_, cmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEscape})
	if cmd != nil {
		t.Fatal("Esc in edit mode must not quit")
	}
	if tu.modelPage.isVisible() || tu.modelPage.errText != "" {
		t.Fatalf("Esc must dismiss modelPage and clear errText, visible=%v err=%q", tu.modelPage.isVisible(), tu.modelPage.errText)
	}
	if !tu.modelList.isVisible() {
		t.Fatal("Esc from edit form opened via /model must return to modelList")
	}
}

// 首次无模型引导弹出的 /model 表单必须扛住 pull 链的后续帧：bootPromptModel 是一次性指令，
// 不会每帧重置焦点与用户输入，且允许 Esc 取消后在主界面输入时再次拉起并保留草稿。
func TestFirstStartupModelPromptSurvivesPullFramesAndEscDismiss(t *testing.T) {
	fv := &fakeView{
		bootstrap:    &api.BootstrapState{Ready: true, HasModels: false, Agents: []api.AgentSummary{}},
		models:       []api.ModelPreset{},
		modelPresets: map[string]map[string]string{},
	}
	tu := NewTUI(fv)
	tu.ta, _ = newMainTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32

	frame, ok := tu.pullOnce(100)
	if !ok {
		t.Fatal("first pullOnce failed")
	}
	m, _ := tu.applyFrame(frame)
	tu = m.(*TUI)
	if !tu.modelPage.isVisible() || tu.modelPage.mode != modelPageModeAdd {
		t.Fatalf("fresh startup must open Add Model overlay, visible=%v mode=%v",
			tu.modelPage.isVisible(), tu.modelPage.mode)
	}
	if got := tu.modelPage.values()[api.ModelFieldPreset]; got != "default" {
		t.Fatalf("fresh Add Model must prefill preset=default, got %q", got)
	}

	// 用户切到 Model 字段 (index 1) 并输入
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})
	tu.keyMsgHandler(tea.KeyPressMsg{Code: 'X', Text: "X"})
	focusBefore := tu.modelPage.focus
	valueBefore := tu.modelPage.values()[api.ModelFieldModel]
	if focusBefore != 1 || valueBefore != "X" {
		t.Fatalf("setup: focus=%d model=%q, want focus 1 and model X", focusBefore, valueBefore)
	}

	// 后续 pull 帧不得重置焦点与已输入内容
	for i := 0; i < 3; i++ {
		next, ok := tu.pullOnce(100)
		if !ok {
			t.Fatalf("pullOnce %d failed", i)
		}
		m, _ := tu.applyFrame(next)
		tu = m.(*TUI)
		if got := tu.modelPage.focus; got != focusBefore {
			t.Fatalf("frame %d reset focus to %d, want %d", i, got, focusBefore)
		}
		if got := tu.modelPage.values()[api.ModelFieldModel]; got != valueBefore {
			t.Fatalf("frame %d reset model to %q, want %q", i, got, valueBefore)
		}
	}

	// 按 Esc 关闭表单不退出程序，并写入 no_model_configured 提示；用户发消息时保留草稿并重开表单
	_, cmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEscape})
	if cmd != nil || tu.modelPage.isVisible() {
		t.Fatalf("Esc on initial model prompt must dismiss without quitting, cmd=%v visible=%v", cmd, tu.modelPage.isVisible())
	}
	if ln := tu.localNotice.Load(); ln == nil || ln.Code != api.NoticeCodeNoModelConfigured {
		t.Fatalf("Esc without models must warn %q, got %+v", api.NoticeCodeNoModelConfigured, ln)
	}

	tu.ta.SetValue("hello draft")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !tu.modelPage.isVisible() {
		t.Fatal("submitting chat without models must reopen model setup overlay")
	}
	if got := tu.ta.Value(); got != "hello draft" {
		t.Fatalf("unconfigured submit must preserve user draft, got %q", got)
	}
}

// firstRunModelView 模拟首次无模型启动：SaveModelPreset 后 Gateway 自动落盘默认 main Agent。
type firstRunModelView struct {
	fakeView
	savedPreset string
	savedFields map[string]string
}

func (v *firstRunModelView) Bootstrap() api.BootstrapState {
	if v.savedFields == nil {
		return api.BootstrapState{Ready: true, HasModels: false, Agents: []api.AgentSummary{}}
	}
	return api.BootstrapState{
		Ready:     true,
		HasModels: true,
		Agents:    []api.AgentSummary{{ID: "main", Name: "HyperBot", Model: v.savedPreset}},
	}
}

func (v *firstRunModelView) Models(agentID string) []api.ModelPreset {
	if v.savedFields == nil {
		return nil
	}
	return []api.ModelPreset{{Preset: v.savedPreset, Model: v.savedFields[api.ModelFieldModel], Current: true}}
}

func (v *firstRunModelView) ModelPresetFields(preset string) (map[string]string, bool) {
	if v.savedFields != nil && preset == v.savedPreset {
		return maps.Clone(v.savedFields), true
	}
	return nil, false
}

func (v *firstRunModelView) SaveModelPreset(agentID, preset string, fields map[string]string, isNew bool) error {
	v.savedPreset = preset
	v.savedFields = maps.Clone(fields)
	return nil
}

// 首次启动完整走通：无模型弹 Add Model(default) -> 填字段保存 -> 自动建 main 并直进对话（无 0-Agent 命名弹窗）。
func TestFirstRunModelSaveEntersAutoMainDirectly(t *testing.T) {
	fv := &firstRunModelView{}
	var persisted []string
	tu := NewTUI(fv, WithUserID("uid-new"), WithOnAgentChange(func(id string) {
		persisted = append(persisted, id)
	}))
	tu.ta, _ = newMainTextArea(90, 1, 0)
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
	if !tu.modelPage.isVisible() || tu.modelPage.mode != modelPageModeAdd {
		t.Fatalf("first run must open Add Model overlay, visible=%v mode=%v", tu.modelPage.isVisible(), tu.modelPage.mode)
	}

	// 依次填写 Model (1), Base URL (2), API Key (3)
	typeText := func(s string) {
		for _, r := range s {
			tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})
	typeText("gpt-4o")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})
	typeText("https://aigw.example/v1")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})
	typeText("sk-real-key")

	// 后续帧不丢失输入
	pull()
	if got := tu.modelPage.values()[api.ModelFieldBaseURL]; got != "https://aigw.example/v1" {
		t.Fatalf("typed baseurl lost across frames: %q", got)
	}

	// 提交保存 -> modelSavedMsg 立即关页并自动切入 Gateway 创建的 main Agent
	_, cmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("enter must return the async saveModelPresetCmd")
	}
	m, _ := tu.Update(cmd())
	tu = m.(*TUI)
	if tu.modelPage.isVisible() || tu.agentCreate.isVisible() || tu.agentList.isVisible() {
		t.Fatalf("after first model save all modals must close, modelPage=%v create=%v list=%v",
			tu.modelPage.isVisible(), tu.agentCreate.isVisible(), tu.agentList.isVisible())
	}
	if fv.savedPreset != "default" || fv.savedFields[api.ModelFieldAPIKey] != "sk-real-key" {
		t.Fatalf("saved model = (%q, %+v)", fv.savedPreset, fv.savedFields)
	}

	tgt := tu.currentTarget()
	if !tgt.Valid() || tgt.AgentID != "main" || tgt.UserID != "uid-new" {
		t.Fatalf("target after first model save = %+v, want main/uid-new", tgt)
	}
	if len(persisted) != 1 || persisted[0] != "main" {
		t.Fatalf("onAgentChange calls = %v, want [main]", persisted)
	}
	if !tu.client.SubmitInput(tu.currentTarget(), "hello") {
		t.Fatal("SubmitInput after first run failed")
	}
	if fv.lastKey != tgt {
		t.Fatalf("submit addressed %+v, want %+v", fv.lastKey, tgt)
	}
}

// 磁盘上已有部分填写的 default 预设（如缺少 apikey）：首启直接复用 Edit Model · default 预填已有字段。
func TestFirstRunPartialPresetOpensEditOverlay(t *testing.T) {
	fv := &fakeView{
		bootstrap: &api.BootstrapState{Ready: true, HasModels: false, Agents: []api.AgentSummary{}},
		models: []api.ModelPreset{
			{Preset: "default", Model: "gpt-4o", APIType: "openai", ContextWindow: 128000},
		},
		modelPresets: map[string]map[string]string{
			"default": {
				api.ModelFieldModel:         "gpt-4o",
				api.ModelFieldBaseURL:       "https://api.openai.com/v1",
				api.ModelFieldAPIKey:        "",
				api.ModelFieldAPIType:       "openai",
				api.ModelFieldContextWindow: "128000",
				api.ModelFieldVision:        "true",
			},
		},
	}
	tu := NewTUI(fv, WithUserID("uid-partial"))
	tu.ta, _ = newMainTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32

	frame, ok := tu.pullOnce(100)
	if !ok {
		t.Fatal("pullOnce failed")
	}
	m, _ := tu.applyFrame(frame)
	tu = m.(*TUI)
	if !tu.modelPage.isVisible() || tu.modelPage.mode != modelPageModeEdit || tu.modelPage.preset != "default" {
		t.Fatalf("partial preset startup must open Edit Model · default, got visible=%v mode=%v preset=%q",
			tu.modelPage.isVisible(), tu.modelPage.mode, tu.modelPage.preset)
	}
	if got := tu.modelPage.values(); got[api.ModelFieldModel] != "gpt-4o" || got[api.ModelFieldAPIKey] != "" {
		t.Fatalf("partial edit prefill = %+v", got)
	}
}

func TestModelPageLongInputScrollAndShortTerminalViewport(t *testing.T) {
	tu := NewTUI(&fakeView{})
	tu.width, tu.height = 70, 30
	tu.modelPage.openAddWithPreset("default", false)
	// Focus Base URL (index 2) and enter a value much longer than valueW.
	tu.modelPage.moveFocus(1)
	tu.modelPage.moveFocus(1)
	longTail := "TAIL_VISIBLE_END"
	longURL := "https://very-long-proxy-endpoint.example.com/v1/projects/alpha/beta/" + longTail
	for _, r := range longURL {
		tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	view := tu.modelPage.View(tu.width, tu.height)
	plain := ansi.Strip(view)
	if !strings.Contains(plain, longTail) {
		t.Fatalf("focused long textinput must scroll to reveal tail %q:\n%s", longTail, plain)
	}
	for i, ln := range strings.Split(plain, "\n") {
		if strings.Contains(ln, modelPageAdvancedHint) {
			continue
		}
		if w := ansi.StringWidth(ln); w > tu.width {
			t.Fatalf("modelPage line %d overflows width %d (%d): %q", i, tu.width, w, ln)
		}
	}

	// Short terminal: moving focus to the last field ("Vision") must scroll it into view.
	tu.width, tu.height = 70, 10
	for tu.modelPage.focus < len(tu.modelPage.fields)-1 {
		tu.modelPage.moveFocus(1)
	}
	shortPlain := ansi.Strip(tu.modelPage.View(tu.width, tu.height))
	if !strings.Contains(shortPlain, "Vision") {
		t.Fatalf("short terminal viewport must keep focused Vision field visible:\n%s", shortPlain)
	}
}
