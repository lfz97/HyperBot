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

	// 裸 /im 打开渠道选择浮层
	res := tt.dispatchSlash("/im")
	if !res.handled || res.keepInput || res.cmd != nil {
		t.Fatalf("/im dispatch = %+v, want handled=true keepInput=false cmd=nil", res)
	}
	if !tt.imList.isVisible() || tt.imList.agentID != "main" {
		t.Fatalf("/im must open imList for main, visible=%v agent=%q", tt.imList.isVisible(), tt.imList.agentID)
	}
	tt.imList.visible = false

	// /im qq 直接打开配置表单（Esc 不返回列表）
	res = tt.dispatchSlash("/im qq")
	if !res.handled || res.keepInput || res.cmd != nil {
		t.Fatalf("/im qq dispatch = %+v", res)
	}
	if !tt.imPage.isVisible() || tt.imPage.platform != "qq" || tt.imPage.returnToList {
		t.Fatalf("/im qq must open imPage directly, visible=%v platform=%q returnToList=%v",
			tt.imPage.isVisible(), tt.imPage.platform, tt.imPage.returnToList)
	}
	tt.imPage.visible = false

	// /im bogus 给出 im_unknown 警告，不打开浮层
	tt.localNotice.Store(nil)
	res = tt.dispatchSlash("/im bogus")
	if !res.handled || tt.imPage.isVisible() || tt.imList.isVisible() {
		t.Fatalf("/im bogus must be handled without opening modals: %+v", res)
	}
	if ln := tt.localNotice.Load(); ln == nil || ln.Kind != api.NoticeWarning || ln.Code != api.NoticeCodeIMUnknown {
		t.Fatalf("local notice after /im bogus = %+v, want warning im_unknown", ln)
	}
	_ = e
}

func TestIMListUnboundAndBoundFlows(t *testing.T) {
	fv := &fakeView{}
	tu := NewTui(fv, WithUserID("uid-test"))
	tu.ta, _ = NewPrettyTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-1"})

	// 1. 未绑定场景：显示 not configured 且不渲染解绑行；Enter 进入 4 字段配置表单并保存。
	tu.openIMPicker()
	plainUnbound := ansi.Strip(tu.imList.View(tu.width, tu.height))
	if !strings.Contains(plainUnbound, "not configured") || strings.Contains(plainUnbound, imRemoveLabel) {
		t.Fatalf("unexpected unbound imList View:\n%s", plainUnbound)
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !tu.imPage.isVisible() || tu.imList.isVisible() || tu.imPage.editing || !tu.imPage.returnToList || len(tu.imPage.fields) != 4 {
		t.Fatalf("Enter on unbound qq must open 4-field imPage, visible=%v editing=%v return=%v fields=%d",
			tu.imPage.isVisible(), tu.imPage.editing, tu.imPage.returnToList, len(tu.imPage.fields))
	}
	if tu.imPage.fields[0].key != api.IMFieldAppID {
		t.Fatalf("first focused field must be app_id, got %q", tu.imPage.fields[0].key)
	}
	typeStr := func(s string) {
		for _, r := range s {
			tu.keyMsgHandler(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	typeStr("102000001")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})
	typeStr("${QQBOT_APP_SECRET}")
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyTab})
	typeStr("openid-1, openid-2")

	// 保存失败时保持表单打开并内联显示错误
	fv.saveIMErr = errors.New("app_id conflict")
	_, failCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ := tu.Update(failCmd())
	tu = m.(*TUI)
	if !tu.imPage.isVisible() || !strings.Contains(tu.imPage.errText, "app_id conflict") {
		t.Fatalf("failed IM save must retain form error, visible=%v err=%q", tu.imPage.isVisible(), tu.imPage.errText)
	}

	// 再次提交成功关闭表单
	fv.saveIMErr = nil
	_, saveCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ = tu.Update(saveCmd())
	tu = m.(*TUI)
	if tu.imPage.isVisible() {
		t.Fatal("imPage must close after successful save")
	}
	if len(fv.saveIMCalls) < 1 {
		t.Fatal("expected SaveIMChannel call")
	}
	lastSave := fv.saveIMCalls[len(fv.saveIMCalls)-1]
	if lastSave.agentID != "main" || lastSave.platform != "qq" ||
		lastSave.vals[api.IMFieldAppID] != "102000001" ||
		lastSave.vals[api.IMFieldAppSecret] != "${QQBOT_APP_SECRET}" ||
		lastSave.vals[api.IMFieldAllowUsers] != "openid-1, openid-2" ||
		lastSave.vals[api.IMFieldEnabled] != "true" {
		t.Fatalf("unexpected saveIMCall = %+v", lastSave)
	}

	// 2. 已绑定场景：显示对齐列 + Remove 行；e 打开编辑页预填，Esc 返回列表；Down+Enter 触发解绑并保留失败错误。
	fv.imChannels = []api.IMChannelSummary{{
		Platform:        "qq",
		DisplayName:     "QQ Bot",
		Configured:      true,
		Enabled:         true,
		Account:         "102000001",
		AllowUsersCount: 2,
	}}
	fv.imFields = map[string]map[string]string{
		"qq": {
			api.IMFieldEnabled:    "true",
			api.IMFieldAppID:      "102000001",
			api.IMFieldAppSecret:  "${QQBOT_APP_SECRET}",
			api.IMFieldAllowUsers: "openid-1, openid-2",
		},
	}
	tu.openIMPicker()
	plainBound := ansi.Strip(tu.imList.View(tu.width, tu.height))
	for _, want := range []string{"qq", "102000001", "enabled", "allow: 2", imRemoveLabel} {
		if !strings.Contains(plainBound, want) {
			t.Fatalf("bound imList View missing %q:\n%s", want, plainBound)
		}
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: 'e', Text: "e"})
	if !tu.imPage.isVisible() || !tu.imPage.editing || tu.imPage.values()[api.IMFieldAppID] != "102000001" {
		t.Fatalf("e on bound row must open prefilled edit imPage, visible=%v editing=%v vals=%+v",
			tu.imPage.isVisible(), tu.imPage.editing, tu.imPage.values())
	}
	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEscape})
	if tu.imPage.isVisible() || !tu.imList.isVisible() {
		t.Fatal("Esc from imPage opened via imList must return to imList")
	}

	tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyDown})
	if !tu.imList.isRemoveSelected() {
		t.Fatalf("Down from bound platform must select remove row, index=%d", tu.imList.index)
	}
	fv.removeIMErr = errors.New("disk busy")
	_, rmFailCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ = tu.Update(rmFailCmd())
	tu = m.(*TUI)
	if !tu.imList.isVisible() || !strings.Contains(tu.imList.errText, "disk busy") {
		t.Fatalf("failed remove must stay open with error, visible=%v err=%q", tu.imList.isVisible(), tu.imList.errText)
	}
	fv.removeIMErr = nil
	_, rmOKCmd := tu.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter})
	m, _ = tu.Update(rmOKCmd())
	tu = m.(*TUI)
	if tu.imList.isVisible() {
		t.Fatal("imList must close after successful remove")
	}
	if len(fv.removeIMCalls) != 2 || fv.removeIMCalls[1] != "main" {
		t.Fatalf("removeIMCalls = %+v", fv.removeIMCalls)
	}

	// 窄终端渲染不崩溃且保留平台名与解绑行
	tu.openIMPicker()
	narrow := ansi.Strip(tu.imList.View(34, 14))
	if !strings.Contains(narrow, "qq") || !strings.Contains(narrow, imRemoveLabel) {
		t.Fatalf("narrow imList View degraded improperly:\n%s", narrow)
	}
	assertNoWideLine(t, narrow, 34)
}

