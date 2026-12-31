package tui

import (
	"errors"
	"strings"
	"testing"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestModelListAlignedColumnsAndNoCurrentTag(t *testing.T) {
	items := []api.ModelPreset{
		{Preset: "claude", Model: "claude-sonnet-4-6", APIType: "anthropic", ContextWindow: 200000, Vision: true},
		{Preset: "default", Model: "deepseek-reasoner", APIType: "openai", ContextWindow: 1000000, Vision: false, Current: true},
		{Preset: "gpt4o", Model: "gpt-4o", APIType: "openai", ContextWindow: 128000, Vision: true},
	}

	ml := newModelList()
	ml.open(items)
	if !ml.isVisible() {
		t.Fatal("modelList must be visible after open")
	}
	// 打开时默认光标落在 current 预设（index 1），但界面不渲染 "· current" 标记。
	if ml.index != 1 {
		t.Fatalf("initial index = %d, want 1 (current preset)", ml.index)
	}

	plain := ansi.Strip(ml.View(100, 24))
	if strings.Contains(plain, "current") {
		t.Fatalf("modelList must not display current tag:\n%s", plain)
	}
	if !strings.Contains(plain, modelAddLabel) {
		t.Fatalf("modelList missing %q:\n%s", modelAddLabel, plain)
	}

	// 验证每列起始显示列完全对齐（Model 列、API Type 列、Context 尾部 'k' 列）。
	var rowClaude, rowDefault, rowGPT string
	for _, ln := range strings.Split(plain, "\n") {
		switch {
		case strings.Contains(ln, "claude-sonnet-4-6"):
			rowClaude = ln
		case strings.Contains(ln, "deepseek-reasoner"):
			rowDefault = ln
		case strings.Contains(ln, "gpt-4o"):
			rowGPT = ln
		}
	}
	if rowClaude == "" || rowDefault == "" || rowGPT == "" {
		t.Fatalf("missing expected model rows in View:\n%s", plain)
	}
	colOf := func(line, substr string) int {
		idx := strings.Index(line, substr)
		if idx < 0 {
			t.Fatalf("%q not found in %q", substr, line)
		}
		return len([]rune(line[:idx]))
	}
	if colOf(rowClaude, "claude-sonnet-4-6") != colOf(rowDefault, "deepseek-reasoner") ||
		colOf(rowDefault, "deepseek-reasoner") != colOf(rowGPT, "gpt-4o") {
		t.Fatalf("model column misaligned:\n%s\n%s\n%s", rowClaude, rowDefault, rowGPT)
	}
	if colOf(rowClaude, "anthropic") != colOf(rowDefault, "openai") ||
		colOf(rowDefault, "openai") != colOf(rowGPT, "openai") {
		t.Fatalf("apitype column misaligned:\n%s\n%s\n%s", rowClaude, rowDefault, rowGPT)
	}
	// Context 右对齐：'k' 落在同一列
	kCol := func(line, val string) int {
		return colOf(line, val) + len([]rune(val)) - 1
	}
	if kCol(rowClaude, "200k") != kCol(rowDefault, "1000k") || kCol(rowDefault, "1000k") != kCol(rowGPT, "128k") {
		t.Fatalf("context column right-alignment broken:\n%s\n%s\n%s", rowClaude, rowDefault, rowGPT)
	}

	// 窄终端优雅降级：不 panic 且仍保留预设名与 "+ Add model"
	narrow := ansi.Strip(ml.View(36, 16))
	if !strings.Contains(narrow, "default") || !strings.Contains(narrow, modelAddLabel) {
		t.Fatalf("narrow modelList View degraded improperly:\n%s", narrow)
	}
}

func TestModelListSwitchAddAndEditFlows(t *testing.T) {
	fv := &fakeView{
		models: []api.ModelPreset{
			{Preset: "claude", Model: "claude-sonnet-4-6", APIType: "anthropic", ContextWindow: 200000, Vision: true},
			{Preset: "default", Model: "deepseek-reasoner", APIType: "openai", ContextWindow: 1000000, Vision: false, Current: true},
		},
		modelPresets: map[string]map[string]string{
			"claude": {
				"model":            "claude-sonnet-4-6",
				"baseurl":          "https://api.anthropic.com",
				"apikey":           "sk-ant",
				"apitype":          "anthropic",
				"contextwindow":    "200000",
				"reasoning_effort": "high",
				"vision":           "true",
			},
		},
	}
	tu := NewTUI(fv, WithUserID("uid-test"))
	tu.ta, _ = newMainTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-1"})

	// 1. 打开 /model -> 光标在 default(1) -> Up 到 claude(0) -> Enter 切换
	tu.openModelPicker()
	if tu.modelList.index != 1 {
		t.Fatalf("initial modelList index = %d, want 1", tu.modelList.index)
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyUp})
	_, cmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Enter on model preset must return switchModelCmd")
	}
	m, _ := tu.Update(cmd())
	tu = m.(*TUI)
	if tu.modelList.isVisible() {
		t.Fatal("modelList must close after successful switch")
	}
	if len(fv.switchModelCalls) != 1 || fv.switchModelCalls[0] != [2]string{"main", "claude"} {
		t.Fatalf("switchModelCalls = %+v, want [[main claude]]", fv.switchModelCalls)
	}

	// 2. 打开 /model -> Down 移到 "+ Add model"(index 2) -> Enter 进入 8 字段 Add 表单 -> 填字段提交
	tu.openModelPicker()
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyDown})
	if !tu.modelList.isAddSelected() {
		t.Fatalf("Down from last preset must select + Add model, index=%d", tu.modelList.index)
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !tu.modelPage.isVisible() || tu.modelPage.mode != modelPageModeAdd || len(tu.modelPage.fields) != 8 {
		t.Fatalf("Add model must open 8-field add modelPage, visible=%v mode=%v fields=%d",
			tu.modelPage.isVisible(), tu.modelPage.mode, len(tu.modelPage.fields))
	}
	addView := ansi.Strip(tu.modelPage.View(tu.width, tu.height))
	if !strings.Contains(addView, modelPageTitleAdd) || !strings.Contains(addView, "Preset") || !strings.Contains(addView, modelPageHintAdd) {
		t.Fatalf("Add model View missing title/Preset/hint:\n%s", addView)
	}
	// 填写 Preset/Model/BaseURL/APIKey 并提交
	typeStr := func(s string) {
		for _, r := range s {
			tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	typeStr("gpt4o")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})
	typeStr("gpt-4o")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})
	typeStr("https://api.openai.com/v1")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})
	typeStr("sk-oai")

	genBefore := tu.bannerGen.Load()
	_, saveCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if saveCmd == nil {
		t.Fatal("Enter in add mode must return saveModelPresetCmd")
	}
	m, _ = tu.Update(saveCmd())
	tu = m.(*TUI)
	if tu.modelPage.isVisible() {
		t.Fatal("modelPage must close after successful add")
	}
	if len(fv.saveModelCalls) != 1 || !fv.saveModelCalls[0].isNew || fv.saveModelCalls[0].preset != "gpt4o" || fv.saveModelCalls[0].fields["model"] != "gpt-4o" {
		t.Fatalf("saveModelCalls after add = %+v", fv.saveModelCalls)
	}
	if tu.bannerGen.Load() != genBefore+1 {
		t.Fatal("modelSavedMsg must bump bannerGen")
	}

	// 3. 打开 /model -> Up 到 claude -> 按 e 编辑 -> 模拟保存失败错误展示在表单内，随后成功保存
	tu.openModelPicker()
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyUp})
	tu.keyMsgHandler(tea.KeyPressMsg{Code: 'e', Text: "e"})
	if !tu.modelPage.isVisible() || tu.modelPage.mode != modelPageModeEdit || tu.modelPage.preset != "claude" || len(tu.modelPage.fields) != 7 {
		t.Fatalf("e on claude must open 7-field edit modelPage, visible=%v mode=%v preset=%q fields=%d",
			tu.modelPage.isVisible(), tu.modelPage.mode, tu.modelPage.preset, len(tu.modelPage.fields))
	}
	fv.saveModelErr = errors.New("agent is running")
	_, editFailCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ = tu.Update(editFailCmd())
	tu = m.(*TUI)
	if !tu.modelPage.isVisible() || !strings.Contains(tu.modelPage.errText, "agent is running") {
		t.Fatalf("failed edit must stay open with error, visible=%v err=%q", tu.modelPage.isVisible(), tu.modelPage.errText)
	}

	fv.saveModelErr = nil
	_, editOKCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ = tu.Update(editOKCmd())
	tu = m.(*TUI)
	if tu.modelPage.isVisible() {
		t.Fatal("successful edit must close modelPage")
	}
	lastSave := fv.saveModelCalls[len(fv.saveModelCalls)-1]
	if lastSave.isNew || lastSave.preset != "claude" || lastSave.fields["model"] != "claude-sonnet-4-6" {
		t.Fatalf("last saveModelCall = %+v", lastSave)
	}
}

