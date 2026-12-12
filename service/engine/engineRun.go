package engine

import (
	"fmt"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

// submit 在空闲时提交用户输入并异步启动一轮对话。
func (e *Engine) submit(line string) bool {
	if strings.TrimSpace(line) == "" {
		return false
	}
	t, ok := e.turns.begin()
	if !ok {
		return false
	}
	e.view.appendTyped(RecUser, line)
	e.view.requestTodoDismiss()
	go func() {
		defer e.turns.finish(t)
		e.runTurn(t, line)
	}()
	return true
}

// interrupt 记录取消意图，同时取消整轮 context 与当前活跃 run。
func (e *Engine) interrupt() bool {
	t := e.turns.interrupt()
	if t == nil {
		return false
	}
	if runner := e.runtime.agentRunner; runner != nil && runner.Runner != nil {
		runner.Runner.Cancel(t.reqID)
	}
	return true
}

// runTurn 先执行一次运行时刷新，再驱动单轮 run 与可中断的失败重试。
func (e *Engine) runTurn(t *turn, prompt string) {
	if e.prepare != nil {
		if err := e.prepare(t.ctx); err != nil {
			if t.ctx.Err() != nil {
				e.view.setNotice(NoticeCancelled, "", nil)
				return
			}
			// prepare 失败时用户消息尚未入库，直接结束本轮；重试空 prompt 会丢输入。
			e.view.appendTyped(RecError, fmt.Sprintf("runtime prepare failed: %v", err))
			return
		}
	}

	for {
		if t.consumeCancelRequested() {
			e.view.setNotice(NoticeCancelled, "", nil)
			return
		}
		// 复用同一 reqID 重试，失败的 run 在 Run 返回错误前已注销。
		if e.agentRunOnce(t, prompt) {
			// 取消后完成事件可能被已取消的 ctx 截断，需在此兜底消费取消标志。
			if t.consumeCancelRequested() {
				e.view.setNotice(NoticeCancelled, "", nil)
			}
			return
		}
		n, exhausted := t.retryFail()
		if exhausted {
			e.view.appendTyped(RecError, fmt.Sprintf("failed %d times in a row, auto-retry stopped. Check network/config and try again.", n))
			return
		}
		backoff := t.retryBackoff()
		e.view.appendTyped(RecWarn, fmt.Sprintf("retrying in %ds (attempt %d/%d)...", backoff/time.Second, n, t.retryLimit()))
		if !e.retrySleep(t, backoff) {
			e.view.setNotice(NoticeCancelled, "", nil)
			return
		}
		// 原 prompt 已在首次失败时入库，重试传空串以保持模型视图干净。
		prompt = ""
	}
}

// retrySleep 按短周期轮询执行可中断的退避等待，被取消时返回 false。
func (e *Engine) retrySleep(t *turn, d time.Duration) bool {
	const tick = 200 * time.Millisecond
	deadline := time.Now().Add(d)
	for {
		remain := time.Until(deadline)
		if remain <= 0 {
			return true
		}
		if t.consumeCancelRequested() {
			return false
		}
		if remain > tick {
			remain = tick
		}
		time.Sleep(remain)
	}
}

// agentRunOnce 执行单次 Runner.Run 并转发流式事件。
func (e *Engine) agentRunOnce(t *turn, userPrompt string) bool {
	runner := e.runtime.agentRunner
	if runner == nil || runner.Runner == nil {
		e.view.appendTyped(RecError, "AgentRunner.Run failed: runner is not ready")
		return false
	}
	userID := ""
	if cfg := e.runtime.config.snapshot(); cfg != nil {
		userID = cfg.User.UserID
	}
	eventChan, err := runner.Runner.Run(
		t.ctx,
		userID,
		runner.SessionID(),
		model.Message{
			Role:    model.RoleUser,
			Content: userPrompt,
		},
		agent.WithRequestID(t.reqID),
		agent.WithToolCallArgumentsJSONRepairEnabled(true),
		agent.WithLatencyDiagnostics(true),
		agent.WithLatencyDiagnosticsEvents(false),
	)
	if err != nil {
		if t.ctx.Err() != nil {
			return true
		}
		e.view.appendTyped(RecError, fmt.Sprintf("AgentRunner.Run failed: %v", err))
		return false
	}

	for event := range eventChan {
		if event.Error != nil {
			if t.ctx.Err() != nil {
				continue
			}
			if event.IsTerminalError() {
				e.view.appendTyped(RecError, fmt.Sprintf("event returned TerminalError: %v", event.Error))
				return false
			}
			log.Warnf("non-terminal event error (reqID=%s): %v", t.reqID, event.Error)
			continue
		}
		if event.Response != nil && len(event.Response.Choices) > 0 {
			t.retryRecharge() // 收到流式响应即重置连续失败计数
			for _, choice := range event.Response.Choices {
				e.emitChoice(choice, event.Response.IsPartial)
			}
		}
		if event.IsRunnerCompletion() {
			if event.RunOutcome != nil {
				e.view.setNotice(NoticeCancelled, "", nil)
			}
			break
		}
	}
	return true
}

func (e *Engine) emitChoice(choice model.Choice, isPartial bool) {
	stream := false
	if cfg := e.runtime.config.snapshot(); cfg != nil {
		stream = cfg.Model.Stream
	}
	e.view.emitChoice(choice, isPartial, stream)
}
