package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"HyperBot/service/logx"

	"github.com/cenkalti/backoff/v5"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/log"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	defaultErrorMaxTimes = 3
	defaultErrorSleepGap = 3 * time.Second
)

type runOnceStatus int

const (
	runOnceCompleted runOnceStatus = iota
	runOnceCancelled
	runOnceFailed
)

// RunTurn 同步执行一轮对话与可中断的失败重试。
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
	if e.runtime.agentRunner == nil {
		e.runtime.sink.emitTyped(EventScope{UserID: userID, SessionID: sessionID, RequestID: req.RequestID}, RecError, "AgentRunner.Run failed: runner is not ready")
		return TurnOutcomeFailed
	}

	ctx = e.runtime.agentContext(ctx)
	ar, ok := e.runs.begin(ctx, req.RequestID)
	if !ok {
		return TurnOutcomeFailed
	}
	defer func() {
		e.runtime.viewSteer.clear(ar.requestID)
		e.runs.finish(ar)
	}()

	scope := EventScope{
		UserID:    userID,
		SessionID: sessionID,
		RequestID: ar.requestID,
	}

	agentLog := logx.Agent(e.runtime.agentID)
	started := time.Now()
	agentLog.Infof("turn started: req_id=%s user=%s session=%s", ar.requestID, userID, sessionID)

	baseGap := e.errorSleepGap()
	bo := backoff.NewExponentialBackOff()
	bo.InitialInterval = baseGap
	bo.MaxInterval = max(baseGap*8, 30*time.Second)
	bo.RandomizationFactor = 0.25
	bo.Reset()

	prompt := req.Prompt
	streak := 0
	lastErr := ""
	for {
		if ar.ctx.Err() != nil {
			agentLog.Infof("turn cancelled: req_id=%s duration=%s", ar.requestID, time.Since(started).Round(time.Millisecond))
			return TurnOutcomeCancelled
		}
		// 复用同一 requestID 重试，失败的 run 在 Run 返回错误前已注销。
		status, persisted, errDetail := e.agentRunOnce(ar, scope, prompt, &streak, bo)
		switch status {
		case runOnceCancelled:
			agentLog.Infof("turn cancelled: req_id=%s duration=%s", ar.requestID, time.Since(started).Round(time.Millisecond))
			return TurnOutcomeCancelled
		case runOnceCompleted:
			if ar.ctx.Err() != nil {
				agentLog.Infof("turn cancelled: req_id=%s duration=%s", ar.requestID, time.Since(started).Round(time.Millisecond))
				return TurnOutcomeCancelled
			}
			agentLog.Infof("turn completed: req_id=%s duration=%s", ar.requestID, time.Since(started).Round(time.Millisecond))
			return TurnOutcomeCompleted
		case runOnceFailed:
			if errDetail != "" {
				lastErr = errDetail
			}
			e.runtime.sink.restoreSteer(scope)
			e.runtime.sink.restoreWorkerEvents(scope)
		}

		streak++
		if streak >= defaultErrorMaxTimes {
			agentLog.Errorf("turn failed after %d retries: req_id=%s duration=%s", streak, ar.requestID, time.Since(started).Round(time.Millisecond))
			msg := fmt.Sprintf("failed %d times in a row, auto-retry stopped. Check network/config and try again.", streak)
			if lastErr != "" {
				msg = fmt.Sprintf("failed %d times in a row, auto-retry stopped (last error: %s). Check network/config and try again.", streak, lastErr)
			}
			e.runtime.sink.emitTyped(scope, RecError, msg)
			return TurnOutcomeFailed
		}
		delay := bo.NextBackOff()
		if delay == backoff.Stop {
			delay = bo.MaxInterval
		}
		rounded := delay.Round(100 * time.Millisecond)
		agentLog.Warnf("turn retrying: req_id=%s attempt=%d/%d backoff=%s", ar.requestID, streak, defaultErrorMaxTimes, rounded)
		e.runtime.sink.emitTyped(scope, RecWarn, fmt.Sprintf("retrying in %s (attempt %d/%d)...", rounded, streak, defaultErrorMaxTimes))
		if !e.retrySleep(ar, delay) {
			agentLog.Infof("turn cancelled during backoff: req_id=%s duration=%s", ar.requestID, time.Since(started).Round(time.Millisecond))
			return TurnOutcomeCancelled
		}
		// 仅当 Runner.Run 已成功启动（原 prompt 已入库）时重试才传空串以保持模型视图干净。
		if persisted {
			prompt = ""
		}
	}
}