func TestPasteMsgBlockedOnNonInputModalsAndBusyConfig(t *testing.T) {
	fv := &fakeView{}
	tu := NewTUI(fv, WithUserID("uid-test"))
	tu.ta, _ = newMainTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-1"})

	paste := tea.PasteMsg{Content: "leaked"}

	// modelList / agentList / resume 可见时粘贴不得漏入后台主输入框
	tu.modelList.visible = true
	tu.Update(paste)
	if got := tu.ta.Value(); got != "" {
		t.Fatalf("PasteMsg leaked into ta with modelList visible: %q", got)
	}
	tu.modelList.visible = false

	tu.agentList.setVisible(true)
	tu.Update(paste)
	if got := tu.ta.Value(); got != "" {
		t.Fatalf("PasteMsg leaked into ta with agentList visible: %q", got)
	}
	tu.agentList.setVisible(false)

	tu.resume.visible = true
	tu.Update(paste)
	if got := tu.ta.Value(); got != "" {
		t.Fatalf("PasteMsg leaked into ta with resume visible: %q", got)
	}
	tu.resume.visible = false

	// modelPage 处于 busy 提交态时粘贴不得覆盖字段值
	tu.modelPage.openEdit("default", map[string]string{api.ModelFieldModel: "orig-model"}, false)
	tu.modelPage.busy = true
	tu.Update(paste)
	if got := tu.modelPage.values()[api.ModelFieldModel]; got != "orig-model" {
		t.Fatalf("PasteMsg mutated busy modelPage field: got %q, want orig-model", got)
	}
}

