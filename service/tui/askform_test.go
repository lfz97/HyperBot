package tui

// ask_user 模态测试：选项/自由文本/tab 切换、按键提交与 Esc 取消、
// 问答块渲染、帧开关模态。

import (
	"encoding/json"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

func askTestBatch() wireAskBatch {
	return wireAskBatch{
		ID: "batch-1",
		Questions: []wireAskQuestion{
			{
				ID:            "0:0",
				Text:          "Which database?",
				Options:       []wireAskOption{{Label: "Postgres"}, {Label: "MySQL", Description: "classic"}},
				AllowFreeText: true,
			},
			{
				ID:            "0:1",
				Text:          "Which port?",
				AllowFreeText: true,
			},
		},
	}
}

func TestAskFormOptionAndFreeTextFlow(t *testing.T) {
	a := newAskForm()
	a.open(askTestBatch())

	if !a.isVisible() || a.tab != 0 {
		t.Fatalf("open 后应停在第一题: visible=%v tab=%d", a.isVisible(), a.tab)
	}
	// Q1 选 Postgres → 自动跳到 Q2。
	a.commitOption()
	if a.tab != 1 {
		t.Fatalf("答完 Q1 应推进到 Q2, got tab=%d", a.tab)
	}
	if ans := a.answers["0:0"]; !ans.Answered || len(ans.Selected) != 1 || ans.Selected[0] != "Postgres" {
		t.Fatalf("Q1 答案错误: %+v", ans)
	}
	// Q2 无选项：光标即在自由输入行，写文本提交。
	q := a.current()
	if q == nil || !a.onFreeTextRow(q) {
		t.Fatal("无选项问题应落在自由输入行")
	}
	a.commitFreeText("5432")
	if !a.complete() {
		t.Fatal("两题都答完后 complete 应为 true")
	}

	reply := a.reply()
	if reply.ID != "batch-1" || len(reply.Answers) != 2 {
		t.Fatalf("reply 形状错误: %+v", reply)
	}
	if reply.Answers[1].FreeText != "5432" || !reply.Answers[1].Answered {
		t.Fatalf("Q2 自由文本答案错误: %+v", reply.Answers[1])
	}
}

func TestAskFormSwitchTabSyncsCursor(t *testing.T) {
	a := newAskForm()
	a.open(askTestBatch())
	a.commitOption() // Q1 = Postgres, 跳到 Q2
	a.switchTab(-1)  // 回到 Q1
	if a.tab != 0 {
		t.Fatalf("switchTab(-1) 应回到 Q1, got %d", a.tab)
	}
	if got := a.cursorAt(); got != 0 {
		t.Fatalf("光标应对齐已选答案 Postgres, got %d", got)
	}
	a.move(1)
	if got := a.cursorAt(); got != 1 {
		t.Fatalf("move(1) 应到 MySQL, got %d", got)
	}
}

type askStubView struct {
	fakeView
	answered  string
	cancelled bool
}

func (v *askStubView) AnswerAskJSON(raw string) bool { v.answered = raw; return true }
func (v *askStubView) CancelAsk() bool               { v.cancelled = true; return true }

func newAskTestTUI(v EngineView) *TUI {
	return &TUI{
		engine:     v,
		vp:         NewPrettyViewport(0, 1),
		slashPopup: newSlashPopup(),
		resume:     newResumeList(),
		cfgPage:    newConfigPage(),
		ask:        newAskForm(),
		expand:     newExpandState(),
	}
}

func TestAskKeyHandlerEnterSubmitsSingleQuestion(t *testing.T) {
	v := &askStubView{}
	tui := newAskTestTUI(v)
	tui.ask.open(wireAskBatch{
		ID: "single",
		Questions: []wireAskQuestion{{
			ID:            "0:0",
			Text:          "Which database?",
			Options:       []wireAskOption{{Label: "Postgres"}, {Label: "MySQL"}},
			AllowFreeText: true,
		}},
	})

	// down → MySQL，enter 提交（单题答完即完成）。
	if _, _ = tui.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyDown}); tui.ask.cursorAt() != 1 {
		t.Fatalf("down 后光标应为 1, got %d", tui.ask.cursorAt())
	}
	if _, _ = tui.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter}); v.answered == "" {
		t.Fatal("enter 应提交答案")
	}
	if tui.ask.isVisible() {
		t.Fatal("提交成功后模态应关闭")
	}
	var reply wireAskReply
	if err := json.Unmarshal([]byte(v.answered), &reply); err != nil {
		t.Fatalf("答案 JSON 非法: %v", err)
	}
	if reply.ID != "single" || len(reply.Answers) != 1 || len(reply.Answers[0].Selected) != 1 ||
		reply.Answers[0].Selected[0] != "MySQL" {
		t.Fatalf("reply 内容错误: %+v", reply)
	}
}

