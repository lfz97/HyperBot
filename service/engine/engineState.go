package engine

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"HyperBot/service/engine/config"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// clearRecords 清空消息日志并递增版本号以触发 UI 刷新。
func (e *Engine) clearRecords() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.records = []string{}
	e.version++
}

// appendRecord 追加已序列化的日志记录并递增版本号。
func (e *Engine) appendRecord(rawJSON string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.records = append(e.records, rawJSON)
	e.version++
}

// appendTyped 序列化并追加文本类型的日志记录。
func (e *Engine) appendTyped(typ, text string) {
	b, err := json.Marshal(struct {
		Type string `json:"type"`
		Text string `json:"text,omitempty"`
	}{typ, text})
	if err != nil {
		return
	}
	e.appendRecord(string(b))
}

// AppendSummary 追加一条上下文摘要记录。
func (e *Engine) AppendSummary(text string) { e.appendTyped(RecSummary, text) }

// wireRecord 定义消息日志的通用 JSON 结构。
type wireRecord struct {
	Type string         `json:"type"`
	Msg  *model.Message `json:"msg,omitempty"`
	Cmd  string         `json:"cmd,omitempty"`
}

// appendSlash 追加一条结构化 slash 记录：引擎只发布命令名，"/" 前缀与文案归 TUI。
func (e *Engine) appendSlash(cmd string) {
	b, err := json.Marshal(wireRecord{Type: RecSlash, Cmd: cmd})
	if err != nil {
		return
	}
	e.appendRecord(string(b))
}

func wireMsg(typ string, m model.Message) string {
	b, err := json.Marshal(wireRecord{Type: typ, Msg: &m})
	if err != nil {
		return ""
	}
	return string(b)
}

// isHiddenUserRecord 判断 user 消息是否为内部注入的图片标记，应向 UI 隐藏。
func isHiddenUserRecord(msg model.Message) bool {
	return msg.Role == model.RoleUser && IsViewMarker(msg.Content)
}

// emitChoice 将模型响应 choice 按流式或定稿形式写入消息日志。
func (e *Engine) emitChoice(choice model.Choice, isPartial bool) {
	if isHiddenUserRecord(choice.Message) {
		return
	}
	// reasoning 一律输出，不做展示过滤：实时与 /resume 重放共用同一条路径。
	var stream bool
	if cfg := e.config.snapshot(); cfg != nil {
		stream = cfg.Model.Stream
	}
	if stream {
		d := choice.Delta
		if d.Content != "" || d.ReasoningContent != "" || len(d.ToolCalls) != 0 || d.Role == "tool" {
			e.appendRecord(wireMsg(RecDelta, d))
		}
	}
	if !isPartial {
		m := choice.Message
		if strings.TrimSpace(m.Content) != "" || len(m.ToolCalls) != 0 || m.Role == "tool" {
			e.appendRecord(wireMsg(RecMessage, m))
		}
	}
}

// discardTrailingDeltas 移除尾部尚未定稿的流式 delta 记录（用于在途后台回复被拦截时回滚预览输出）。
func (e *Engine) discardTrailingDeltas() {
	e.mu.Lock()
	defer e.mu.Unlock()
	trimmed := len(e.records)
	for trimmed > 0 {
		var rec struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(e.records[trimmed-1]), &rec); err != nil || rec.Type != RecDelta {
			break
		}
		trimmed--
	}
	if trimmed == len(e.records) {
		return
	}
	e.records = e.records[:trimmed]
	e.version++
}

// setFatal 设置进程致命终态以通知 UI 渲染退出界面。
func (e *Engine) setFatal(text string) {
	e.mu.Lock()
	e.runState.Fatal = &Fatal{Text: text}
	e.mu.Unlock()
}

func (e *Engine) setNotice(kind, code string, params map[string]string) {
	e.setNoticeWithSource(kind, "", code, params)
}

func (e *Engine) setNoticeWithSource(kind, source, code string, params map[string]string) {
	e.mu.Lock()
	e.notice = notice{Kind: kind, Source: source, Code: code, Params: params, SetAt: time.Now()}
	e.mu.Unlock()
}

func (e *Engine) clearNoticeBySource(source string) {
	e.mu.Lock()
	if e.notice.Source == source {
		e.notice = notice{Kind: NoticeNone, SetAt: time.Now()}
	}
	e.mu.Unlock()
}

// setBootState 在同一临界区内成对更新启动状态与配置页预填值快照。
func (e *Engine) setBootState(state string, fields map[string]string) {
	e.mu.Lock()
	e.firstStartupFields = fields
	e.bootState = state
	e.mu.Unlock()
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

// setStartupInfo 写入启动横幅内容并标记横幅已就绪。
func (e *Engine) setStartupInfo(info StartupInfo) {
	e.mu.Lock()
	e.startup = info
	e.startupOK = true
	e.mu.Unlock()
}

func (e *Engine) setSkillItems(items []SkillItem) {
	e.mu.Lock()
	e.skills = append([]SkillItem(nil), items...)
	e.mu.Unlock()
}

// tryClaimRunning 原子检查并占用运行态槽位。
func (e *Engine) tryClaimRunning() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.runState.Running {
		return false
	}
	e.runState.Running = true
	return true
}

// beginTurn 原子占用运行态槽位并把 turn goroutine 登记到 WaitGroup。
// shuttingDown 置位后拒绝新 turn，保证 Shutdown 的 Wait 不会再遇到 Add。
func (e *Engine) beginTurn() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.shuttingDown || e.runState.Running {
		return false
	}
	e.runState.Running = true
	e.turnWG.Add(1)
	return true
}

// endTurn 在同一临界区内复位重试瞬态并释放运行态占用。
func (e *Engine) endTurn() {
	e.mu.Lock()
	e.retry.resetTransient()
	e.runState.Running = false
	e.mu.Unlock()
}

// consumeCancelRequested 读取并清除本轮的取消请求标记。
func (e *Engine) consumeCancelRequested() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	requested := e.retry.cancelRequested
	e.retry.cancelRequested = false
	return requested
}

// newTurnRetry 重置当前轮次的重试控制器。
func (e *Engine) newTurnRetry() {
	e.mu.Lock()
	e.retry = newRetryController(defaultErrorMaxTimes, defaultErrorSleepGap)
	e.mu.Unlock()
}

func (e *Engine) retryFail() (n int, exhausted bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.retry.fail()
}

func (e *Engine) retryRecharge() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.retry.recharge()
}

func (e *Engine) retryBackoff() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.retry.backoff()
}

func (e *Engine) retryLimit() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.retry.limit()
}

func (e *Engine) setCurRequestID(id string) {
	e.mu.Lock()
	e.curRequestID = id
	e.mu.Unlock()
}

// setRunCancel 记录当前 turn 的上下文取消函数，供 Interrupt/Shutdown 主动中断。
func (e *Engine) setRunCancel(cancel context.CancelFunc) {
	e.mu.Lock()
	e.runCancel = cancel
	e.mu.Unlock()
}

// clearRunCancel 在 turn 收尾时清空取消函数，避免后续误取消已结束的轮次。
func (e *Engine) clearRunCancel() {
	e.mu.Lock()
	e.runCancel = nil
	e.mu.Unlock()
}

func (e *Engine) curRequestIDSnapshot() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.curRequestID
}

func (e *Engine) isRunning() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.runState.Running
}
