package engine

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"HyperBot/service/engine/config"
	"github.com/google/uuid"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool/todo"
)

// record 是 Engine 内部使用的类型化 UI 记录；JSON 只在 EngineView 出口生成。
type record struct {
	typ  string
	msg  *model.Message
	text string
	cmd  string
}

// viewState 拥有所有可观察 UI 状态及其锁。
type viewState struct {
	mu sync.Mutex

	records []record
	version uint64
	fatal   *Fatal
	notice  notice

	bootState          string
	firstStartupFields map[string]string
	startup            StartupInfo
	startupOK          bool
	skills             []SkillItem

	// todo 快照由 todo_write 的 AfterTool 回调写入（读 invocation 的内存
	// session state），TUI 只读这份快照；dismissed 记录"全部完成后用户已
	// 提交新输入"时的清单快照，用于隐藏已完成的旧清单。
	todoItems     []todo.Item
	todoDismissed string
}

// cloneMessage 复制消息的可变容器；记录发布后按不可变对象处理。
func cloneMessage(m model.Message) model.Message {
	out := m
	out.ContentParts = append([]model.ContentPart(nil), m.ContentParts...)
	out.ToolCalls = append([]model.ToolCall(nil), m.ToolCalls...)
	for i := range out.ToolCalls {
		out.ToolCalls[i].Function.Arguments = append([]byte(nil), m.ToolCalls[i].Function.Arguments...)
		if m.ToolCalls[i].Index != nil {
			index := *m.ToolCalls[i].Index
			out.ToolCalls[i].Index = &index
		}
		if m.ToolCalls[i].ExtraFields != nil {
			out.ToolCalls[i].ExtraFields = make(map[string]any, len(m.ToolCalls[i].ExtraFields))
			for k, v := range m.ToolCalls[i].ExtraFields {
				out.ToolCalls[i].ExtraFields[k] = v
			}
		}
	}
	return out
}

func (v *viewState) clearRecords() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.records = []record{}
	v.version++
}

func (v *viewState) appendRecord(rec record) {
	if rec.msg != nil {
		m := cloneMessage(*rec.msg)
		rec.msg = &m
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.records = append(v.records, rec)
	v.version++
}

func (v *viewState) appendTyped(typ, text string) {
	v.appendRecord(record{typ: typ, text: text})
}

// AppendSummary 接收摘要器生成的上下文摘要。
func (v *viewState) AppendSummary(text string) { v.appendTyped(RecSummary, text) }

func (v *viewState) appendMessage(typ string, msg model.Message) {
	v.appendRecord(record{typ: typ, msg: &msg})
}

// appendSlash 追加 slash 记录：引擎只发布命令名，"/" 前缀与文案归 TUI。
func (v *viewState) appendSlash(cmd string) {
	v.appendRecord(record{typ: RecSlash, cmd: cmd})
}

func (v *viewState) recordsSnapshot() []record {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]record(nil), v.records...)
}

func (v *viewState) currentVersion() uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.version
}

// isHiddenUserRecord 判断 user 消息是否为内部注入的图片标记，应向 UI 隐藏。
func isHiddenUserRecord(msg model.Message) bool {
	return msg.Role == model.RoleUser && IsViewMarker(msg.Content)
}

// emitChoice 将模型响应 choice 按流式或定稿形式写入消息日志。
func (v *viewState) emitChoice(choice model.Choice, isPartial, stream bool) {
	if isHiddenUserRecord(choice.Message) {
		return
	}
	// reasoning 一律输出，不做展示过滤：实时与 /resume 重放共用同一条路径。
	if stream {
		d := choice.Delta
		if d.Content != "" || d.ReasoningContent != "" || len(d.ToolCalls) != 0 || d.Role == model.RoleTool {
			v.appendMessage(RecDelta, d)
		}
	}
	if !isPartial {
		m := choice.Message
		if strings.TrimSpace(m.Content) != "" || len(m.ToolCalls) != 0 || m.Role == model.RoleTool {
			v.appendMessage(RecMessage, m)
		}
	}
}

