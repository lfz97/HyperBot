package engine

// ask_user 引擎侧测试：事件捕获、等待态发布、答案/取消回填、参数容错。
// 全部走 fake ManagedRunner，不触框架模型调用。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/askuser"

	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/session/inmemory"
)

func askTestEvent(callID, args string) *event.Event {
	return event.NewResponseEvent("inv-ask", "agent", &model.Response{
		Done: true,
		Choices: []model.Choice{{Index: 0, Message: model.Message{
			Role: model.RoleAssistant,
			ToolCalls: []model.ToolCall{{
				ID:   callID,
				Type: "function",
				Function: model.FunctionDefinitionParam{
					Name:      askuser.ToolName,
					Arguments: []byte(args),
				},
			}},
		}}},
	})
}

// turnWithAsk 同步跑一轮 turn：Run 被调用后投入一个 ask_user 事件并关闭通道。
func turnWithAsk(t *testing.T, e *Engine, fake *fakeManagedRunner, callID, args string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		e.turn([]model.Message{{Role: model.RoleUser, Content: "hi"}}, "req-ask", nil)
		close(done)
	}()
	select {
	case <-fake.runCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("Run 未被调用")
	}
	fake.sendCurrent(askTestEvent(callID, args))
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("turn 未在 2s 内结束")
	}
}

func decodeAsk(t *testing.T, e *Engine) AskBatch {
	t.Helper()
	raw := e.AskJSON()
	if raw == "null" {
		t.Fatal("AskJSON 为 null，期望待答批次")
	}
	var batch AskBatch
	if err := json.Unmarshal([]byte(raw), &batch); err != nil {
		t.Fatalf("解析 AskBatch 失败: %v", err)
	}
	return batch
}

func TestTurnPublishesPendingAsk(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)

	turnWithAsk(t, e, fake, "call-1", `{"questions":[{"question":"Which DB?","options":[{"label":"Postgres"},{"label":"MySQL"}]}]}`)

	if e.isRunning() {
		t.Fatal("ask_user 让 run 结束后 running 必须复位")
	}
	if !e.isAwaiting() {
		t.Fatal("run 正常收尾且捕获到 ask_user 时必须进入 awaiting")
	}
	batch := decodeAsk(t, e)
	if len(batch.Questions) != 1 || batch.Questions[0].Text != "Which DB?" {
		t.Fatalf("问题解析错误: %+v", batch.Questions)
	}
	if len(batch.Questions[0].Options) != 2 {
		t.Fatalf("选项解析错误: %+v", batch.Questions[0].Options)
	}
	if !batch.Questions[0].AllowFreeText {
		t.Fatal("allow_free_text 缺省应为 true")
	}
	if got := fake.sentMessages(); len(got) != 1 || got[0] != "hi" {
		t.Fatalf("run 只应收到用户输入，got %v", got)
	}
}

func TestCanceledTurnDoesNotPublishAsk(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)

	done := make(chan struct{})
	go func() {
		e.turn([]model.Message{{Role: model.RoleUser, Content: "hi"}}, "req-cancel", nil)
		close(done)
	}()
	<-fake.runCalled
	// 模拟 run 在发出 ask_user 事件之后被 Esc 取消。
	e.mu.Lock()
	e.retry.cancelRequested = true
	e.mu.Unlock()
	fake.sendCurrent(askTestEvent("call-1", `{"questions":[{"question":"Q?"}]}`))
	<-done

	if e.isAwaiting() {
		t.Fatal("被取消的 run 不得弹框")
	}
	if e.AskJSON() != "null" {
		t.Fatalf("AskJSON 应为 null, got %s", e.AskJSON())
	}
}

func TestAnswerAskSendsToolMessage(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)
	turnWithAsk(t, e, fake, "call-1", `{"questions":[{"question":"Which DB?","options":[{"label":"Postgres"},{"label":"MySQL"}]}]}`)
	batch := decodeAsk(t, e)

	reply, _ := json.Marshal(askReply{
		ID: batch.ID,
		Answers: []askAnswer{{
			QuestionID: batch.Questions[0].ID,
			Selected:   []string{"Postgres"},
			Answered:   true,
		}},
	})
	if !e.AnswerAskJSON(string(reply)) {
		t.Fatal("AnswerAskJSON 应接受有效答案")
	}
	select {
	case <-fake.runCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("回答后未发起续跑")
	}
	msgs := fake.sentFullMessages()
	if len(msgs) != 2 {
		t.Fatalf("期望两次 Run（原问题 + 回答），got %d", len(msgs))
	}
	answer := msgs[1]
	if answer.Role != model.RoleTool || answer.ToolID != "call-1" || answer.ToolName != askuser.ToolName {
		t.Fatalf("回答消息形状错误: %+v", answer)
	}
	if !strings.Contains(answer.Content, "Postgres") || !strings.Contains(answer.Content, `"answered":true`) {
		t.Fatalf("回答 payload 错误: %s", answer.Content)
	}
	if !strings.Contains(strings.Join(e.Records(), "\n"), `"role":"tool"`) {
		t.Fatal("回答消息必须记入 records（供前端配对渲染）")
	}
	if e.isAwaiting() {
		t.Fatal("提交答案后不能再处于 awaiting")
	}
	fake.closeCurrent()
	waitIdle(t, e)
}