func TestModelListDeleteAndAgentTwoStepDelete(t *testing.T) {
	fv := &fakeView{
		models: []api.ModelPreset{
			{Preset: "default", Model: "deepseek-reasoner", APIType: "openai", Current: true},
			{Preset: "unused", Model: "gpt-4o", APIType: "openai"},
		},
		bootstrap: &api.BootstrapState{
			Ready:     true,
			HasModels: true,
			Agents: []api.AgentSummary{
				{ID: "main", Name: "Main", Model: "default"},
				{ID: "ops", Name: "Ops", Model: "default"},
			},
		},
	}
	tu := NewTUI(fv, WithUserID("uid-test"))
	tu.ta, _ = newMainTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-1"})

	// 1. /model 删除失败保持浮层并显示错误；删除成功刷新列表并保持浮层打开。
	tu.openModelPicker()
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyDown}) // unused
	fv.deleteModelErr = errors.New("preset still in use")
	_, cmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: 'd', Text: "d"})
	if cmd == nil {
		t.Fatal("d on model preset must return deleteModelPresetCmd")
	}
	m, _ := tu.Update(cmd())
	tu = m.(*TUI)
	if !tu.modelList.isVisible() || !strings.Contains(tu.modelList.errText, "still in use") {
		t.Fatalf("failed model delete must keep picker open with error: visible=%v err=%q", tu.modelList.isVisible(), tu.modelList.errText)
	}
	fv.deleteModelErr = nil
	fv.models = []api.ModelPreset{{Preset: "default", Model: "deepseek-reasoner", APIType: "openai", Current: true}}
	_, cmd = tu.keyMsgHandler(tea.KeyPressMsg{Code: 'd', Text: "d"})
	m, _ = tu.Update(cmd())
	tu = m.(*TUI)
	if !tu.modelList.isVisible() || len(tu.modelList.items) != 1 || tu.modelList.errText != "" {
		t.Fatalf("successful model delete must refresh items and stay open: items=%+v err=%q", tu.modelList.items, tu.modelList.errText)
	}
	if len(fv.deleteModelCalls) != 2 || fv.deleteModelCalls[0] != "unused" {
		t.Fatalf("deleteModelCalls = %+v", fv.deleteModelCalls)
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEsc})

	// 2. /agent 双击 d 确认；按其它键取消确认；删除当前活动 Agent 后切到剩余 Agent 并保留 agent_deleted 通知。
	tu.openAgentPicker()
	_, cmd = tu.keyMsgHandler(tea.KeyPressMsg{Code: 'd', Text: "d"})
	if cmd != nil || tu.agentList.confirmDeleteID != "main" {
		t.Fatalf("first d must arm confirmation without deleting: cmd=%v confirm=%q", cmd, tu.agentList.confirmDeleteID)
	}
	confirmPlain := ansi.Strip(tu.agentList.View(100, 32))
	if !strings.Contains(confirmPlain, "Press d again to delete agent \"main\"") {
		t.Fatalf("missing confirm banner in agent picker view:\n%s", confirmPlain)
	}
	// 移动方向键取消确认
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyDown})
	if tu.agentList.confirmDeleteID != "" {
		t.Fatalf("non-d key must cancel confirmDeleteID, got %q", tu.agentList.confirmDeleteID)
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyUp}) // back to main

	// 第一次 d + 失败模拟
	fv.deleteAgentErr = errors.New("active IM route references agent")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: 'd', Text: "d"})
	_, cmd = tu.keyMsgHandler(tea.KeyPressMsg{Code: 'd', Text: "d"})
	if cmd == nil {
		t.Fatal("second d must return deleteAgentCmd")
	}
	m, _ = tu.Update(cmd())
	tu = m.(*TUI)
	if !tu.agentList.isVisible() || !strings.Contains(tu.agentList.errText, "active IM route") {
		t.Fatalf("failed agent delete must show error: visible=%v err=%q", tu.agentList.isVisible(), tu.agentList.errText)
	}

	// 再次双击 d 删除当前活动 Agent "main"
	fv.deleteAgentErr = nil
	fv.bootstrap = &api.BootstrapState{
		Ready:     true,
		HasModels: true,
		Agents:    []api.AgentSummary{{ID: "ops", Name: "Ops", Model: "default"}},
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: 'd', Text: "d"})
	_, cmd = tu.keyMsgHandler(tea.KeyPressMsg{Code: 'd', Text: "d"})
	m, _ = tu.Update(cmd())
	tu = m.(*TUI)
	if got := tu.currentTarget().AgentID; got != "ops" {
		t.Fatalf("deleting active agent must switch to ops, got %q", got)
	}
	if n := tu.localNotice.Load(); n == nil || n.Code != api.NoticeCodeAgentDeleted || n.Params[api.NoticeParamAgentID] != "main" {
		t.Fatalf("localNotice after deleting active agent = %+v, want agent_deleted(main)", n)
	}
	if len(tu.agentList.items) != 1 || tu.agentList.items[0].ID != "ops" {
		t.Fatalf("agentList items after delete = %+v", tu.agentList.items)
	}

	// 3. 验证新增 noticeText 文案
	if got := noticeText(api.NoticeCodeBusyAgent, map[string]string{"agents": "ops"}); !strings.Contains(got, "/agent") || !strings.Contains(got, "ops") {
		t.Fatalf("busy_agent notice = %q", got)
	}
	if got := noticeText(api.NoticeCodeModelDeleted, map[string]string{"preset": "unused"}); got != "deleted model unused" {
		t.Fatalf("model_deleted notice = %q", got)
	}
	if got := noticeText(api.NoticeCodeAgentDeleted, map[string]string{api.NoticeParamAgentID: "ops"}); got != "deleted agent ops" {
		t.Fatalf("agent_deleted notice = %q", got)
	}
}
