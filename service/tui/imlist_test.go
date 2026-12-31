package tui

import (
	"errors"
	"strings"
	"testing"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestDispatchSlashIMAndPopupCompletion(t *testing.T) {
	tt, e := newSlashTestTUI()

	tt.ta.SetValue("/im")
	tt.refilterSlashItems()
	if !tt.slashPopup.isVisible() {
		t.Fatal("/im should keep slash popup visible")
	}
	if sel, ok := tt.slashPopup.selectedCmd(); !ok || sel != "/im" {
		t.Fatalf("selected=%q ok=%v, want /im", sel, ok)
	}

	// 裸 /im 打开渠道池选择浮层
	res := tt.dispatchSlash("/im")
	if !res.handled || res.keepInput || res.cmd != nil {
		t.Fatalf("/im dispatch = %+v, want handled=true keepInput=false cmd=nil", res)
	}
	if !tt.imList.isVisible() || tt.imList.agentID != "main" {
		t.Fatalf("/im must open imList for main, visible=%v agent=%q", tt.imList.isVisible(), tt.imList.agentID)
	}
	tt.imList.visible = false

	// /im qq-main 直接异步触发 BindIMChannel
	res = tt.dispatchSlash("/im qq-main")
	if !res.handled || res.keepInput || res.cmd == nil {
		t.Fatalf("/im qq-main dispatch = %+v, want handled=true non-nil cmd", res)
	}
	res.cmd()
	if len(e.bindIMCalls) != 1 || e.bindIMCalls[0] != [2]string{"main", "qq-main"} {
		t.Fatalf("bindIMCalls = %+v, want [[main qq-main]]", e.bindIMCalls)
	}
}

func TestIMListPoolCRUDFlows(t *testing.T) {
	fv := &fakeView{}
	tu := NewTUI(fv, WithUserID("uid-test"))
	tu.ta, _ = newMainTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-1"})

	// 1. 空渠道池：光标直接落在 + Add channel，不显示 Unbind；Enter 打开 6 字段新增表单（Name + IM Type + 4 QQ 字段）。
	tu.openIMPicker()
	plainEmpty := ansi.Strip(tu.imList.View(tu.width, tu.height))
	if !strings.Contains(plainEmpty, imAddLabel) || strings.Contains(plainEmpty, imUnbindLabel) {
		t.Fatalf("unexpected empty imList View:\n%s", plainEmpty)
	}
	if !tu.imList.isAddSelected() {
		t.Fatalf("empty pool must select + Add channel, index=%d", tu.imList.index)
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !tu.imPage.isVisible() || !tu.imPage.isNew || !tu.imPage.returnToList || len(tu.imPage.fields) != 6 {
		t.Fatalf("Add channel must open 6-field form, visible=%v isNew=%v return=%v fields=%d",
			tu.imPage.isVisible(), tu.imPage.isNew, tu.imPage.returnToList, len(tu.imPage.fields))
	}
	if tu.imPage.fields[0].key != api.IMFieldName || tu.imPage.fields[1].key != api.IMFieldType {
		t.Fatalf("expected Name then IM Type at top of add form, got %q, %q", tu.imPage.fields[0].key, tu.imPage.fields[1].key)
	}

	typeStr := func(s string) {
		for _, r := range s {
			tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	// 填写显式 Name + AppID + AppSecret + AllowUsers（模拟失败后保留错误再成功）
	typeStr("qq-main")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> IM Type
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> App ID
	typeStr("102000001")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> App Secret
	typeStr("${QQBOT_APP_SECRET}")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> Allow Users
	typeStr("u1, u2")

	fv.saveIMErr = errors.New("app_id conflict")
	_, failCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ := tu.Update(failCmd())
	tu = m.(*TUI)
	if !tu.imPage.isVisible() || !strings.Contains(tu.imPage.errText, "app_id conflict") {
		t.Fatalf("failed add must keep error, visible=%v err=%q", tu.imPage.isVisible(), tu.imPage.errText)
	}

	fv.saveIMErr = nil
	_, addCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ = tu.Update(addCmd())
	tu = m.(*TUI)
	if tu.imPage.isVisible() {
		t.Fatal("imPage must close after successful add")
	}
	lastSave := fv.saveIMCalls[len(fv.saveIMCalls)-1]
	if !lastSave.isNew || lastSave.agentID != "main" || lastSave.name != "qq-main" ||
		lastSave.fields[api.IMFieldType] != api.IMPlatformQQ ||
		lastSave.fields[api.IMFieldAppID] != "102000001" ||
		lastSave.fields[api.IMFieldAllowUsers] != "u1, u2" {
		t.Fatalf("unexpected add call = %+v", lastSave)
	}

	// 2. 多渠道池：默认选中 current，显示列对齐与 -> owner；支持 e 编辑 + Esc 返回、Enter 切换绑定、d 删除、Unbind 解绑。
	fv.imChannels = []api.IMChannelSummary{
		{Name: "qq-ops", Type: "qq", Enabled: true, Account: "102000002", AllowUsersCount: 1, BoundAgent: "ops"},
		{Name: "qq-main", Type: "qq", Enabled: true, Account: "102000001", AllowUsersCount: 2, BoundAgent: "main", Current: true},
	}
	fv.imFields = map[string]map[string]string{
		"qq-main": {
			api.IMFieldType:       "qq",
			api.IMFieldEnabled:    "true",
			api.IMFieldAppID:      "102000001",
			api.IMFieldAppSecret:  "${QQBOT_APP_SECRET}",
			api.IMFieldAllowUsers: "u1, u2",
		},
	}
	tu.openIMPicker()
	if tu.imList.index != 1 {
		t.Fatalf("initial imList index = %d, want 1 (current)", tu.imList.index)
	}
	plainPool := ansi.Strip(tu.imList.View(tu.width, tu.height))
	for _, want := range []string{"qq-ops", "qq-main", "102000001", "enabled", "allow: 2", "-> ops", "-> main", imAddLabel, imUnbindLabel} {
		if !strings.Contains(plainPool, want) {
			t.Fatalf("pool imList View missing %q:\n%s", want, plainPool)
		}
	}

	// e 打开 5 字段编辑表单（IM Type + 4 QQ 字段），默认聚焦 App ID
	tu.keyMsgHandler(tea.KeyPressMsg{Code: 'e', Text: "e"})
	if !tu.imPage.isVisible() || tu.imPage.isNew || tu.imPage.channelName != "qq-main" || len(tu.imPage.fields) != 5 || tu.imPage.focus != 1 {
		t.Fatalf("edit imPage unexpected state: visible=%v isNew=%v name=%q fields=%d focus=%d",
			tu.imPage.isVisible(), tu.imPage.isNew, tu.imPage.channelName, len(tu.imPage.fields), tu.imPage.focus)
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEscape})
	if tu.imPage.isVisible() || !tu.imList.isVisible() {
		t.Fatal("Esc from edit imPage must return to imList")
	}

	// d 删除被占用渠道失败时留在列表并显示错误
	fv.deleteIMErr = errors.New("unbind it first")
	_, delFailCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: 'd', Text: "d"})
	m, _ = tu.Update(delFailCmd())
	tu = m.(*TUI)
	if !tu.imList.isVisible() || !strings.Contains(tu.imList.errText, "unbind it first") {
		t.Fatalf("failed delete must stay open with error, visible=%v err=%q", tu.imList.isVisible(), tu.imList.errText)
	}

	// d 删除成功时保持列表打开并刷新剩余渠道（不关闭弹窗）
	fv.deleteIMErr = nil
	savedChannels := fv.imChannels
	fv.imChannels = fv.imChannels[:1]
	_, delOKCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: 'd', Text: "d"})
	m, _ = tu.Update(delOKCmd())
	tu = m.(*TUI)
	if !tu.imList.isVisible() || tu.imList.errText != "" || len(tu.imList.items) != 1 {
		t.Fatalf("successful delete must keep imList open and refresh items: visible=%v err=%q items=%+v",
			tu.imList.isVisible(), tu.imList.errText, tu.imList.items)
	}
	fv.imChannels = savedChannels
	tu.openIMPicker()

	// Up 到 qq-ops -> Enter 触发 BindIMChannel
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyUp})
	_, bindCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ = tu.Update(bindCmd())
	tu = m.(*TUI)
	if len(fv.bindIMCalls) != 1 || fv.bindIMCalls[0] != [2]string{"main", "qq-ops"} {
		t.Fatalf("bindIMCalls = %+v", fv.bindIMCalls)
	}

	// 打开列表 -> Down 到 + Add channel -> Down 到 × Unbind IM channel -> Enter 解绑
	tu.openIMPicker()
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyDown}) // -> + Add channel
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyDown}) // -> × Unbind IM channel
	if !tu.imList.isUnbindSelected() {
		t.Fatalf("expected unbind selected, index=%d", tu.imList.index)
	}
	_, unbindCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ = tu.Update(unbindCmd())
	tu = m.(*TUI)
	if len(fv.unbindIMCalls) != 1 || fv.unbindIMCalls[0] != "main" {
		t.Fatalf("unbindIMCalls = %+v", fv.unbindIMCalls)
	}

	// 窄终端渲染不崩溃且保留 name / type / add / unbind
	tu.openIMPicker()
	narrow := ansi.Strip(tu.imList.View(34, 16))
	for _, want := range []string{"qq-main", "qq", imAddLabel, imUnbindLabel} {
		if !strings.Contains(narrow, want) {
			t.Fatalf("narrow imList View missing %q:\n%s", want, narrow)
		}
	}
	assertNoWideLine(t, narrow, 34)
}