func TestAskKeyHandlerMultiQuestionAdvances(t *testing.T) {
	v := &askStubView{}
	tui := newAskTestTUI(v)
	tui.ask.open(askTestBatch())

	if _, _ = tui.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEnter}); v.answered != "" {
		t.Fatal("多题未答完不得提交")
	}
	if !tui.ask.isVisible() || tui.ask.tab != 1 {
		t.Fatalf("答完 Q1 应停在 Q2, got tab=%d visible=%v", tui.ask.tab, tui.ask.isVisible())
	}
}

func TestAskKeyHandlerEscCancels(t *testing.T) {
	v := &askStubView{}
	tui := newAskTestTUI(v)
	tui.ask.open(askTestBatch())

	if _, _ = tui.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEsc}); !v.cancelled {
		t.Fatal("Esc 应调用 CancelAsk")
	}
	if tui.ask.isVisible() {
		t.Fatal("Esc 成功后模态应关闭")
	}
}

func TestAskKeyHandlerEscInEditorReturnsToOptions(t *testing.T) {
	v := &askStubView{}
	tui := newAskTestTUI(v)
	tui.ask.open(wireAskBatch{ID: "b", Questions: []wireAskQuestion{{ID: "0:0", Text: "Q", AllowFreeText: true}}})
	tui.ask.startEdit()
	if _, _ = tui.keyMsgHandler(tea.KeyPressMsg{Code: tea.KeyEsc}); v.cancelled {
		t.Fatal("输入态的 Esc 应退回选项，而不是直接取消")
	}
	if !tui.ask.isVisible() || tui.ask.editing {
		t.Fatal("输入态 Esc 后应回到选项态且弹框仍在")
	}
}

func TestAskFrameOpensAndClosesModal(t *testing.T) {
	tui := NewTui(&fakeView{})
	batch := askTestBatch()
	tui.applyFrame(frameMsg{ask: &batch})
	if !tui.ask.isVisible() || tui.ask.batch.ID != batch.ID {
		t.Fatal("帧携带 ask 时应打开模态")
	}
	// 同一批次的重复帧不能重置表单（光标/已答状态）。
	tui.ask.move(1)
	tui.applyFrame(frameMsg{ask: &batch})
	if tui.ask.cursorAt() != 1 {
		t.Fatal("重复帧不得重置模态状态")
	}
	tui.applyFrame(frameMsg{})
	if tui.ask.isVisible() {
		t.Fatal("ask 为 nil 的帧应关闭模态")
	}
}

func TestAskUserViewAnsweredAndCancelled(t *testing.T) {
	args := `{"questions":[{"question":"Which DB?","options":[{"label":"Postgres"},{"label":"MySQL"}]}]}`
	ok := askUserView(args, `{"answers":[{"question":"Which DB?","answer":"Postgres","answered":true}]}`, 80)
	if !strings.Contains(ok, "ask_user") || !strings.Contains(ok, "Which DB?") ||
		!strings.Contains(ok, "Postgres") || !strings.Contains(ok, "answered") {
		t.Fatalf("已答渲染缺字段:\n%s", ok)
	}
	cancelled := askUserView(args, `{"cancelled":true,"answers":[{"question":"Which DB?","answered":false}]}`, 80)
	if !strings.Contains(cancelled, "cancelled") || !strings.Contains(cancelled, "未回答") {
		t.Fatalf("取消渲染缺字段:\n%s", cancelled)
	}
	waiting := askUserView(args, "", 80)
	if !strings.Contains(waiting, "waiting for you") || !strings.Contains(waiting, "Postgres") {
		t.Fatalf("待答渲染应展示问题与选项:\n%s", waiting)
	}
}

func TestAskFormViewFitsWidth(t *testing.T) {
	a := newAskForm()
	a.open(askTestBatch())
	out := a.View(100, 40)
	if out == "" {
		t.Fatal("View 不应为空")
	}
	for _, line := range strings.Split(out, "\n") {
		if w := ansi.StringWidth(line); w > 100 {
			t.Fatalf("行宽 %d 超出终端宽度: %q", w, line)
		}
	}
	if !strings.Contains(ansi.Strip(out), "Ask User") {
		t.Fatal("缺少标题")
	}
}

func TestBufferToolCallsDedupesFinalSnapshot(t *testing.T) {
	buf := map[string]*wireToolCall{}
	var order []string
	call := func(args string) *model.Message {
		return &model.Message{ToolCalls: []model.ToolCall{{
			ID: "c1",
			Function: model.FunctionDefinitionParam{
				Name:      askUserToolName,
				Arguments: []byte(args),
			},
		}}}
	}

	bufferToolCalls(call(`{"que`), buf, &order)
	bufferToolCalls(call(`{"questions":[]}`), buf, &order) // 定稿完整快照覆盖分片前缀
	bufferToolCalls(call(`{"questions":[]}`), buf, &order) // 重复定稿不得再续接
	if got := buf["c1"].args; got != `{"questions":[]}` {
		t.Fatalf("工具参数应只保留一份完整快照, got %q", got)
	}
	if len(order) != 1 || order[0] != "c1" {
		t.Fatalf("同一调用的顺序表不得重复, got %v", order)
	}
}
