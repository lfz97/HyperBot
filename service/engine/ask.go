package engine

// ask_user 的引擎侧状态机：捕获待答问题、向 TUI 发布、收集答案后续跑、
// 取消时回填"未回答"结果。
//
// 状态约定（与 uistate.go 的 running 配对）：
//   - running  —— 有一个 run 在跑（turn 内）；
//   - awaiting —— 有待答问题且没有 run 在跑；
//   两者互斥。发布/消费都在引擎锁内完成，TUI 只读快照。
//
// ask_user 是 external tool：本轮 invocation 在调用后直接结束、没有 tool
// result。用户的回答由这里构造为 role=tool 消息，再经 turn 续跑送回模型。

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"HyperBot/service/engine/tools/askuser"

	"github.com/google/uuid"
	"trpc.group/trpc-go/trpc-agent-go/event"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

const (
	askMaxQuestions = askuser.MaxQuestions
	askMaxOptions   = askuser.MaxOptions
)

// askOption / askQuestion 是引擎内部的问题模型（不直接跨界，跨界形状见 AskBatch）。
type askOption struct {
	label       string
	description string
}

type askQuestion struct {
	text          string
	options       []askOption
	allowFreeText bool
}

type pendingAskCall struct {
	callID    string
	questions []askQuestion
}

// pendingAsk 一次 run 捕获到的全部 ask_user 调用（模型可能在同一响应里调多次）。
// id 每次发布/重挂都换新，TUI 据此判断"这是一个新弹框"。
type pendingAsk struct {
	id    string
	calls []pendingAskCall
}

// AskOption / AskQuestion / AskBatch 是 AskJSON 的跨界形状（TUI 侧镜像见 model.go）。
type AskOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type AskQuestion struct {
	ID            string      `json:"id"`
	Text          string      `json:"question"`
	Options       []AskOption `json:"options,omitempty"`
	AllowFreeText bool        `json:"allowFreeText"`
}

type AskBatch struct {
	ID        string        `json:"id"`
	Questions []AskQuestion `json:"questions"`
}

// askAnswer 是 TUI 提交的单题答案（对应 AskQuestion.ID）。
type askAnswer struct {
	QuestionID string   `json:"questionId"`
	Selected   []string `json:"selected,omitempty"`
	FreeText   string   `json:"freeText,omitempty"`
	Answered   bool     `json:"answered"`
}

type askReply struct {
	ID      string      `json:"id"`
	Answers []askAnswer `json:"answers"`
}