func TestIMPageDynamicTypeSwitchPreservesDraft(t *testing.T) {
	fv := &fakeView{}
	tu := NewTUI(fv, WithUserID("uid-test"))
	tu.ta, _ = newMainTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32

	types := []api.IMTypeSpec{
		defaultTestQQIMTypeSpec(),
		defaultTestTelegramIMTypeSpec(),
	}
	tu.imPage.openAdd("main", types, false)

	typeStr := func(s string) {
		for _, r := range s {
			tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	typeStr("my-bot")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> IM Type
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> App ID
	typeStr("102000001")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> App Secret
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> Allow Users
	typeStr("u1, u2")

	// 回到 IM Type，按 Right 切换到内置 telegram
	tu.imPage.focus = tu.imPage.typeFieldIndex()
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight})
	if tu.imPage.currentType != api.IMPlatformTelegram || len(tu.imPage.fields) != 6 {
		t.Fatalf("after switching to telegram: type=%q fields=%d", tu.imPage.currentType, len(tu.imPage.fields))
	}
	if tu.imPage.fields[2].key != api.IMFieldBotToken || tu.imPage.fields[3].key != api.IMFieldProxy {
		t.Fatalf("telegram fields[2..3] = (%q, %q), want (bot_token, proxy)", tu.imPage.fields[2].key, tu.imPage.fields[3].key)
	}
	if fields := tu.imPage.values(); fields[api.IMFieldName] != "my-bot" || fields[api.IMFieldAllowUsers] != "u1, u2" {
		t.Fatalf("shared draft lost after type switch: %+v", fields)
	}
	if tu.imPage.focus != tu.imPage.typeFieldIndex() {
		t.Fatalf("focus must stay on IM Type after switch, got %d", tu.imPage.focus)
	}

	// 切回 qq，之前的 App ID 仍在草稿中恢复
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyLeft})
	if tu.imPage.currentType != api.IMPlatformQQ || tu.imPage.values()[api.IMFieldAppID] != "102000001" {
		t.Fatalf("QQ draft lost after switching back: type=%q fields=%+v", tu.imPage.currentType, tu.imPage.values())
	}
}