func TestIMModalPasteAndNotices(t *testing.T) {
	fv := &fakeView{}
	tu := NewTui(fv, WithUserID("uid-test"))
	tu.ta, _ = NewPrettyTextArea(90, 1, 0)
	tu.width, tu.height = 100, 32
	tu.setTarget(api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-1"})

	// imList 可见时粘贴不得漏入主输入框
	tu.imList.visible = true
	tu.Update(tea.PasteMsg{Content: "leaked"})
	if got := tu.ta.Value(); got != "" {
		t.Fatalf("PasteMsg leaked into ta with imList visible: %q", got)
	}
	tu.imList.visible = false

	// imPage: AppID 粘贴覆盖；AllowUsers 粘贴追加（保留原值）；busy 时拦截粘贴。
	tu.imPage.open("main", "qq", "QQ Bot", true, map[string]string{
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
		{api.NoticeCodeIMSaved, map[string]string{"agent": "main", "platform": "qq", "enabled": "true"}, "saved IM channel qq for agent main (enabled, restart serve to apply)"},
		{api.NoticeCodeIMSaved, map[string]string{"agent": "main", "platform": "qq", "enabled": "false"}, "saved IM channel qq for agent main (disabled, restart serve to apply)"},
		{api.NoticeCodeIMRemoved, map[string]string{"agent": "main"}, "removed IM channel for agent main (restart serve to apply)"},
		{api.NoticeCodeIMUnknown, map[string]string{"platform": "slack"}, "unknown IM platform slack, use /im to list them"},
		{api.NoticeCodeIMSaveFailed, map[string]string{"err": "boom"}, "failed to save IM channel: boom"},
	}
	for _, tc := range cases {
		if got := noticeText(tc.code, tc.params); got != tc.want {
			t.Errorf("noticeText(%s) = %q, want %q", tc.code, got, tc.want)
		}
	}
}
