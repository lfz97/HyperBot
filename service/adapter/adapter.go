package adapter

import (
	"context"
	"sync"

	"HyperBot/service/api"
)

// EventHandler 消费来自 Gateway 的统一异步事件（Record、TurnFinish、Notice 等）。
type EventHandler func(ctx context.Context, ev api.GatewayEvent)

// OutboundHandler 处理 Agent 经 send_message 发起的渠道无关出站消息。
// 未命中本适配器归属会话时返回 api.OutboundResult{Handled: false}, nil，交由后续处理器或通用渲染兜底。
type OutboundHandler func(ctx context.Context, ev api.GatewayEvent) (api.OutboundResult, error)

// Port 定义适配器与核心 Gateway 交互的最小传输无关契约（同进程直连或远程客户端均可实现）。
type Port interface {
	HasAgent(agentID string) bool
	Submit(key api.SessionKey, prompt string) (reqID string, queued bool, ok bool)
	StartGoal(key api.SessionKey, objective string) error
	InterruptAndDrainQueued(key api.SessionKey) (recalled []string, interrupted bool)
	Reload(agentID string) error
	SubscribeEvents(handler func(context.Context, api.GatewayEvent)) func()
	RegisterOutboundHandler(handler func(context.Context, api.GatewayEvent) (api.OutboundResult, error)) func()
}

// Adapter 表示挂载在 HyperBot serve 常驻进程上的平权外围适配器（如 IM Bridge、未来的 Scheduler 等）。
type Adapter interface {
	Name() string
	Run(ctx context.Context) error
}

// RunAll 并发启动全部适配器并阻塞至 ctx 取消或任一适配器返回致命错误。
// 无适配器时同样阻塞等待 ctx 取消，保证纯 Daemon 模式可常驻运行。
func RunAll(ctx context.Context, adapters ...Adapter) error {
	if ctx == nil {
		ctx = context.Background()
	}
	active := make([]Adapter, 0, len(adapters))
	for _, a := range adapters {
		if a != nil {
			active = append(active, a)
		}
	}
	if len(active) == 0 {
		<-ctx.Done()
		return nil
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg       sync.WaitGroup
		errOnce  sync.Once
		firstErr error
	)
	for _, a := range active {
		wg.Add(1)
		go func(ad Adapter) {
			defer wg.Done()
			if err := ad.Run(runCtx); err != nil && runCtx.Err() == nil {
				errOnce.Do(func() {
					firstErr = err
				})
				cancel()
			}
		}(a)
	}
	wg.Wait()
	return firstErr
}