func TestIMPageDingTalkAddEditAndNarrowRender(t *testing.T) {
	fv := &fakeView{
		imTypes: []api.IMTypeSpec{
			defaultTestQQIMTypeSpec(),
			defaultTestTelegramIMTypeSpec(),
			defaultTestDingTalkIMTypeSpec(),
		},
	}
	tu := NewTUI(fv, WithUserID("uid-test"))
	tu.ta, _ = newMainTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-1"})

	// 1. 新增表单：qq -> telegram -> dingtalk，验证字段标签、草稿保留与保存。
	tu.imPage.openAdd("main", fv.IMTypes(), true)
	typeStr := func(s string) {
		for _, r := range s {
			tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	typeStr("dt-main")
	tu.imPage.focus = tu.imPage.typeFieldIndex()
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight}) // -> telegram
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight}) // -> dingtalk
	if tu.imPage.currentType != api.IMPlatformDingTalk || len(tu.imPage.fields) != 7 {
		t.Fatalf("dingtalk type=%q fields=%d, want dingtalk/7", tu.imPage.currentType, len(tu.imPage.fields))
	}
	rendered := ansi.Strip(tu.imPage.View(tu.width, tu.height))
	for _, want := range []string{"Client ID", "Client Secret", "Robot Code", "Allow Users", "Enabled"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("dingtalk imPage View missing %q:\n%s", want, rendered)
		}
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> client_id
	typeStr("ding-app-1")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> client_secret
	typeStr("${DINGTALK_CLIENT_SECRET}")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> robot_code
	typeStr("robot-custom")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> allow_users
	typeStr("staff1, staff2")

	// 来回切换类型后草稿仍在。
	tu.imPage.focus = tu.imPage.typeFieldIndex()
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyLeft})
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight})
	if fields := tu.imPage.values(); fields[api.IMFieldClientID] != "ding-app-1" || fields[api.IMFieldRobotCode] != "robot-custom" {
		t.Fatalf("dingtalk draft lost after switch: %+v", fields)
	}

	_, submitCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if submitCmd == nil {
		t.Fatal("expected submit command for dingtalk")
	}
	m, _ := tu.Update(submitCmd())
	tu = m.(*TUI)
	if len(fv.saveIMCalls) != 1 {
		t.Fatalf("saveIMCalls len = %d, want 1", len(fv.saveIMCalls))
	}
	saved := fv.saveIMCalls[0]
	if !saved.isNew || saved.name != "dt-main" || saved.fields[api.IMFieldType] != api.IMPlatformDingTalk ||
		saved.fields[api.IMFieldClientID] != "ding-app-1" || saved.fields[api.IMFieldClientSecret] != "${DINGTALK_CLIENT_SECRET}" ||
		saved.fields[api.IMFieldRobotCode] != "robot-custom" || saved.fields[api.IMFieldAllowUsers] != "staff1, staff2" {
		t.Fatalf("unexpected dingtalk save call: %+v", saved)
	}

	// 2. /im 列表编辑已有钉钉渠道 & 窄终端渲染（34 列）。
	fv.imChannels = []api.IMChannelSummary{
		{Name: "dt-main", Type: api.IMPlatformDingTalk, Enabled: true, Account: "ding-app-1", AllowUsersCount: 2, BoundAgent: "main", Current: true},
	}
	fv.imFields = map[string]map[string]string{
		"dt-main": {
			api.IMFieldType:         api.IMPlatformDingTalk,
			api.IMFieldEnabled:      "true",
			api.IMFieldClientID:     "ding-app-1",
			api.IMFieldClientSecret: "${DINGTALK_CLIENT_SECRET}",
			api.IMFieldRobotCode:    "robot-custom",
			api.IMFieldAllowUsers:   "staff1, staff2",
		},
	}
	tu.openIMPicker()
	normal := ansi.Strip(tu.imList.View(tu.width, tu.height))
	for _, want := range []string{"dt-main", "dingtalk", "ding-app-1", "allow: 2", "-> main"} {
		if !strings.Contains(normal, want) {
			t.Fatalf("normal imList View missing %q:\n%s", want, normal)
		}
	}
	narrow := ansi.Strip(tu.imList.View(34, 16))
	for _, want := range []string{"dt-main", "dingt…"} {
		if !strings.Contains(narrow, want) {
			t.Fatalf("narrow imList View missing %q:\n%s", want, narrow)
		}
	}
	assertNoWideLine(t, narrow, 34)
	tu.keyMsgHandler(tea.KeyPressMsg{Code: 'e', Text: "e"})
	if !tu.imPage.isVisible() || tu.imPage.isNew || tu.imPage.currentType != api.IMPlatformDingTalk || len(tu.imPage.fields) != 6 {
		t.Fatalf("edit dingtalk imPage unexpected state: visible=%v isNew=%v type=%q fields=%d",
			tu.imPage.isVisible(), tu.imPage.isNew, tu.imPage.currentType, len(tu.imPage.fields))
	}
}

