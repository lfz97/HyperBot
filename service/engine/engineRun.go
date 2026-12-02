package engine

import (
	"context"
	"fmt"
	"time"

	"HyperBot/service/engine/tools/viewimage"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// ---------- 一轮对话 ----------

type AgentError struct {
	Error     error
	ErrorType string
}

// runResult 归一化一次 runner 调用的结果。两个字段相互独立：err 非 nil 时
// viewCalls 也可能非空——runner 可能已经落盘 assistant(tool_calls) 后才报错，
// 这些调用仍需补 tool 结果（或续跑），不能因为失败就丢弃。
type runResult struct {
	viewCalls []pendingViewCall
	err       *AgentError
}

// turn 跑一轮对话：调 runner 流式执行，失败时按重试控制器自动重试（干净重放 + 退避）；
// 预算耗尽则交还用户，等下一次输入充值。中断（Esc→Interrupt）不充值：已注册的 run
// 由 runner.Cancel 立即终止；注册表空窗（退避间隙）的取消意图由 retry.cancelRequested
// 在退避 tick / Run 边界生效（见 uistate.go Interrupt 与 retry_controller.go）。
// 占坑（running）与 requestID 记账均由 SubmitInput 同步完成，这里只负责执行与收尾。
func (e *Engine) turn(prompt string, reqID string) {
	// defer 复位是 panic 安全：runOnce 跑的是框架代码，panic 时指示器不能永远转下去。
	// endTurn 单临界区清 retry 瞬态+running 的理由见其注释。
	defer (*e).endTurn()

	vision := e.config.snapshot().Model.Vision
	message := model.Message{Role: model.RoleUser, Content: prompt}
	var cont *viewContinuation
	viewRounds := 0

	for {
		if e.consumeCancelRequested() {
			// 取消意图兑现（Run 边界消费点）：覆盖退避结束后的下轮重试
			// 与注册表空窗的 Esc。负载场景分析见 retry_controller.go。
			e.closeViewContinuation(context.Background(), cont)
			(*e).setNotice(NoticeCancelled, "")
			return
		}
		// reqID 请求粒度（SubmitInput 铸造，错误重试沿用）：失败的 run 在 Run
		// 返回错误前已注销，同 ID 复用无冲突；极端竞速撞上上一轮收尾的
		// "already running" 会走错误预算自愈（退避 3s 远大于收尾时长）。
		result := e.agentRunOnce(context.Background(), message, reqID, cont)
		if result.err == nil { //正常结束，或被用户取消
			// 取消的提示兜底：完成事件（RunOutcome）的投递会被已取消的 ctx
			// 掐断（框架 EmitEventWithTimeout 在 ctx done 后丢事件，实测 WARN
			// 可见），runOnce 里的 RunOutcome 检测因此不可靠。Interrupt 置位的
			// cancelRequested 是取消意图的可靠记账，在成功分支消费它：
			// run 被取消 → 此刻必然残留 true；正常完成 → 无残留不误报。
			if e.consumeCancelRequested() {
				e.closeViewCalls(context.Background(), result.viewCalls)
				e.closeViewContinuation(context.Background(), cont)
				(*e).setNotice(NoticeCancelled, "")
				return
			}
			if len(result.viewCalls) == 0 {
				return
			}
			// 模型调用了 view：本次 run 以 assistant(tool_calls) 结束后被框架
			// 主动终止。补齐 tool 结果和图片，再发起续跑。
			if !vision {
				e.closeViewCalls(context.Background(), result.viewCalls)
				return
			}
			viewRounds++
			if viewRounds > maxViewRounds {
				e.closeViewCalls(context.Background(), result.viewCalls)
				(*e).appendTyped(RecWarn, fmt.Sprintf("view: stopped after %d consecutive image rounds", maxViewRounds))
				return
			}
			cont = e.newViewContinuation(result.viewCalls)
			e.recordViewContinuation(cont)
			message = model.Message{Role: model.RoleUser}
			continue
		}
		n, exhausted := (*e).retryFail()
		if exhausted {
			// 放弃自动重试前收尾 view：失败 run 里已经落盘的 assistant(tool_calls)
			// 必须补上 tool 结果，否则下一轮模型请求会因悬空调用失败。
			e.closeViewCalls(context.Background(), result.viewCalls)
			e.closeViewContinuation(context.Background(), cont)
			// 放弃自动重试，把控制权交还用户：SubmitInput 回到可占坑状态，下一次提交
			// 用户输入时充值。预算不在这里充值——耗尽只可能由零输出失败触发。
			(*e).appendTyped("error", fmt.Sprintf("failed %d times in a row, auto-retry stopped. Check network/config and try again.", n))
			return
		}
		// 失败前模型已经发出 view 调用：先补齐新的续跑，再走重试。
		// 旧续跑若未落盘完整，也在这里补 tool 结果，避免被新计划覆盖后悬空。
		if len(result.viewCalls) > 0 {
			e.closeViewContinuation(context.Background(), cont)
			if !vision || viewRounds >= maxViewRounds {
				e.closeViewCalls(context.Background(), result.viewCalls)
			} else {
				viewRounds++
				cont = e.newViewContinuation(result.viewCalls)
				e.recordViewContinuation(cont)
			}
			// 本批调用已收尾或已并入 cont：后续取消只走 closeViewContinuation，
			// 避免同一批调用被补两次 tool 结果。
			result.viewCalls = nil
		}
		// 必须在 Sleep 之前打：sleep 期间引擎不收输入，用户需要知道程序在等什么。
		(*e).appendTyped("warn", fmt.Sprintf("retrying in %ds (attempt %d/%d)...", (*e).retryBackoff()/time.Second, n, (*e).retryLimit()))
		// 退避可中断：以 tick 粒度响应取消意图（Esc 在退避里的生效延迟
		// 从"等满整个 gap"降到 ≤tick），取消则本轮直接收尾。
		if !e.retrySleep((*e).retryBackoff()) {
			e.closeViewCalls(context.Background(), result.viewCalls)
			e.closeViewContinuation(context.Background(), cont)
			(*e).setNotice(NoticeCancelled, "")
			return
		}
		// 干净重试：原 prompt 已作为未回复的 user 消息留在 session 尾部
		// （失败尝试零 assistant 落盘），重试以空 invocation 发起——session
		// 零新写入、模型视图回到原上下文，失败与重试对模型完全隐形（实验9
		// 验证，等价 pi 的"干净重放"语义）。不喂错误详情：预算耗尽只可能由
		// 零输出失败（网络/API 类）触发，模型修复不了 500——喂回去只会往
		// session 里落一条永久噪音消息污染后续每一轮上下文。
		message = model.Message{Role: model.RoleUser}
	}
}

// retrySleep 退避等待，期间以 tick 粒度检查取消意图；被取消返回 false。
// tick 取 200ms：Esc 生效延迟上界，远小于最小退避间隔（默认 3s）。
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

// ---------- runner 桥接 ----------

// agentRunOnce 把一条 user 消息交给 runner 执行：流式事件转发给 TUI，
// 收集被工具执行过滤器推迟的 view 调用。
// reqID 由调用方（turn）铸造：WithRequestID 传入后 runner 把它注入每个
// 事件的 event.RequestID，并据此支持 Cancel/RunStatus（见 Interrupt）。
//
// cont 非 nil 时本 run 是 view 续跑：WithUserMessageRewriter 只补发尚未落盘的
// 后缀，最后一条图片 user 消息成为 invocation.Message。
func (e *Engine) agentRunOnce(
	Ctx context.Context,
	userMessage model.Message,
	reqID string,
	cont *viewContinuation,
) runResult {
	modelConfig := e.config.snapshot().Model
	opts := []agent.RunOption{
		agent.WithRequestID(reqID),                         //调用方记账：中断/状态查询按此 id 定位本 run
		agent.WithToolCallArgumentsJSONRepairEnabled(true), //开启工具调用参数的JSON修复功能，解决因模型输出格式不规范导致的工具调用失败问题
		// 开启 pre-LLM 延迟诊断 span（含 compaction 的 summary/rebuild 两段）：
		// Langfuse 只收 OTel span，不开则压缩阶段在 trace 里是黑盒。
		// 事件开关显式关掉——诊断 span 已足够，不要往事件流里灌状态事件。
		agent.WithLatencyDiagnostics(true),
		agent.WithLatencyDiagnosticsEvents(false),
	}
	if modelConfig.Vision {
		// view 永远交给 engine 执行：框架发出 assistant(tool_calls) 后结束本次
		// invocation，由 turn 读取图片并续跑。
		opts = append(opts, agent.WithToolExecutionFilter(
			tool.NewExcludeToolNamesFilter(viewimage.ToolName),
		))
	}
	if cont != nil {
		// 续跑输入不是一条新 user 消息：本次要补的 tool 结果/图片由 rewriter 决定。
		userMessage = model.Message{Role: model.RoleUser}
		if suffix := e.unpersistedViewMessages(Ctx, cont.messages); len(suffix) > 0 {
			opts = append(opts, agent.WithUserMessageRewriter(
				func(context.Context, *agent.UserMessageRewriteArgs) ([]model.Message, error) {
					return suffix, nil
				},
			))
		}
	}

	var result runResult
	eventChan, err := (*(*e).AgentRunner_p).Runner.Run(
		Ctx,
		e.config.snapshot().User.UserID,
		(*(*e).AgentRunner_p).SessionId,
		userMessage,
		opts...,
	)
	if err != nil {
		err = fmt.Errorf("AgentRunner.Run failed: %v", err)
		// 在源头打印，与下面的 TerminalError 分支保持一致：每类错误只打一次。
		(*e).appendTyped("error", err.Error())
		result.err = &AgentError{
			Error:     err,
			ErrorType: "RunError",
		}
		return result
	}

	for event := range eventChan {
		//只有terminal error才会中断对话，其他error直接continue
		if event.Error != nil {
			if event.IsTerminalError() {
				err = fmt.Errorf("event returned TerminalError: %v", event.Error)
				(*e).appendTyped("error", err.Error())
				result.err = &AgentError{
					Error:     err,
					ErrorType: "TerminalError",
				}
				return result
			}
			continue

		}
		if (*event).Response != nil && len((*(*event).Response).Choices) > 0 {
			response := (*(*event).Response)

			(*e).retryRecharge() // 收到任何带 Choices 的 Response 事件（含流式部分块）即归零。
			for _, choice := range response.Choices {

				(*e).emitChoice(choice, response.IsPartial)
			}
			// 只从定稿事件收集 view 调用：流式增量会重复携带同一调用，
			// 且定稿事件的参数已经过 JSON 修复。
			if modelConfig.Vision && !response.IsPartial {
				for _, choice := range response.Choices {
					for _, call := range choice.Message.ToolCalls {
						result.viewCalls = mergeViewCall(result.viewCalls, call)
					}
				}
			}
		}
		if event.IsRunnerCompletion() {
			// 取消检测挂到框架的完成事件上（原 ctx.Done 分支已随桥接删除）：
			// RunOutcome 只在 run 被显式取消（Cancel）或超时时非 nil。尽力而为
			// ——取消后完成事件的投递可能被已取消的 ctx 掐断（框架 WARN 可见），
			// 可靠兜底见 turn 成功分支的 cancelRequested 消费。
			if event.RunOutcome != nil {
				(*e).setNotice(NoticeCancelled, "")
			}
			break
		}

	}

	return result

}
