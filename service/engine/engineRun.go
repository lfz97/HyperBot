package engine

import (
	"context"
	"fmt"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

type AgentError struct {
	Error     error
	ErrorType string
}

// turn 执行一轮对话，支持自动重试退避与取消中断并在结束时复位状态。
func (e *Engine) turn(prompt string, reqID string) {
	// defer 确保框架异常或提前返回时正确复位运行状态
	defer (*e).endTurn()

	for {
		if e.consumeCancelRequested() {
			(*e).setNotice(NoticeCancelled, "")
			return
		}
		// 复用同一 reqID 重试，失败的 run 在 Run 返回错误前已注销
		err := e.agentRunOnce(context.Background(), prompt, reqID)
		if err == nil {
			// 取消后完成事件可能被已取消的 ctx 截断，需在此兜底消费取消标志
			if e.consumeCancelRequested() {
				(*e).setNotice(NoticeCancelled, "")
			}
			return
		}
		n, exhausted := (*e).retryFail()
		if exhausted {
			(*e).appendTyped("error", fmt.Sprintf("failed %d times in a row, auto-retry stopped. Check network/config and try again.", n))
			return
		}
		// 退避等待前写入提示，避免等待期间界面无反馈
		(*e).appendTyped("warn", fmt.Sprintf("retrying in %ds (attempt %d/%d)...", (*e).retryBackoff()/time.Second, n, (*e).retryLimit()))
		if !e.retrySleep((*e).retryBackoff()) {
			(*e).setNotice(NoticeCancelled, "")
			return
		}
		// 原 prompt 已在首次失败时入库，重试传空串以保持模型视图干净
		prompt = ""
	}
}

// retrySleep 按短周期轮询执行可中断的退避等待，被取消时返回 false。
func (e *Engine) retrySleep(d time.Duration) bool {
	const tick = 200 * time.Millisecond
	deadline := time.Now().Add(d)
	for {
		remain := time.Until(deadline)
		if remain <= 0 {
			return true
		}
		if e.consumeCancelRequested() {
			return false
		}
		if remain > tick {
			remain = tick
		}
		time.Sleep(remain)
	}
}

// agentRunOnce 执行单次 Runner.Run 并转发流式事件，返回 nil 表示完成或取消。
func (e *Engine) agentRunOnce(Ctx context.Context, userPrompt string, reqID string) *AgentError {
	eventChan, err := (*(*e).AgentRunner_p).Runner.Run(
		Ctx,
		e.config.snapshot().User.UserID,
		(*(*e).AgentRunner_p).SessionId,
		model.Message{
			Role:    model.RoleUser,
			Content: userPrompt,
		},
		agent.WithRequestID(reqID),
		agent.WithToolCallArgumentsJSONRepairEnabled(true),
		// 仅开启延迟诊断 span 供观测后端采集，不向事件流注入诊断事件
		agent.WithLatencyDiagnostics(true),
		agent.WithLatencyDiagnosticsEvents(false),
	)
	if err != nil {
		err = fmt.Errorf("AgentRunner.Run failed: %v", err)
		(*e).appendTyped("error", err.Error())
		return &AgentError{
			Error:     err,
			ErrorType: "RunError",
		}
	}

	for event := range eventChan {
		if event.Error != nil {
			if event.IsTerminalError() {
				err = fmt.Errorf("event returned TerminalError: %v", event.Error)
				(*e).appendTyped("error", err.Error())
				return &AgentError{
					Error:     err,
					ErrorType: "TerminalError",
				}
			}
			continue

		}
		if (*event).Response != nil && len((*(*event).Response).Choices) > 0 {

			(*e).retryRecharge() // 收到流式响应即重置连续失败计数
			for _, choice := range (*(*event).Response).Choices {

				(*e).emitChoice(choice, (*(*event).Response).IsPartial)
			}

		}
		if event.IsRunnerCompletion() {
			// RunOutcome 非空表示 run 被显式取消或超时
			if event.RunOutcome != nil {
				(*e).setNotice(NoticeCancelled, "")
			}
			break
		}

	}

	return nil

}