func TestIMPageThirdPlatformSchemaDriven(t *testing.T) {
	fv := &fakeView{}
	tu := NewTUI(fv, WithUserID("uid-test"))
	tu.ta, _ = newMainTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32

	feishuSpec := api.IMTypeSpec{
		Type:          "feishu",
		DisplayName:   "Feishu",
		SenderIDLabel: "open_id",
		Fields: []api.IMFieldSpec{
			{Key: "app_id", Label: "App ID", Placeholder: "cli_xxxx", Required: true},
			{Key: "app_secret", Label: "App Secret", Placeholder: "${FEISHU_SECRET}", Required: true, Secret: true},
			{Key: "corp_tags", Label: "Corp Tags", Placeholder: "tag1, tag2", AppendPaste: true},
			{Key: api.IMFieldAllowUsers, Label: "Allow Users", Placeholder: "ou_1, ou_2", Default: "*", AppendPaste: true},
			{Key: api.IMFieldEnabled, Label: "Enabled", Choices: []string{"true", "false"}, Default: "true"},
		},
	}
	types := []api.IMTypeSpec{defaultTestQQIMTypeSpec(), feishuSpec}
	tu.imPage.openAdd("main", types, false)

	typeStr := func(s string) {
		for _, r := range s {
			tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	typeStr("fs-main")
	tu.imPage.focus = tu.imPage.typeFieldIndex()
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight}) // -> feishu
	if tu.imPage.currentType != "feishu" || len(tu.imPage.fields) != 7 {
		t.Fatalf("feishu type=%q fields=%d, want feishu/7", tu.imPage.currentType, len(tu.imPage.fields))
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> app_id
	typeStr("cli-app-1")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> app_secret
	typeStr("${FEISHU_SECRET}")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab}) // -> corp_tags (appendPaste)
	typeStr("ops, ")
	tu.Update(tea.PasteMsg{Content: "eng"})
	if got := tu.imPage.values()["corp_tags"]; got != "ops, eng" {
		t.Fatalf("corp_tags append paste = %q, want %q", got, "ops, eng")
	}

	// 切回 qq 再切回 feishu，草稿必须完整保留
	tu.imPage.focus = tu.imPage.typeFieldIndex()
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyLeft})
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight})
	if fields := tu.imPage.values(); fields["app_id"] != "cli-app-1" || fields["corp_tags"] != "ops, eng" {
		t.Fatalf("feishu draft lost after round-trip switch: %+v", fields)
	}

	// 提交新增
	_, submitCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if submitCmd == nil {
		t.Fatal("expected submit command for feishu")
	}
	m, _ := tu.Update(submitCmd())
	tu = m.(*TUI)
	if len(fv.saveIMCalls) != 1 {
		t.Fatalf("saveIMCalls len = %d, want 1", len(fv.saveIMCalls))
	}
	saved := fv.saveIMCalls[0]
	if !saved.isNew || saved.name != "fs-main" || saved.fields[api.IMFieldType] != "feishu" ||
		saved.fields["app_id"] != "cli-app-1" || saved.fields["app_secret"] != "${FEISHU_SECRET}" ||
		saved.fields["corp_tags"] != "ops, eng" || saved.fields[api.IMFieldEnabled] != "true" {
		t.Fatalf("unexpected feishu save call: %+v", saved)
	}
}