// discardTrailingDeltas 移除尾部尚未定稿的流式 delta 记录。
func (v *viewState) discardTrailingDeltas() {
	v.mu.Lock()
	defer v.mu.Unlock()
	trimmed := len(v.records)
	for trimmed > 0 && v.records[trimmed-1].typ == RecDelta {
		trimmed--
	}
	if trimmed == len(v.records) {
		return
	}
	v.records = v.records[:trimmed]
	v.version++
}

func (v *viewState) setFatal(text string) {
	v.mu.Lock()
	v.fatal = &Fatal{Text: text}
	v.mu.Unlock()
}

func (v *viewState) fatalSnapshot() *Fatal {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.fatal
}

func (v *viewState) noticeSnapshot() notice {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.notice
}

func (v *viewState) setNotice(kind, code string, params map[string]string) {
	v.setNoticeWithSource(kind, "", code, params)
}

func (v *viewState) setNoticeWithSource(kind, source, code string, params map[string]string) {
	v.mu.Lock()
	v.notice = notice{Kind: kind, Source: source, Code: code, Params: params, SetAt: time.Now()}
	v.mu.Unlock()
}

func (v *viewState) clearNoticeBySource(source string) {
	v.mu.Lock()
	if v.notice.Source == source {
		v.notice = notice{Kind: NoticeNone, SetAt: time.Now()}
	}
	v.mu.Unlock()
}

// setBootState 在同一临界区内成对更新启动状态与配置页预填值快照。
func (v *viewState) setBootState(state string, fields map[string]string) {
	v.mu.Lock()
	v.firstStartupFields = fields
	v.bootState = state
	v.mu.Unlock()
}

func (v *viewState) bootStateSnapshot() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.bootState
}

func (v *viewState) firstStartupSnapshot() (string, map[string]string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.bootState, v.firstStartupFields
}

// templateModelFields 提取模型配置的预填字段映射（键集需与 modelFormKeys 一致）。
func templateModelFields(m config.Model) map[string]string {
	return map[string]string{
		"model":   m.Model,
		"baseurl": m.BaseURL,
		"apikey":  m.APIKey,
		"apitype": m.APIType,
	}
}

func (v *viewState) setStartupInfo(info StartupInfo) {
	v.mu.Lock()
	v.startup = info
	v.startupOK = true
	v.mu.Unlock()
}

func (v *viewState) startupSnapshot() (StartupInfo, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.startup, v.startupOK
}

func (v *viewState) setSkillItems(items []SkillItem) {
	v.mu.Lock()
	v.skills = append([]SkillItem(nil), items...)
	v.mu.Unlock()
}

func (v *viewState) skillsSnapshot() []SkillItem {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.skills
}

// storeTodoSnapshot 写入 todo_write 的 AfterTool 快照（读 invocation 的
// 内存 session state）；新的写入会解除上一轮"已完成隐藏"的状态。
func (v *viewState) storeTodoSnapshot(items []todo.Item) {
	v.mu.Lock()
	v.todoItems = append([]todo.Item(nil), items...)
	v.todoDismissed = ""
	v.mu.Unlock()
}

// resetTodoSnapshot 在新建/切换会话时替换快照，items 为 nil 表示清空。
func (v *viewState) resetTodoSnapshot(items []todo.Item) {
	v.storeTodoSnapshot(items)
}

// todoSnapshot 返回当前清单与用户已确认隐藏的快照。
func (v *viewState) todoSnapshot() ([]todo.Item, string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]todo.Item(nil), v.todoItems...), v.todoDismissed
}

// requestTodoDismiss 在用户提交新输入时将"全部完成"的当前快照标记为隐藏。
// 只影响展示、不改 session：模型侧看到的清单状态不受展示策略影响。
func (v *viewState) requestTodoDismiss() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.todoItems) == 0 || !allTodosCompleted(v.todoItems) {
		return
	}
	if b, err := json.Marshal(v.todoItems); err == nil {
		v.todoDismissed = string(b)
	}
}

// turn 是一轮对话的全部可变状态：请求 ID、可取消上下文与重试控制器。
type turn struct {
	reqID  string
	ctx    context.Context
	cancel context.CancelFunc

	// retryMu 只保护 retry：轮次执行 goroutine 与 Interrupt/Shutdown 并发访问。
	retryMu sync.Mutex
	retry   retryController
}

