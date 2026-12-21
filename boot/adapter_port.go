package boot

import (
	"context"
	"encoding/json"

	"HyperBot/service/adapter"
	"HyperBot/service/api"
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

func (p *gatewayAdapterPort) RegisterOutboundHandler(handler func(context.Context, api.GatewayEvent) (api.OutboundResult, error)) func() {
	return p.gw.RegisterOutboundHandler(handler)
}

func parseIMAllowUsersConfig(data []byte) (map[string][]string, error) {
	var partial struct {
		Channels map[string]gateway.IMChannelConfig `json:"channels"`
	}
	if err := json.Unmarshal(data, &partial); err != nil {
		return nil, err
	}
	updates := make(map[string][]string, len(partial.Channels))
	for _, ch := range partial.Channels {
		rid := ch.RuntimeID()
		if rid == "" {
			continue
		}
		updates[rid] = ch.AllowUsers
	}
	return updates, nil
}