func TestIMModalPasteAndNotices(t *testing.T) {
	fv := &fakeView{}
	tu := NewTUI(fv, WithUserID("uid-test"))
	tu.ta, _ = newMainTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-1"})

	// imList 可见时粘贴不得漏入主输入框
	tu.imList.visible = true
	tu.Update(tea.PasteMsg{Content: "leaked"})
	if got := tu.ta.Value(); got != "" {
		t.Fatalf("PasteMsg leaked into ta with imList visible: %q", got)
	}
	tu.imList.visible = false

	// imPage: AppID 粘贴覆盖；AllowUsers 粘贴追加；busy 忽略粘贴。
	tu.imPage.openEdit("main", "qq-main", []api.IMTypeSpec{defaultTestQQIMTypeSpec()}, map[string]string{
		api.IMFieldType:       "qq",
		api.IMFieldAppID:      "old-id",
		api.IMFieldAppSecret:  "old-sec",
		api.IMFieldAllowUsers: "u1, ",
		api.IMFieldEnabled:    "true",
	}, false)
	tu.Update(tea.PasteMsg{Content: "new-id"})
	if got := tu.imPage.values()[api.IMFieldAppID]; got != "new-id" {
		t.Fatalf("AppID paste should replace value, got %q", got)
	}
	tu.imPage.moveFocus(2) // -> Allow Users
	tu.Update(tea.PasteMsg{Content: "u2"})
	if got := tu.imPage.values()[api.IMFieldAllowUsers]; got != "u1, u2" {
		t.Fatalf("AllowUsers paste should insert at cursor, got %q", got)
	}
	tu.imPage.busy = true
	tu.Update(tea.PasteMsg{Content: "ignored"})
	if got := tu.imPage.values()[api.IMFieldAllowUsers]; got != "u1, u2" {
		t.Fatalf("busy imPage must ignore paste, got %q", got)
	}

	// 通知文案校验
	cases := []struct {
		code   string
		params map[string]string
		want   string
	}{
		{api.NoticeCodeIMBound, map[string]string{api.NoticeParamAgentID: "main", "name": "qq-main"}, "bound agent main to IM channel qq-main (restart serve to apply)"},
		{api.NoticeCodeIMUnbound, map[string]string{api.NoticeParamAgentID: "main"}, "unbound IM channel for agent main (restart serve to apply)"},
		{api.NoticeCodeIMAdded, map[string]string{api.NoticeParamAgentID: "main", "name": "qq-main", "type": "qq"}, "added IM channel qq-main (qq) and bound to main (restart serve to apply)"},
		{api.NoticeCodeIMUpdated, map[string]string{"name": "qq-main", "type": "qq"}, "updated IM channel qq-main (qq) (restart serve to apply)"},
		{api.NoticeCodeIMDeleted, map[string]string{"name": "qq-main"}, "deleted IM channel qq-main (restart serve to apply)"},
		{api.NoticeCodeIMRouteSaved, map[string]string{"channel": "dt-main", "scope": "group:g1", api.NoticeParamAgentID: "ops"}, "saved IM route dt-main [group:g1] -> ops (restart serve to apply)"},
		{api.NoticeCodeIMRouteDeleted, map[string]string{"channel": "dt-main", "scope": "group:g1"}, "deleted IM route dt-main [group:g1] (restart serve to apply)"},
		{api.NoticeCodeIMUnknown, map[string]string{"name": "missing"}, "unknown IM channel missing, use /im to list them"},
		{api.NoticeCodeIMSaveFailed, map[string]string{"err": "boom"}, "failed to update IM channel: boom"},
	}
	for _, tc := range cases {
		if got := noticeText(tc.code, tc.params); got != tc.want {
			t.Errorf("noticeText(%s) = %q, want %q", tc.code, got, tc.want)
		}
	}
}

