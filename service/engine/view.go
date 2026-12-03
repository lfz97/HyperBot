package engine

// view.go view 工具的引擎侧投递路径。
//
// 三个部分的分工：工具本体在 tools/functions/view.go（只校验、把可用路径回给
// 模型），AfterTool 回调在 agent/callbacks.go（读文件、包成一条 role=user 消息），
// 本文件负责把它排进当前 run 并记名额。
//
// 图片不能随 tool 消息返回：Chat Completions 的 tool 结果只能是字符串，图片
// ContentParts 会被适配器直接丢弃（只剩一个空回执）。所以改走 steer：
// 回调组好的消息经 runner.EnqueueUserMessage 排进**当前同一个 run**，框架在
// 本轮全部 tool 结果落盘之后、下一次模型请求之前插入。结构因此固定为
// assistant(tool_calls) → tool(...) → user(images)，不会拆开 tool_call 与
// tool_response。
//
// 这不是新起一轮 run：续跑由框架在同一 invocation 内完成，session 写入也由
// 框架的排队消息事件负责（本包不直接 AppendEvent）。

import (
	"errors"
	"fmt"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

// maxViewDeliveries 限制单轮对话里送进模型的图片消息条数。模型可能反复看一眼、
// 不满意再换一张，这是正常行为，但完全不设上限就会变成无限循环；到顶后图片不再
// 入队，工具结果退化成纯文本说明。
const maxViewDeliveries = 8

// viewSteer 记账当前 turn 已经投递的图片消息条数。requestID 变化即视为新一轮
// （turn 逐次重试沿用同一个 requestID，所以重试期间计数不清零，仍然是有界的）。
type viewSteer struct {
	mu        sync.Mutex
	requestID string
	delivered int
}

// take 判断本轮还能不能投递：requestID 变化时重新计数，超限返回 false。
func (v *viewSteer) take(requestID string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.requestID != requestID {
		v.requestID = requestID
		v.delivered = 0
	}
	if v.delivered >= maxViewDeliveries {
		return false
	}
	v.delivered++
	return true
}

// refund 在投递失败（例如 run 已注销）时退回一个名额，避免失败尝试耗尽预算。
func (v *viewSteer) refund() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.delivered > 0 {
		v.delivered--
	}
}

// enqueueViewImage 把一条带图片的 user 消息排进当前 run。失败原因原样上抛：
// AfterTool 回调会把它写进工具结果，让模型知道图片没送到，而不是误以为看过。
func (e *Engine) enqueueViewImage(message model.Message) error {
	requestID := e.curRequestIDSnapshot()
	if requestID == "" {
		return errors.New("no active run to steer")
	}
	if (*e).AgentRunner_p == nil {
		return errors.New("runner is not ready")
	}
	if !e.view.take(requestID) {
		return fmt.Errorf("too many image deliveries in this turn (max %d)", maxViewDeliveries)
	}
	if err := runner.EnqueueUserMessage(
		(*e).AgentRunner_p.Runner,
		requestID,
		message,
	); err != nil {
		e.view.refund()
		return err
	}
	return nil
}
