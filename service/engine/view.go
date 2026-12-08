package engine

import (
	"errors"
	"fmt"
	"sync"

	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

// maxViewDeliveries 限制单轮对话允许通过 steer 注入的最大图片消息数。
const maxViewDeliveries = 8

// viewSteer 按 requestID 统计当前 turn 已投递的图片消息次数。
type viewSteer struct {
	mu        sync.Mutex
	requestID string
	delivered int
}

// take 扣减当前 requestID 的图片投递名额，切换轮次时自动重置。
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

// refund 在投递失败时退回一次图片投递名额。
func (v *viewSteer) refund() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.delivered > 0 {
		v.delivered--
	}
}

// enqueueViewImage 将携带图片的 user 消息排入当前活跃 run 的 steer 队列。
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
