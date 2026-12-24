package boot

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"HyperBot/service/adapter"
	"HyperBot/service/adapter/im"
	"HyperBot/service/adapter/im/dingtalk"
	"HyperBot/service/adapter/im/qqbot"
	"HyperBot/service/adapter/im/telegram"
	"HyperBot/service/api"
)

type imChannelFactory func(chCfg adapter.IMChannelConfig, logf func(string, ...any)) (im.Channel, error)

var imChannelFactories = map[string]imChannelFactory{
	api.IMPlatformQQ: func(chCfg adapter.IMChannelConfig, logf func(string, ...any)) (im.Channel, error) {
		secret := adapter.ResolveSecret(chCfg.Option(api.IMFieldAppSecret))
		if secret == "" {
			return nil, fmt.Errorf("app_secret resolved to empty value")
		}
		runtimeID := chCfg.RuntimeID()
		if runtimeID == "" {
			return nil, fmt.Errorf("cannot derive runtime id for type %q", chCfg.Type)
		}
		return qqbot.New(qqbot.Config{
			ID:        runtimeID,
			AppID:     chCfg.Option(api.IMFieldAppID),
			AppSecret: secret,
			Logger:    logf,
		})
	},
	api.IMPlatformTelegram: func(chCfg adapter.IMChannelConfig, logf func(string, ...any)) (im.Channel, error) {
		token := adapter.ResolveSecret(chCfg.Option(api.IMFieldBotToken))
		if token == "" {
			return nil, fmt.Errorf("bot_token resolved to empty value")
		}
		runtimeID := chCfg.RuntimeID()
		if runtimeID == "" {
			return nil, fmt.Errorf("cannot derive runtime id for type %q", chCfg.Type)
		}
		return telegram.New(telegram.Config{
			ID:       runtimeID,
			BotToken: token,
			Proxy:    chCfg.Option(api.IMFieldProxy),
			Logger:   logf,
		})
	},
	api.IMPlatformDingTalk: func(chCfg adapter.IMChannelConfig, logf func(string, ...any)) (im.Channel, error) {
		secret := adapter.ResolveSecret(chCfg.Option(api.IMFieldClientSecret))
		if secret == "" {
			return nil, fmt.Errorf("client_secret resolved to empty value")
		}
		runtimeID := chCfg.RuntimeID()
		if runtimeID == "" {
			return nil, fmt.Errorf("cannot derive runtime id for type %q", chCfg.Type)
		}
		return dingtalk.New(dingtalk.Config{
			ID:           runtimeID,
			ClientID:     chCfg.Option(api.IMFieldClientID),
			ClientSecret: secret,
			RobotCode:    chCfg.Option(api.IMFieldRobotCode),
			Logger:       logf,
		})
	},
}

// buildIMRuntime 将 adapters.json 中的 IM 绑定与细粒度路由编译为运行时渠道实例及路由规则。
// 每个被引用且启用的渠道仅实例化一次，支持单 Agent 多渠道与单渠道多 Agent 分流。
func buildIMRuntime(cfg *adapter.IMConfig, logf func(string, ...any)) ([]im.Binding, []im.RouteRule, error) {
	if cfg == nil {
		return nil, nil, nil
	}

	referenced := make(map[string]bool)
	defaultAgentByChannel := make(map[string]string)

	for _, agentID := range slices.Sorted(maps.Keys(cfg.Bindings)) {
		chName := strings.TrimSpace(cfg.Bindings[agentID])
		if _, ok := cfg.Channels[chName]; !ok {
			return nil, nil, fmt.Errorf("im.bindings[%q]: unknown channel %q", agentID, chName)
		}
		if prev, dup := defaultAgentByChannel[chName]; dup {
			return nil, nil, fmt.Errorf("im.bindings[%q]: channel %q is already bound to agent %q", agentID, chName, prev)
		}
		defaultAgentByChannel[chName] = agentID
		referenced[chName] = true
	}

	for i, rule := range cfg.Routes {
		chName := strings.TrimSpace(rule.Channel)
		if _, ok := cfg.Channels[chName]; !ok {
			return nil, nil, fmt.Errorf("im.routes[%d]: unknown channel %q", i, chName)
		}
		referenced[chName] = true
	}

	var bindings []im.Binding
	runtimeIDByName := make(map[string]string, len(referenced))
	for _, chName := range slices.Sorted(maps.Keys(referenced)) {
		chCfg := cfg.Channels[chName]
		if !chCfg.Enabled {
			continue
		}
		factory, ok := imChannelFactories[chCfg.Type]
		if !ok {
			return nil, nil, fmt.Errorf("im.channels[%q]: unsupported type %q", chName, chCfg.Type)
		}
		ch, err := factory(chCfg, logf)
		if err != nil {
			return nil, nil, fmt.Errorf("im.channels[%q]: %w", chName, err)
		}
		runtimeIDByName[chName] = ch.ID()
		bindings = append(bindings, im.Binding{
			Channel:       ch,
			AgentID:       defaultAgentByChannel[chName],
			AllowUsers:    chCfg.AllowUsers,
			SenderIDLabel: adapter.IMSenderIDLabel(chCfg.Type),
		})
	}

	var routes []im.RouteRule
	for _, rule := range cfg.Routes {
		runtimeID := runtimeIDByName[strings.TrimSpace(rule.Channel)]
		if runtimeID == "" {
			continue
		}
		routes = append(routes, im.RouteRule{
			ChannelID: runtimeID,
			ChatType:  strings.TrimSpace(rule.ChatType),
			PeerID:    strings.TrimSpace(rule.PeerID),
			AgentID:   strings.TrimSpace(rule.AgentID),
		})
	}

	return bindings, routes, nil
}

func buildChannelBindings(cfg *adapter.IMConfig, logf func(string, ...any)) ([]im.Binding, error) {
	bindings, _, err := buildIMRuntime(cfg, logf)
	return bindings, err
}