func TestIMRoutesModalCRUDAndNarrowRender(t *testing.T) {
	fv := &fakeView{
		imTypes: []api.IMTypeSpec{
			defaultTestQQIMTypeSpec(),
			defaultTestDingTalkIMTypeSpec(),
		},
		imChannels: []api.IMChannelSummary{
			{Name: "qq-main", Type: api.IMPlatformQQ, Enabled: true, Account: "102000001", BoundAgent: "main", Current: true},
			{Name: "dt-shared", Type: api.IMPlatformDingTalk, Enabled: true, Account: "ding-1", RouteCount: 2},
		},
		imRoutes: []api.IMRoute{
			{Channel: "dt-shared", ChatType: "group", AgentID: "ops"},
			{Channel: "dt-shared", ChatType: "group", PeerID: "vip-g1", AgentID: "main"},
		},
		bootstrap: &api.BootstrapState{
			Ready:     true,
			HasModels: true,
			Agents: []api.AgentSummary{
				{ID: "main", Name: "Main"},
				{ID: "ops", Name: "Ops"},
			},
		},
	}

	tu := NewTUI(fv, WithUserID("uid-test"))
	tu.ta, _ = newMainTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32
	tu.syncBootstrapMeta()
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-1"})

	// 1. imOwnerLabel 展示默认绑定 + 细粒度路由数；按 r 打开 imRouteList。
	tu.openIMPicker()
	poolView := ansi.Strip(tu.imList.View(tu.width, tu.height))
	if !strings.Contains(poolView, "2 routes") || !strings.Contains(poolView, "r routes") {
		t.Fatalf("imList missing route count or hint:\n%s", poolView)
	}
	if got := imOwnerLabel(api.IMChannelSummary{BoundAgent: "main", RouteCount: 1}); got != "-> main (+1)" {
		t.Fatalf("imOwnerLabel(bound+1) = %q", got)
	}
	if got := imOwnerLabel(api.IMChannelSummary{RouteCount: 1}); got != "1 route" {
		t.Fatalf("imOwnerLabel(1 route) = %q", got)
	}

	tu.keyMsgHandler(tea.KeyPressMsg{Code: 'r', Text: "r"})
	if tu.imList.isVisible() || !tu.imRouteList.isVisible() {
		t.Fatalf("pressing r must switch from imList to imRouteList")
	}
	routeView := ansi.Strip(tu.imRouteList.View(tu.width, tu.height))
	for _, want := range []string{"dt-shared", "group", "group:vip-g1", "-> ops", "-> main", imRouteAddLabel} {
		if !strings.Contains(routeView, want) {
			t.Fatalf("imRouteList View missing %q:\n%s", want, routeView)
		}
	}

	// 2. 窄终端（34 列）渲染不越界。
	narrow := ansi.Strip(tu.imRouteList.View(34, 16))
	assertNoWideLine(t, narrow, 34)

	// 3. e 编辑第一条路由（仅改 Agent：ops -> main）。
	tu.keyMsgHandler(tea.KeyPressMsg{Code: 'e', Text: "e"})
	if !tu.imRoutePage.isVisible() || tu.imRoutePage.isNew || len(tu.imRoutePage.fields) != 1 {
		t.Fatalf("expected 1-field edit imRoutePage, visible=%v isNew=%v fields=%d",
			tu.imRoutePage.isVisible(), tu.imRoutePage.isNew, len(tu.imRoutePage.fields))
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyLeft}) // ops -> main
	_, editCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ := tu.Update(editCmd())
	tu = m.(*TUI)
	if tu.imRoutePage.isVisible() || !tu.imRouteList.isVisible() {
		t.Fatal("successful route save must return to imRouteList")
	}
	if len(fv.saveIMRouteCalls) != 1 || fv.saveIMRouteCalls[0] != (api.IMRoute{Channel: "dt-shared", ChatType: "group", AgentID: "main"}) {
		t.Fatalf("saveIMRouteCalls = %+v", fv.saveIMRouteCalls)
	}

	// 4. d 删除路由（先失败保留错误，再成功刷新）。
	fv.deleteIMRouteErr = errors.New("db busy")
	_, delFailCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: 'd', Text: "d"})
	m, _ = tu.Update(delFailCmd())
	tu = m.(*TUI)
	if !strings.Contains(tu.imRouteList.errText, "db busy") {
		t.Fatalf("failed delete must keep error, got %q", tu.imRouteList.errText)
	}
	fv.deleteIMRouteErr = nil
	fv.imRoutes = fv.imRoutes[1:]
	_, delOKCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: 'd', Text: "d"})
	m, _ = tu.Update(delOKCmd())
	tu = m.(*TUI)
	if len(fv.deleteIMRouteCalls) != 2 || len(tu.imRouteList.items) != 1 {
		t.Fatalf("after delete: calls=%+v items=%+v", fv.deleteIMRouteCalls, tu.imRouteList.items)
	}

	// 5. 新增路由：切换到 + Add route -> Enter -> 切换 Channel qq-main -> dt-shared 动态解锁 group。
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyDown}) // -> + Add route
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !tu.imRoutePage.isVisible() || !tu.imRoutePage.isNew || len(tu.imRoutePage.fields) != 4 {
		t.Fatalf("expected 4-field add imRoutePage")
	}
	// 默认选中 qq-main，仅支持 ["*", "c2c"]
	if gotChoices := tu.imRoutePage.fields[1].choices; len(gotChoices) != 2 || gotChoices[1] != "c2c" {
		t.Fatalf("qq-main chat_type choices = %v, want [* c2c]", gotChoices)
	}
	// 切到 dt-shared，应动态变为 ["*", "c2c", "group"]
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight})
	if gotChoices := tu.imRoutePage.fields[1].choices; len(gotChoices) != 3 || gotChoices[2] != "group" {
		t.Fatalf("dt-shared chat_type choices = %v, want [* c2c group]", gotChoices)
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})   // -> Chat Type
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight}) // * -> c2c
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight}) // c2c -> group
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})   // -> Peer ID
	for _, r := range "grp-99" {
		tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})   // -> Agent
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight}) // main -> ops

	fv.saveIMRouteErr = errors.New("route error")
	_, addFailCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ = tu.Update(addFailCmd())
	tu = m.(*TUI)
	if !tu.imRoutePage.isVisible() || !strings.Contains(tu.imRoutePage.errText, "route error") {
		t.Fatalf("failed add route must stay on form with error, visible=%v err=%q", tu.imRoutePage.isVisible(), tu.imRoutePage.errText)
	}
	fv.saveIMRouteErr = nil
	_, addOKCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ = tu.Update(addOKCmd())
	tu = m.(*TUI)
	if got := fv.saveIMRouteCalls[len(fv.saveIMRouteCalls)-1]; got != (api.IMRoute{Channel: "dt-shared", ChatType: "group", PeerID: "grp-99", AgentID: "ops"}) {
		t.Fatalf("added route = %+v", got)
	}

	// 6. Esc 从 imRouteList 返回 imList。
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEscape})
	if tu.imRouteList.isVisible() || !tu.imList.isVisible() {
		t.Fatal("Esc from imRouteList must return to imList")
	}

	// 7. 新增路由：dt-shared(group, peer_id=cid-1) -> 切到仅支持 c2c 的 qq-main 时清空不兼容的 peer_id；
	//    若 chat_type=c2c 且填了 peer_id，切到 qq-main 则保留二者。
	channels := []api.IMChannelSummary{
		{Name: "dt-shared", Type: api.IMPlatformDingTalk},
		{Name: "qq-main", Type: api.IMPlatformQQ},
	}
	types := []api.IMTypeSpec{
		defaultTestDingTalkIMTypeSpec(),
		defaultTestQQIMTypeSpec(),
	}
	tu.imList.visible = false
	tu.imRouteList.visible = false
	tu.imRoutePage.openAdd("main", "dt-shared", channels, types, []string{"main"})
	tu.imRoutePage.buildAddFields("dt-shared", "group", "cid-1", "main")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight}) // dt-shared -> qq-main
	gotGroupSwitch := tu.imRoutePage.buildRoute()
	if gotGroupSwitch.Channel != "qq-main" || gotGroupSwitch.ChatType != "" || gotGroupSwitch.PeerID != "" {
		t.Fatalf("switching group+peer_id to c2c-only qq = %+v, want channel=qq-main chat_type=\"\" peer_id=\"\"", gotGroupSwitch)
	}

	tu.imRoutePage.openAdd("main", "dt-shared", channels, types, []string{"main"})
	tu.imRoutePage.buildAddFields("dt-shared", "c2c", "u-1", "main")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyRight}) // dt-shared -> qq-main
	gotC2CSwitch := tu.imRoutePage.buildRoute()
	if gotC2CSwitch.Channel != "qq-main" || gotC2CSwitch.ChatType != "c2c" || gotC2CSwitch.PeerID != "u-1" {
		t.Fatalf("switching c2c+peer_id to qq = %+v, want channel=qq-main chat_type=c2c peer_id=u-1", gotC2CSwitch)
	}
}
