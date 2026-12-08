package engine

import "time"

const (
	defaultErrorMaxTimes = 3
	defaultErrorSleepGap = 3 * time.Second
)

// retryController 管理单轮对话的连续失败重试计数、退避观察态与取消意图，须在 e.mu 保护下访问。
type retryController struct {
	streak int
	max    int
	gap    time.Duration

	retrying        bool // 仅用于 UI 展示重试状态，不作判定条件
	cancelRequested bool // 无条件置位，防止取消后完成事件丢失导致漏报取消通知
}

func newRetryController(max int, gap time.Duration) retryController {
	return retryController{max: max, gap: gap}
}

func (rc *retryController) canAutoRetry() bool { return rc.streak < rc.max }

// fail 递增失败计数并返回当前次数及是否已耗尽重试预算。
func (rc *retryController) fail() (n int, exhausted bool) {
	rc.streak++
	rc.retrying = rc.streak < rc.max
	return rc.streak, rc.streak >= rc.max
}

// recharge 重置失败计数与重试状态，保留 cancelRequested 避免吞掉取消意图。
func (rc *retryController) recharge() {
	rc.streak = 0
	rc.retrying = false
}

// resetTransient 清除单轮结束后的重试与取消瞬态标志。
func (rc *retryController) resetTransient() {
	rc.retrying = false
	rc.cancelRequested = false
}

func (rc *retryController) limit() int { return rc.max }

func (rc *retryController) backoff() time.Duration { return rc.gap }
