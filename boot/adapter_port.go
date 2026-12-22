package boot

import (
	"context"

	"HyperBot/service/adapter"
	"HyperBot/service/api"
	"HyperBot/service/daemon"
	"HyperBot/service/gateway"
)

// gatewayAdapterPort 将进程内 *gateway.Gateway 适配为传输无关的 adapter.Port，
// 使 service/gateway 保持对 service/adapter 与 IM 渠道的零依赖。
type gatewayAdapterPort struct {
	gw *gateway.Gateway
}

var _ adapter.Port = (*gatewayAdapterPort)(nil)

func newGatewayAdapterPort(gw *gateway.Gateway) *gatewayAdapterPort {
	return &gatewayAdapterPort{gw: gw}
}

func (p *gatewayAdapterPort) HasAgent(agentID string) bool {
	return p.gw.HasAgent(agentID)
}

func (p *gatewayAdapterPort) Submit(key api.SessionKey, prompt string) (string, bool, bool) {
	return p.gw.Submit(key, prompt)
}

func (p *gatewayAdapterPort) StartGoal(key api.SessionKey, objective string) error {
	return p.gw.StartGoal(key, objective)
}

func (p *gatewayAdapterPort) InterruptAndDrainQueued(key api.SessionKey) ([]string, bool) {
	return p.gw.InterruptAndDrainQueued(key)
}

func (p *gatewayAdapterPort) Reload(agentID string) error {
	return p.gw.Reload(agentID)
}

func (p *gatewayAdapterPort) SubscribeEvents(handler func(context.Context, api.GatewayEvent)) func() {
	return p.gw.SubscribeEvents(handler)
}

func (p *gatewayAdapterPort) RegisterOutboundHandler(handler api.OutboundHandler) func() {
	return p.gw.RegisterOutboundHandler(handler)
}

// daemonBackend 将核心多 Agent 网关与外围适配器配置存储组合为 daemon.Backend，
// 使 Gateway 与 Adapter 各自维持单向零依赖，同时对 TUI / HTTP 客户端提供统一控制面。
type daemonBackend struct {
	*gateway.Gateway
	*adapter.ConfigStore
}

var _ daemon.Backend = (*daemonBackend)(nil)