// askResult 是回填给模型的 tool result 形状（每个 ask_user 调用一条）。
type askResult struct {
	Cancelled bool            `json:"cancelled,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	Answers   []askResultItem `json:"answers"`
}

type askResultItem struct {
	Question string `json:"question"`
	Answer   string `json:"answer,omitempty"`
	Answered bool   `json:"answered"`
}

// 工具参数形状：兼容一组常见别名（不同模型对 optional 字段的写法不一）。
type askArgsOption struct {
	Label       string `json:"label"`
	Value       string `json:"value"`
	Description string `json:"description"`
}

type askArgsQuestion struct {
	Question           string          `json:"question"`
	Text               string          `json:"text"`
	Options            []askArgsOption `json:"options"`
	AllowFreeText      *bool           `json:"allow_free_text"`
	AllowFreeTextCamel *bool           `json:"allowFreeText"`
}

type askArgsWire struct {
	Questions []askArgsQuestion `json:"questions"`
	// 兼容只给一个 question 字符串的退化输出。
	Question string `json:"question"`
}

// askTool 返回注入用的 external tool 声明（构造期初始化，缺失时兜底新建）。
func (e *Engine) askTool() tool.Tool {
	if e == nil {
		return askuser.New()
	}
	if (*e).askUser != nil {
		return (*e).askUser
	}
	return askuser.New()
}

// detectAsk 从一条非流式（非 partial）assistant 响应里抽取 ask_user 调用。
// 同一响应的多个调用都收下；没有则返回 nil。
func detectAsk(resp *model.Response) *pendingAsk {
	if resp == nil || resp.IsPartial {
		return nil
	}
	var calls []pendingAskCall
	for _, ch := range resp.Choices {
		for _, tc := range ch.Message.ToolCalls {
			if tc.Function.Name != askuser.ToolName {
				continue
			}
			calls = append(calls, parseAskCall(tc.ID, tc.Function.Arguments))
		}
	}
	if len(calls) == 0 {
		return nil
	}
	return &pendingAsk{id: uuid.NewString(), calls: calls}
}

// mergePendingAsk 合并同一轮里多次观察到的事件（按 callID 去重）。
func mergePendingAsk(cur, add *pendingAsk) *pendingAsk {
	if add == nil {
		return cur
	}
	if cur == nil {
		return add
	}
	seen := make(map[string]bool, len(cur.calls))
	for _, c := range cur.calls {
		seen[c.callID] = true
	}
	for _, c := range add.calls {
		if c.callID != "" && seen[c.callID] {
			continue
		}
		cur.calls = append(cur.calls, c)
	}
	return cur
}

// parseAskCall 把一次调用的参数解析成问题列表。
// 全 deferred 时框架不会修复工具参数，这里对非法 JSON 做兜底：退化成一条
// 自由文本问题，避免"留下了调用却没有结果"的悬空历史。
func parseAskCall(callID string, args []byte) pendingAskCall {
	call := pendingAskCall{callID: callID}
	var wire askArgsWire
	if err := json.Unmarshal(args, &wire); err != nil {
		call.questions = []askQuestion{{
			text:          "模型想向你确认一些信息，但没有给出可解析的问题。",
			allowFreeText: true,
		}}
		return call
	}
	if len(wire.Questions) == 0 && strings.TrimSpace(wire.Question) != "" {
		wire.Questions = append(wire.Questions, askArgsQuestion{Question: wire.Question})
	}
	for _, q := range wire.Questions {
		text := strings.TrimSpace(q.Question)
		if text == "" {
			text = strings.TrimSpace(q.Text)
		}
		if text == "" {
			continue
		}
		aq := askQuestion{text: text, allowFreeText: true}
		if q.AllowFreeText != nil {
			aq.allowFreeText = *q.AllowFreeText
		} else if q.AllowFreeTextCamel != nil {
			aq.allowFreeText = *q.AllowFreeTextCamel
		}
		for _, o := range q.Options {
			label := strings.TrimSpace(o.Label)
			if label == "" {
				label = strings.TrimSpace(o.Value)
			}
			if label == "" {
				continue
			}
			aq.options = append(aq.options, askOption{
				label:       label,
				description: strings.TrimSpace(o.Description),
			})
			if len(aq.options) >= askMaxOptions {
				break
			}
		}
		// 无选项时自由输入是唯一出路：即使模型写了 allow_free_text=false
		// 也必须放开，否则弹框没有任何可交互行。
		if len(aq.options) == 0 {
			aq.allowFreeText = true
		}
		// 选择题默认允许自定义输入；显式 false 才是严格选择。
		call.questions = append(call.questions, aq)
		if len(call.questions) >= askMaxQuestions {
			break
		}
	}
	if len(call.questions) == 0 {
		call.questions = []askQuestion{{
			text:          "模型想向你确认一些信息，但没有给出具体问题。",
			allowFreeText: true,
		}}
	}
	return call
}

// askQuestionID 扁平问题 ID（call 序号:问题序号），TUI 原样回传。
func askQuestionID(callIdx, questionIdx int) string {
	return fmt.Sprintf("%d:%d", callIdx, questionIdx)
}

// AskJSON 返回待答批次快照（"null" 表示没有）。TUI 每帧拉取，用于开关模态。
func (e *Engine) AskJSON() string {
	if e == nil {
		return "null"
	}
	e.mu.Lock()
	p := (*e).pendingAsk
	awaiting := e.runState.Awaiting
	if p == nil || !awaiting {
		e.mu.Unlock()
		return "null"
	}
	// 在锁内完成快照：rearmAsk 会改写 pendingAsk 的 id，跨 goroutine 读同一
	// 结构体字段（即使字段不同）也是数据竞争。
	batch := AskBatch{ID: p.id}
	for ci, call := range p.calls {
		for qi, q := range call.questions {
			item := AskQuestion{
				ID:            askQuestionID(ci, qi),
				Text:          q.text,
				AllowFreeText: q.allowFreeText,
			}
			for _, o := range q.options {
				item.Options = append(item.Options, AskOption{
					Label:       o.label,
					Description: o.description,
				})
			}
			batch.Questions = append(batch.Questions, item)
		}
	}
	e.mu.Unlock()
	if len(batch.Questions) == 0 {
		return "null"
	}
	b, err := json.Marshal(batch)
	if err != nil {
		return "null"
	}
	return string(b)
}

// claimAwaiting 原子地消费待答批次并占坑：校验 batch id / running / awaiting，
// 成功后清 pending、awaiting=false、running=true。失败返回 nil。
func (e *Engine) claimAwaiting(batchID string) *pendingAsk {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.runState.Awaiting || e.runState.Running || (*e).pendingAsk == nil {
		return nil
	}
	if batchID != "" && (*e).pendingAsk.id != batchID {
		return nil
	}
	p := (*e).pendingAsk
	(*e).pendingAsk = nil
	e.runState.Awaiting = false
	e.runState.Running = true
	return p
}

// AnswerAskJSON 提交答案并续跑。raw 是 TUI 序列化的 askReply。
// 返回 false 表示批次已失效/引擎忙（调用方保留弹框）。
func (e *Engine) AnswerAskJSON(raw string) bool {
	var reply askReply
	if err := json.Unmarshal([]byte(raw), &reply); err != nil || len(reply.Answers) == 0 {
		return false
	}
	p := e.claimAwaiting(reply.ID)
	if p == nil {
		return false
	}
	e.clearAskCancelled()
	e.newTurnRetry()
	reqID := uuid.NewString()
	e.setCurRequestID(reqID)

	msgs := buildAnswerMessages(p, reply.Answers)
	for _, m := range msgs {
		e.AppendRecordJSON(wireMsg(RecMessage, m))
	}
	go e.turn(msgs, reqID, p)
	return true
}

// CancelAsk 用户按 Esc 关闭弹框：回填"未回答"结果并续跑。
// 取消不重挂弹框（用户的意思就是别问了）；同一轮里模型再追问会被
// closeSuppressedAsk 直接闭环，不再弹框。
func (e *Engine) CancelAsk() bool {
	p := e.claimAwaiting("")
	if p == nil {
		return false
	}
	e.markAskCancelled()
	e.newTurnRetry()
	reqID := uuid.NewString()
	e.setCurRequestID(reqID)

	msgs := buildCancelMessages(p)
	for _, m := range msgs {
		e.AppendRecordJSON(wireMsg(RecMessage, m))
	}
	go e.turn(msgs, reqID, nil)
	return true
}

// buildAnswerMessages 按调用分组构造 tool 结果：一次 ask_user 调用一条消息。
func buildAnswerMessages(p *pendingAsk, answers []askAnswer) []model.Message {
	byID := make(map[string]askAnswer, len(answers))
	for _, a := range answers {
		byID[a.QuestionID] = a
	}
	msgs := make([]model.Message, 0, len(p.calls))
	for ci, call := range p.calls {
		items := make([]askResultItem, 0, len(call.questions))
		for qi, q := range call.questions {
			a, ok := byID[askQuestionID(ci, qi)]
			answer := strings.TrimSpace(strings.Join(a.Selected, ", "))
			if free := strings.TrimSpace(a.FreeText); free != "" {
				if answer != "" {
					answer += " — "
				}
				answer += free
			}
			answered := ok && a.Answered && answer != ""
			items = append(items, askResultItem{
				Question: q.text,
				Answer:   answer,
				Answered: answered,
			})
		}
		payload, _ := json.Marshal(askResult{Answers: items})
		msgs = append(msgs, model.NewToolMessage(call.callID, askuser.ToolName, string(payload)))
	}
	return msgs
}

// buildCancelMessages 构造取消回填：每个调用一条 cancelled 结果。
func buildCancelMessages(p *pendingAsk) []model.Message {
	msgs := make([]model.Message, 0, len(p.calls))
	for _, call := range p.calls {
		items := make([]askResultItem, 0, len(call.questions))
		for _, q := range call.questions {
			items = append(items, askResultItem{Question: q.text, Answered: false})
		}
		payload, _ := json.Marshal(askResult{
			Cancelled: true,
			Reason:    "user_dismissed",
			Answers:   items,
		})
		msgs = append(msgs, model.NewToolMessage(call.callID, askuser.ToolName, string(payload)))
	}
	return msgs
}

// closeSuppressedAsk 取消后模型又在同一轮追问：直接给会话补 tool 结果闭环，
// 不再续跑模型（否则 cancel→ask→cancel 会无限烧 token）。
func (e *Engine) closeSuppressedAsk(p *pendingAsk) {
	msgs := buildCancelMessages(p)
	e.appendMessagesToSession(msgs)
	for _, m := range msgs {
		e.AppendRecordJSON(wireMsg(RecMessage, m))
	}
}

// appendMessagesToSession 直接把调用方消息写进当前 session（不经过模型）。
// 仅用于"取消后再次追问"的闭环：run 已结束，没有并发写者。
func (e *Engine) appendMessagesToSession(msgs []model.Message) {
	if len(msgs) == 0 || e == nil || (*e).SessionService_p == nil || (*e).AgentRunner_p == nil {
		return
	}
	key := session.Key{
		AppName:   (*e).Agentname,
		UserID:    e.config.snapshot().User.UserID,
		SessionID: (*e).AgentRunner_p.SessionId,
	}
	sess, err := (*e).SessionService_p.GetSession(context.Background(), key)
	if err != nil || sess == nil {
		e.appendTyped(RecWarn, "failed to persist cancelled ask result: session unavailable")
		return
	}
	for _, m := range msgs {
		evt := event.NewResponseEvent(
			uuid.NewString(),
			"user",
			&model.Response{
				Done:    false,
				Choices: []model.Choice{{Index: 0, Message: m}},
			},
		)
		if err := (*e).SessionService_p.AppendEvent(context.Background(), sess, evt); err != nil {
			e.appendTyped(RecWarn, "failed to persist cancelled ask result: "+err.Error())
		}
	}
}

// recentSessionMessages 读取当前 session 尾部 64 条事件里的消息。
// 会话未就绪/读取失败返回 nil（调用方按"无法确认"处理）。
func (e *Engine) recentSessionMessages() []model.Message {
	if e == nil || (*e).SessionService_p == nil || (*e).AgentRunner_p == nil {
		return nil
	}
	key := session.Key{
		AppName:   (*e).Agentname,
		UserID:    e.config.snapshot().User.UserID,
		SessionID: (*e).AgentRunner_p.SessionId,
	}
	sess, err := (*e).SessionService_p.GetSession(context.Background(), key)
	if err != nil || sess == nil {
		return nil
	}
	sess.EventMu.RLock()
	defer sess.EventMu.RUnlock()
	start := len(sess.Events) - 64
	if start < 0 {
		start = 0
	}
	var out []model.Message
	for i := start; i < len(sess.Events); i++ {
		ev := &sess.Events[i]
		if ev.Response == nil {
			continue
		}
		for _, ch := range ev.Response.Choices {
			out = append(out, ch.Message)
		}
	}
	return out
}

// missingToolInputs 返回还没落进 session 的 tool 消息（保持原顺序）。
// 续跑的重试只补缺失部分：runner 逐条 AppendEvent，失败可能留下前缀已写、
// 后缀未写；整批重发会为已写的调用产生重复 tool 结果（协议非法）。
func (e *Engine) missingToolInputs(msgs []model.Message) []model.Message {
	want := make(map[string]bool)
	for _, m := range msgs {
		if m.Role == model.RoleTool && m.ToolID != "" {
			want[m.ToolID] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	for _, m := range e.recentSessionMessages() {
		if m.Role == model.RoleTool {
			delete(want, m.ToolID)
		}
	}
	missing := make([]model.Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == model.RoleTool && want[m.ToolID] {
			missing = append(missing, m)
		}
	}
	return missing
}

// toolInputsPersisted 这批 tool 消息是否已经全部落进 session。
func (e *Engine) toolInputsPersisted(msgs []model.Message) bool {
	for _, m := range msgs {
		if m.Role == model.RoleTool && m.ToolID != "" {
			return len(e.missingToolInputs(msgs)) == 0
		}
	}
	return false
}

// filterDeferredAsk 丢弃已经有 tool result 的同名调用：只有真正被框架 defer 的
// ask_user 才应该弹框。防御两类情况——MCP/自定义工具与 ask_user 同名时框架优先
// 执行了已注册工具；以及模型重放了旧的调用 ID。
func (e *Engine) filterDeferredAsk(p *pendingAsk) *pendingAsk {
	if p == nil || len(p.calls) == 0 {
		return p
	}
	results := make(map[string]bool)
	for _, m := range e.recentSessionMessages() {
		if m.Role == model.RoleTool && m.ToolID != "" {
			results[m.ToolID] = true
		}
	}
	if len(results) == 0 {
		return p
	}
	kept := p.calls[:0]
	for _, call := range p.calls {
		if results[call.callID] {
			continue
		}
		kept = append(kept, call)
	}
	if len(kept) == 0 {
		return nil
	}
	p.calls = kept
	return p
}

// rearmAsk 续跑失败且答案未落盘时，把待答批次重新挂回弹框。
// 换新 id 让 TUI 重新开框；不动 running（此刻已收尾）。
func (e *Engine) rearmAsk(p *pendingAsk) {
	if p == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.runState.Running {
		return
	}
	p.id = uuid.NewString()
	(*e).pendingAsk = p
	e.runState.Awaiting = true
}

// askWasCancelled / markAskCancelled / clearAskCancelled 维护"本轮已取消过
// 弹框"的抑制位：取消后模型再追问时不再弹框，直接闭环。
func (e *Engine) askWasCancelled() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return (*e).askCancelled
}

func (e *Engine) markAskCancelled() {
	e.mu.Lock()
	(*e).askCancelled = true
	e.mu.Unlock()
}

func (e *Engine) clearAskCancelled() {
	e.mu.Lock()
	(*e).askCancelled = false
	e.mu.Unlock()
}
