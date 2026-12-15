package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

type runOnceStatus int

const (
	runOnceCompleted runOnceStatus = iota
	runOnceCancelled
	runOnceFailed
)

// RunTurn 同步执行一轮对话：先刷新技能，再驱动单轮 run 与可中断的失败重试。
// 支持多用户与多会话并发执行；同会话串行与运行期门禁由上层（Gateway）控制。
func (e *Engine) RunTurn(ctx context.Context, req TurnRequest) TurnOutcome {
	userID := strings.TrimSpace(req.UserID)
	if userID == "" {
		e.runtime.sink.emitTyped(EventScope{SessionID: strings.TrimSpace(req.SessionID), RequestID: req.RequestID}, RecError, "AgentRunner.Run failed: user id is required")
		return TurnOutcomeFailed
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		e.runtime.sink.emitTyped(EventScope{UserID: userID, RequestID: req.RequestID}, RecError, "AgentRunner.Run failed: session id is required")
		return TurnOutcomeFailed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return TurnOutcomeCancelled
	}

	ar, ok := e.runs.begin(ctx, req.RequestID)
	if !ok {
		return TurnOutcomeFailed
	}
	defer func() {
		e.runtime.viewSteer.clear(ar.reqID)
		e.runs.finish(ar)
	}()

	scope := EventScope{
		UserID:    userID,
		SessionID: sessionID,
		RequestID: ar.reqID,
	}

	if e.prepare != nil {
		if err := e.prepare(ar.ctx); err != nil {
			if ar.ctx.Err() != nil || ar.consumeCancelRequested() {
				return TurnOutcomeCancelled
			}
			// prepare 失败时用户消息尚未入库，直接结束本轮；重试空 prompt 会丢输入。
			e.runtime.sink.emitTyped(scope, RecError, fmt.Sprintf("runtime prepare failed: %v", err))
			return TurnOutcomeFailed
		}
	}

	prompt := req.Prompt
	for {
		if ar.consumeCancelRequested() || ar.ctx.Err() != nil {
			return TurnOutcomeCancelled
		}
		// 复用同一 reqID 重试，失败的 run 在 Run 返回错误前已注销。
		switch e.agentRunOnce(ar, scope, prompt) {
		case runOnceCancelled:
			return TurnOutcomeCancelled
		case runOnceCompleted:
			// 取消后完成事件可能被已取消的 ctx 截断，需在此兜底消费取消标志。
			if ar.consumeCancelRequested() || ar.ctx.Err() != nil {
				return TurnOutcomeCancelled
			}
			return TurnOutcomeCompleted
		case runOnceFailed:
		}

		n, exhausted := ar.retryFail()
		if exhausted {
			e.runtime.sink.emitTyped(scope, RecError, fmt.Sprintf("failed %d times in a row, auto-retry stopped. Check network/config and try again.", n))
			return TurnOutcomeFailed
		}
		backoff := ar.retryBackoff()
		e.runtime.sink.emitTyped(scope, RecWarn, fmt.Sprintf("retrying in %ds (attempt %d/%d)...", backoff/time.Second, n, ar.retryLimit()))
		if !e.retrySleep(ar, backoff) {
			return TurnOutcomeCancelled
		}
		// 原 prompt 已在首次失败时入库，重试传空串以保持模型视图干净。
		prompt = ""
	}
}

// Cancel 按 requestID 取消在途运行，空闲或找不到对应运行返回 false。
func (e *Engine) Cancel(requestID string) bool {
	ar := e.runs.cancel(requestID)
	if ar == nil {
		return false
	}
	if runner := e.runtime.agentRunner; runner != nil && runner.Runner != nil {
		runner.Runner.Cancel(ar.reqID)
	}
	return true
}

// retrySleep 按短周期轮询执行可中断的退避等待，被取消时返回 false。
func (e *Engine) retrySleep(ar *activeRun, d time.Duration) bool {
	const tick = 200 * time.Millisecond
	deadline := time.Now().Add(d)
	for {
		if ar.consumeCancelRequested() || ar.ctx.Err() != nil {
			return false
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return true
		}
		if remain > tick {
			remain = tick
		}
		select {
		case <-ar.ctx.Done():
			return false
		case <-time.After(remain):
		}
	}
}

// agentRunOnce 执行单次 Runner.Run 并通过 EngineSink 转发清洗后的流式/定稿事件。
func (e *Engine) agentRunOnce(ar *activeRun, scope EventScope, userPrompt string) runOnceStatus {
	runner := e.runtime.agentRunner
	if runner == nil || runner.Runner == nil {
		e.runtime.sink.emitTyped(scope, RecError, "AgentRunner.Run failed: runner is not ready")
		return runOnceFailed
	}
	eventChan, err := runner.Runner.Run(
		ar.ctx,
		scope.UserID,
		scope.SessionID,
		model.Message{
			Role:    model.RoleUser,
			Content: userPrompt,
		},
		agent.WithRequestID(ar.reqID),
		agent.WithToolCallArgumentsJSONRepairEnabled(true),
		agent.WithLatencyDiagnostics(true),
		agent.WithLatencyDiagnosticsEvents(false),
	)
	if err != nil {
		if ar.ctx.Err() != nil || ar.consumeCancelRequested() {
			return runOnceCancelled
		}
		e.runtime.sink.emitTyped(scope, RecError, fmt.Sprintf("AgentRunner.Run failed: %v", err))
		return runOnceFailed
	}

	outcomeCancelled := false
	for event := range eventChan {
		if event == nil {
			continue
		}
		if event.Error != nil {
			if ar.ctx.Err() != nil {
				continue
			}
			if event.IsTerminalError() {
				e.runtime.sink.emitTyped(scope, RecError, fmt.Sprintf("event returned TerminalError: %v", event.Error))
				return runOnceFailed
			}
			log.Warnf("non-terminal event error (reqID=%s): %v", ar.reqID, event.Error)
			continue
		}
		if event.Response != nil && len(event.Response.Choices) > 0 {
			ar.retryRecharge() // 收到流式响应即重置连续失败计数
			for _, choice := range event.Response.Choices {
				e.emitChoice(scope, choice, event.Response.IsPartial)
			}
		}
		if event.IsRunnerCompletion() {
			if event.RunOutcome != nil {
				outcomeCancelled = true
			}
			break
		}
	}
	if outcomeCancelled {
		return runOnceCancelled
	}
	return runOnceCompleted
}

func (e *Engine) emitChoice(scope EventScope, choice model.Choice, isPartial bool) {
	stream := false
	if cfg := e.runtime.config.snapshot(); cfg != nil {
		stream = cfg.Model.Stream
	}
	e.runtime.sink.emitChoice(scope, choice, isPartial, stream)
}
