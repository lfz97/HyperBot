package engine

import (
	"context"
	"fmt"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// ---------- 一轮对话 ----------

type AgentError struct {
	Error     error
	ErrorType string
}

// turn 跑一轮对话：调 runner 流式执行，失败时按重试控制器自动重试（干净重放 + 退避）；
// 预算耗尽则交还用户，等下一次输入充值。中断（Esc→Interrupt）不充值：已注册的 run
// 由 runner.Cancel 立即终止；注册表空窗（退避间隙）的取消意图由 retry.cancelRequested
// 在退避 tick / Run 边界生效（见 uistate.go Interrupt 与 retry_controller.go）。
// 占坑（running）与 requestID 记账均由调用方同步完成，这里只负责执行与收尾。
//
// msgs 是本轮投递的消息：普通用户输入是一条 RoleUser；ask_user 的回答是一条或
// 多条 RoleTool（多个调用时经 UserMessageRewriter 一次投递）。rearm 非 nil 表示
// 这是 ask_user 的回答轮：若预算耗尽且答案尚未落盘，把待答批次重新挂回弹框。
func (e *Engine) turn(msgs []model.Message, reqID string, rearm *pendingAsk) (
	pending *pendingAsk, failed bool, persisted bool,
) {
	orig := msgs
	isToolBatch := len(orig) > 0 && orig[0].Role == model.RoleTool

	// defer 收尾是 panic 安全：runOnce 跑的是框架代码，panic 时指示器不能永远转下去。
	// 取消后的抑制闭环保留在收尾阶段：模型在取消轮里再次追问时，直接补 tool
	// 结果、不再开框，也不续跑。
	defer func() {
		// 只保留真正被 defer 的调用（同名已注册工具会被框架执行并留下 tool result）。
		pending = e.filterDeferredAsk(pending)
		if pending != nil && e.askWasCancelled() {
			e.closeSuppressedAsk(pending)
			pending = nil
		}
		e.finishTurn(pending)
		if failed && !persisted {
			switch {
			case rearm != nil:
				// 回答轮：答案没落盘，重挂弹框让用户再答一次。
				e.rearmAsk(rearm)
			case isToolBatch:
				// 取消轮：用户已经关掉弹框，不能重挂；直接把取消结果写进
				// session 闭环，避免留下没有 tool result 的调用。
				e.appendMessagesToSession(orig)
			}
		}
	}()

	resend := true
	for {
		if e.consumeCancelRequested() {
			// 取消意图兑现（Run 边界消费点）：覆盖退避结束后的下轮重试
			// 与注册表空窗的 Esc。
			(*e).setNotice(NoticeCancelled, "")
			return nil, false, true
		}
		p, err := e.agentRunOnce(context.Background(), msgs, reqID, resend)
		if err == nil { //正常结束，或被用户取消
			// 取消的提示兜底：完成事件（RunOutcome）的投递会被已取消的 ctx
			// 掐断（框架 EmitEventWithTimeout 在 ctx done 后丢事件，实测 WARN
			// 可见），runOnce 里的 RunOutcome 检测因此不可靠。Interrupt 置位的
			// cancelRequested 是取消意图的可靠记账，在成功分支消费它：
			// run 被取消 → 此刻必然残留 true；正常完成 → 无残留不误报。
			if e.consumeCancelRequested() {
				(*e).setNotice(NoticeCancelled, "")
				return nil, false, true
			}
			return p, false, true
		}
		n, exhausted := (*e).retryFail()
		if exhausted {
			// 放弃自动重试，把控制权交还用户。工具输入的落盘状态决定收尾动作：
			// 已落盘不能再重挂弹框（重复回填会产生第二条 tool 结果），未落盘则重挂。
			if isToolBatch {
				persisted = e.toolInputsPersisted(orig)
			}
			(*e).appendTyped("error", fmt.Sprintf("failed %d times in a row, auto-retry stopped. Check network/config and try again.", n))
			return nil, true, persisted
		}
		// 必须在 Sleep 之前打：sleep 期间引擎不收输入，用户需要知道程序在等什么。
		(*e).appendTyped("warn", fmt.Sprintf("retrying in %ds (attempt %d/%d)...", (*e).retryBackoff()/time.Second, n, (*e).retryLimit()))
		// 退避可中断：以 tick 粒度响应取消意图（Esc 在退避里的生效延迟
		// 从"等满整个 gap"降到 ≤tick），取消则本轮直接收尾。
		if !e.retrySleep((*e).retryBackoff()) {
			(*e).setNotice(NoticeCancelled, "")
			return nil, false, true
		}
		// 干净重试：普通用户输入已作为未回复的 user 消息留在 session 尾部
		// （失败尝试零 assistant 落盘），重试以空 invocation 发起——session
		// 零新写入、模型视图回到原上下文，失败与重试对模型完全隐形（实验9
		// 验证，等价 pi 的"干净重放"语义）。不喂错误详情：预算耗尽只可能由
		// 零输出失败（网络/API 类）触发，模型修复不了 500——喂回去只会往
		// session 里落一条永久噪音消息污染后续每一轮上下文。
		//
		// ask_user 的 tool 消息同理，但要先确认它真的落盘了：Run 在 agent
		// 工厂等早期阶段失败时还没写入。未落盘就重新投递，否则模型会看到
		// 一批没有结果的 tool_calls。
		if isToolBatch {
			missing := e.missingToolInputs(orig)
			persisted = len(missing) == 0
			resend = !persisted
			if resend {
				// 只补未落盘的后缀，避免已写入的 tool 结果出现第二份。
				msgs = missing
			} else {
				msgs = []model.Message{{Role: model.RoleUser}}
			}
		} else {
			persisted = true
			resend = false
			msgs = []model.Message{{Role: model.RoleUser}}
		}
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

// agentRunOnce 把一个消息交给 runner 执行：流式事件转发给 TUI、
// 处理取消、收集失败前的部分输出，并在正常收尾时带回捕获到的 ask_user
// 待答批次。返回 nil 表示成功或被取消。
// reqID 由调用方铸造：WithRequestID 传入后 runner 把它注入每个
// 事件的 event.RequestID，并据此支持 Cancel/RunStatus（见 Interrupt）。
//
// ask_user 是 external tool：框架把它暴露给模型但不执行，调用所在的 invocation
// 会直接结束。这里只做两件事——把 declared 外部工具注入本次 Run；在事件流里
// 识别 ask_user 调用并暂存。是否真的发布成弹框由 turn 在收尾时决定（要排除
// 取消与终态错误），避免把一次失败尝试留下的调用当成待答问题。
func (e *Engine) agentRunOnce(
	Ctx context.Context,
	msgs []model.Message,
	reqID string,
	resend bool,
) (*pendingAsk, *AgentError) {
	opts := []agent.RunOption{
		agent.WithRequestID(reqID),                         //调用方记账：中断/状态查询按此 id 定位本 run
		agent.WithToolCallArgumentsJSONRepairEnabled(true), //开启工具调用参数的JSON修复功能，解决因模型输出格式不规范导致的工具调用失败问题
		// 开启 pre-LLM 延迟诊断 span（含 compaction 的 summary/rebuild 两段）：
		// Langfuse 只收 OTel span，不开则压缩阶段在 trace 里是黑盒。
		// 事件开关显式关掉——诊断 span 已足够，不要往事件流里灌状态事件。
		agent.WithLatencyDiagnostics(true),
		agent.WithLatencyDiagnosticsEvents(false),
		// ask_user 只注入交互轮；Worker 由 taskrun 派生，不继承 RunOptions，
		// 因此后台任务天然看不到这个工具。
		agent.WithExternalTools([]tool.Tool{e.askTool()}),
	}
	if resend && len(msgs) > 1 {
		// 多个 ask_user 调用的回答一次投递：框架的 Run 只收一条当前消息，
		// 其余用 1→N 的 rewriter 写入同一轮（与 server/openai 的做法一致）。
		snapshot := append([]model.Message(nil), msgs...)
		opts = append(opts, agent.WithUserMessageRewriter(
			func(context.Context, *agent.UserMessageRewriteArgs) ([]model.Message, error) {
				return append([]model.Message(nil), snapshot...), nil
			},
		))
	}

	msg := msgs[len(msgs)-1]
	eventChan, err := (*(*e).AgentRunner_p).Runner.Run(
		Ctx,
		e.config.snapshot().User.UserID,
		(*(*e).AgentRunner_p).SessionId,
		msg,
		opts...,
	)
	if err != nil {
		err = fmt.Errorf("AgentRunner.Run failed: %v", err)
		// 在源头打印，与下面的 TerminalError 分支保持一致：每类错误只打一次。
		(*e).appendTyped("error", err.Error())
		return nil, &AgentError{
			Error:     err,
			ErrorType: "RunError",
		}
	}

	var staged *pendingAsk
	for event := range eventChan {
		//只有terminal error才会中断对话，其他error直接continue
		if event.Error != nil {
			if event.IsTerminalError() {
				err = fmt.Errorf("event returned TerminalError: %v", event.Error)
				(*e).appendTyped("error", err.Error())
				return nil, &AgentError{
					Error:     err,
					ErrorType: "TerminalError",
				}
			}
			continue

		}
		if (*event).Response != nil && len((*(*event).Response).Choices) > 0 {

			resp := (*event).Response
			(*e).retryRecharge() // 收到任何带 Choices 的 Response 事件（含流式部分块）即归零。
			for _, choice := range resp.Choices {

				(*e).emitChoice(choice, resp.IsPartial)
			}
			// 只从定稿消息里收集：流式增量里的 tool_calls 是分片，参数残缺。
			if p := detectAsk(resp); p != nil {
				staged = mergePendingAsk(staged, p)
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

	return staged, nil

}