func newTurn() *turn {
	ctx, cancel := context.WithCancel(context.Background())
	return &turn{
		reqID:  uuid.NewString(),
		ctx:    ctx,
		cancel: cancel,
		retry:  newRetryController(defaultErrorMaxTimes, defaultErrorSleepGap),
	}
}

// requestCancel 置位取消意图，供 runTurn 在边界处消费。
func (t *turn) requestCancel() {
	t.retryMu.Lock()
	t.retry.cancelRequested = true
	t.retryMu.Unlock()
}

func (t *turn) consumeCancelRequested() bool {
	t.retryMu.Lock()
	defer t.retryMu.Unlock()
	requested := t.retry.cancelRequested
	t.retry.cancelRequested = false
	return requested
}

func (t *turn) retryFail() (n int, exhausted bool) {
	t.retryMu.Lock()
	defer t.retryMu.Unlock()
	return t.retry.fail()
}

func (t *turn) retryRecharge() {
	t.retryMu.Lock()
	defer t.retryMu.Unlock()
	t.retry.recharge()
}

func (t *turn) retryBackoff() time.Duration {
	t.retryMu.Lock()
	defer t.retryMu.Unlock()
	return t.retry.backoff()
}

func (t *turn) retryLimit() int {
	t.retryMu.Lock()
	defer t.retryMu.Unlock()
	return t.retry.limit()
}

// turnManager 只登记在途轮次与 goroutine 生命周期，不持有运行时与视图。
type turnManager struct {
	mu           sync.Mutex
	wg           sync.WaitGroup
	sessionOpWG  sync.WaitGroup // 跟踪在途会话变更（/resume 切换等），供 Shutdown 等待其退出
	shuttingDown bool
	curTurn      *turn
	sessionOp    bool // 受 mu 保护；/resume 切换、/new、/clear、/goal 持有期间拒绝新 turn 与其它会话变更
}

// begin 原子创建并发布新一轮状态，同时把 turn goroutine 登记到 WaitGroup。
// sessionOp 持有期间拒绝新 turn，避免 run 与会话变更并发改写 SessionId/records。
func (m *turnManager) begin() (*turn, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shuttingDown || m.curTurn != nil || m.sessionOp {
		return nil, false
	}
	// Interrupt 看到的要么是空闲态、要么是完整轮次状态。
	t := newTurn()
	m.curTurn = t
	m.wg.Add(1)
	return t, true
}

// beginSessionOp 原子占用会话变更槽位（/resume 切换、/new、/clear、/goal）。
// 运行中的 turn 或另一次会话变更持有时返回 false；调用方负责 endSessionOp。
// 用占用而不是"先检查后修改"，避免 TUI 主线程与 /resume 的 cmd goroutine
// 同时通过空闲检查后并发改写 SessionId/records。
func (m *turnManager) beginSessionOp() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shuttingDown || m.curTurn != nil || m.sessionOp {
		return false
	}
	m.sessionOp = true
	m.sessionOpWG.Add(1)
	return true
}

func (m *turnManager) endSessionOp() {
	m.mu.Lock()
	m.sessionOp = false
	m.sessionOpWG.Done()
	m.mu.Unlock()
}

// finish 摘除本轮状态、释放上下文并结束 goroutine 登记；cancel 幂等。
func (m *turnManager) finish(t *turn) {
	m.mu.Lock()
	if m.curTurn == t {
		m.curTurn = nil
	}
	m.mu.Unlock()
	t.cancel()
	m.wg.Done()
}

// interrupt 标记取消意图并取消本轮上下文；空闲时返回 nil。
func (m *turnManager) interrupt() *turn {
	m.mu.Lock()
	t := m.curTurn
	m.mu.Unlock()
	if t == nil {
		return nil
	}
	t.requestCancel()
	t.cancel()
	return t
}

func (m *turnManager) requestID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.curTurn == nil {
		return ""
	}
	return m.curTurn.reqID
}

func (m *turnManager) isRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.curTurn != nil
}

func (m *turnManager) beginShutdown() {
	m.mu.Lock()
	m.shuttingDown = true
	m.mu.Unlock()
}

// wait 等待在途 turn goroutine 全部退出，超过 d 返回 false。
func (m *turnManager) wait(d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// waitSessionOps 等待在途会话变更全部退出，超过 d 返回 false。
func (m *turnManager) waitSessionOps(d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		m.sessionOpWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}