func TestCancelAskSendsCancelledResult(t *testing.T) {
	fake := newFakeManagedRunner()
	e := newDirectSubmitEngine(fake)
	turnWithAsk(t, e, fake, "call-9", `{"questions":[{"question":"Proceed?"}]}`)

	if !e.CancelAsk() {
		t.Fatal("CancelAsk 应消费 pending")
	}
	select {
	case <-fake.runCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("取消后未发起续跑")
	}
	msgs := fake.sentFullMessages()
	last := msgs[len(msgs)-1]
	if last.Role != model.RoleTool || last.ToolID != "call-9" {
		t.Fatalf("取消消息形状错误: %+v", last)
	}
	if !strings.Contains(last.Content, `"cancelled":true`) || !strings.Contains(last.Content, `"answered":false`) {
		t.Fatalf("取消 payload 错误: %s", last.Content)
	}
	if !e.askWasCancelled() {
		t.Fatal("取消后必须置抑制位，避免同一轮再次弹框")
	}
	fake.closeCurrent()
	waitIdle(t, e)
}

func TestParseAskCallTolerant(t *testing.T) {
	t.Run("camel case free text false", func(t *testing.T) {
		call := parseAskCall("c1", []byte(`{"questions":[{"question":"Q","allowFreeText":false,"options":[{"label":"A"}]}]}`))
		if len(call.questions) != 1 || call.questions[0].allowFreeText {
			t.Fatalf("allowFreeText=false 未生效: %+v", call.questions)
		}
		if len(call.questions[0].options) != 1 || call.questions[0].options[0].label != "A" {
			t.Fatalf("选项解析错误: %+v", call.questions[0].options)
		}
	})
	t.Run("invalid json falls back", func(t *testing.T) {
		call := parseAskCall("c1", []byte(`{not json`))
		if len(call.questions) != 1 || !call.questions[0].allowFreeText {
			t.Fatalf("非法参数应退化为一条自由文本问题: %+v", call.questions)
		}
	})
	t.Run("no options forces free text", func(t *testing.T) {
		call := parseAskCall("c1", []byte(`{"questions":[{"question":"Q","allow_free_text":false}]}`))
		if len(call.questions) != 1 || !call.questions[0].allowFreeText {
			t.Fatalf("无选项问题必须放开自由输入: %+v", call.questions)
		}
	})
	t.Run("legacy single question", func(t *testing.T) {
		call := parseAskCall("c1", []byte(`{"question":"Q?"}`))
		if len(call.questions) != 1 || call.questions[0].text != "Q?" {
			t.Fatalf("单问题退化解析失败: %+v", call.questions)
		}
	})
	t.Run("caps", func(t *testing.T) {
		var qs []string
		for i := 0; i < askMaxQuestions+3; i++ {
			opts := make([]string, askMaxOptions+2)
			for j := range opts {
				opts[j] = `{"label":"o` + itoaTest(j) + `"}`
			}
			qs = append(qs, `{"question":"q`+itoaTest(i)+`","options":[`+strings.Join(opts, ",")+`]}`)
		}
		call := parseAskCall("c1", []byte(`{"questions":[`+strings.Join(qs, ",")+`]}`))
		if len(call.questions) != askMaxQuestions {
			t.Fatalf("问题数未截断: %d", len(call.questions))
		}
		if len(call.questions[0].options) != askMaxOptions {
			t.Fatalf("选项数未截断: %d", len(call.questions[0].options))
		}
	})
}

func TestDetectAskIgnoresPartial(t *testing.T) {
	resp := &model.Response{
		IsPartial: true,
		Choices: []model.Choice{{Message: model.Message{ToolCalls: []model.ToolCall{{
			ID: "x", Function: model.FunctionDefinitionParam{Name: askuser.ToolName},
		}}}}},
	}
	if p := detectAsk(resp); p != nil {
		t.Fatal("partial 事件不得触发待答捕获")
	}
}