func (e *Engine) errorSleepGap() time.Duration {
	if e.retryGap > 0 {
		return e.retryGap
	}
	return defaultErrorSleepGap
}

// Cancel 按 requestID 取消在途运行，空闲或找不到对应运行返回 false。
func (e *Engine) Cancel(requestID string) bool {
	ar := e.runs.cancel(requestID)
	if ar == nil {
		return false
	}
	if r := e.runtime.agentRunner; r != nil {
		r.Cancel(ar.requestID)
	}
	return true
}

// retrySleep 执行可中断的退避等待，被取消时返回 false。
func (e *Engine) retrySleep(ar *activeRun, d time.Duration) bool {
	if ar.ctx.Err() != nil {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ar.ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// agentRunOnce 执行单次 Runner.Run 并通过 EngineSink 转发清洗后的流式/定稿事件；
// 第二个返回值表示 Runner.Run 是否已成功启动（即 userPrompt 是否已入库），第三个返回值携带本次失败的底层错误详情。
func (e *Engine) agentRunOnce(ar *activeRun, scope EventScope, userPrompt string, streak *int, bo *backoff.ExponentialBackOff) (runOnceStatus, bool, string) {
	r := e.runtime.agentRunner
	if r == nil {
		e.runtime.sink.emitTyped(scope, RecError, "AgentRunner.Run failed: runner is not ready")
		return runOnceFailed, false, "runner is not ready"
	}
	eventChan, err := r.Run(
		ar.ctx,
		scope.UserID,
		scope.SessionID,
		model.Message{
			Role:    model.RoleUser,
			Content: userPrompt,
		},
		agent.WithRequestID(ar.requestID),
		agent.WithToolCallArgumentsJSONRepairEnabled(true),
		agent.WithLatencyDiagnostics(true),
		agent.WithLatencyDiagnosticsEvents(false),
	)
	if err != nil {
		if ar.ctx.Err() != nil {
			return runOnceCancelled, false, ""
		}
		log.WarnfContext(ar.ctx, "AgentRunner.Run failed (req_id=%s): %v", ar.requestID, err)
		e.runtime.sink.emitTyped(scope, RecError, fmt.Sprintf("AgentRunner.Run failed: %v", err))
		return runOnceFailed, false, err.Error()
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
				log.WarnfContext(ar.ctx, "terminal event error (req_id=%s): %v", ar.requestID, event.Error)
				e.runtime.sink.emitTyped(scope, RecError, fmt.Sprintf("event returned TerminalError: %v", event.Error))
				return runOnceFailed, true, fmt.Sprint(event.Error)
			}
			log.WarnfContext(ar.ctx, "non-terminal event error (req_id=%s): %v", ar.requestID, event.Error)
			continue
		}
		if event.Response != nil && len(event.Response.Choices) > 0 {
			steerEvt := isSteerConsumedEvent(event)
			if !steerEvt && !event.Response.IsPartial {
				*streak = 0 // 仅收到定稿的非流式分片响应时重置连续失败计数与退避，避免 partial chunk 掩盖 AfterModel 或流中断失败
				if bo != nil {
					bo.Reset()
				}
			}
			for _, choice := range event.Response.Choices {
				e.emitChoice(scope, choice, event.Response.IsPartial)
				if steerEvt && !event.Response.IsPartial && choice.Message.Role == model.RoleUser {
					ack := ParseUserMessage(choice.Message.Content).Ack
					if ack&SteerAckUser != 0 {
						e.runtime.sink.emitSteerConsumed(scope)
					}
					if ack&SteerAckWorker != 0 {
						e.runtime.sink.emitWorkerEventsConsumed(scope)
					}
				}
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
		return runOnceCancelled, true, ""
	}
	return runOnceCompleted, true, ""
}

func (e *Engine) emitChoice(scope EventScope, choice model.Choice, isPartial bool) {
	stream := false
	if cfg := e.runtime.config.Load(); cfg != nil {
		stream = cfg.Model.Stream
	}
	e.runtime.sink.emitChoice(scope, choice, isPartial, stream)
}