func TestBuildAnswerMessagesGroupsByCall(t *testing.T) {
	p := &pendingAsk{calls: []pendingAskCall{
		{callID: "c1", questions: []askQuestion{{text: "Q1"}, {text: "Q2"}}},
		{callID: "c2", questions: []askQuestion{{text: "Q3"}}},
	}}
	msgs := buildAnswerMessages(p, []askAnswer{
		{QuestionID: "0:0", Selected: []string{"A"}, Answered: true},
		{QuestionID: "0:1", FreeText: "free", Answered: true},
		{QuestionID: "1:0", Answered: false},
	})
	if len(msgs) != 2 {
		t.Fatalf("每个调用一条 tool 消息, got %d", len(msgs))
	}
	if msgs[0].ToolID != "c1" || msgs[1].ToolID != "c2" {
		t.Fatalf("调用分组错误: %s / %s", msgs[0].ToolID, msgs[1].ToolID)
	}
	if !strings.Contains(msgs[0].Content, `"answer":"A"`) || !strings.Contains(msgs[0].Content, `"answer":"free"`) {
		t.Fatalf("答案拼接错误: %s", msgs[0].Content)
	}
	if !strings.Contains(msgs[1].Content, `"answered":false`) {
		t.Fatalf("未回答项标记错误: %s", msgs[1].Content)
	}
}

func TestToolInputsPersistedReadsSession(t *testing.T) {
	svc := inmemory.NewSessionService()
	key := session.Key{AppName: "test", UserID: "u1", SessionID: "s1"}
	if _, err := svc.CreateSession(context.Background(), key, nil); err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}
	e := newDirectSubmitEngine(newFakeManagedRunner())
	e.Agentname = "test"
	e.config.replace(&config.Config{User: config.User{UserID: "u1"}})
	e.AgentRunner_p.SessionId = "s1"
	e.SessionService_p = svc

	// 先有一条用户消息：inmemory 的 GetSession 会把事件裁剪到首条用户消息，
	// 只有工具消息的会话读回来是空的（与真实会话形状不符）。
	e.appendMessagesToSession([]model.Message{model.NewUserMessage("start")})
	msg := model.NewToolMessage("call-1", askuser.ToolName, `{"cancelled":true}`)
	e.appendMessagesToSession([]model.Message{msg})
	if !e.toolInputsPersisted([]model.Message{msg}) {
		t.Fatal("已写入 session 的 tool 消息应被识别为已落盘")
	}
	other := model.NewToolMessage("call-2", askuser.ToolName, `{}`)
	if e.toolInputsPersisted([]model.Message{other}) {
		t.Fatal("未写入的 tool 消息不得误判为已落盘")
	}
	// 重试只补缺失后缀：call-1 已落盘，call-2 未落盘。
	missing := e.missingToolInputs([]model.Message{msg, other})
	if len(missing) != 1 || missing[0].ToolID != "call-2" {
		t.Fatalf("重试应只补未落盘的 tool 消息, got %+v", missing)
	}
}

func TestFilterDeferredAskDropsAnsweredCalls(t *testing.T) {
	svc := inmemory.NewSessionService()
	key := session.Key{AppName: "test", UserID: "u2", SessionID: "s2"}
	if _, err := svc.CreateSession(context.Background(), key, nil); err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}
	e := newDirectSubmitEngine(newFakeManagedRunner())
	e.Agentname = "test"
	e.config.replace(&config.Config{User: config.User{UserID: "u2"}})
	e.AgentRunner_p.SessionId = "s2"
	e.SessionService_p = svc
	e.appendMessagesToSession([]model.Message{model.NewUserMessage("start")})
	e.appendMessagesToSession([]model.Message{
		model.NewToolMessage("call-executed", askuser.ToolName, `{"ok":true}`),
	})

	p := &pendingAsk{calls: []pendingAskCall{
		{callID: "call-executed"},
		{callID: "call-deferred"},
	}}
	got := e.filterDeferredAsk(p)
	if got == nil || len(got.calls) != 1 || got.calls[0].callID != "call-deferred" {
		t.Fatalf("已有 tool result 的调用应被剔除, got %+v", got)
	}
	if all := e.filterDeferredAsk(&pendingAsk{calls: []pendingAskCall{{callID: "call-executed"}}}); all != nil {
		t.Fatal("全部调用都已执行时应返回 nil")
	}
}

// itoaTest 测试内的极简整数格式化（避免引入 fmt 只为拼 JSON）。
func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
