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

type imChannelFactory func(chCfg im.ChannelConfig, logf func(string, ...any)) (im.Channel, error)

var imChannelFactories = map[string]imChannelFactory{
	api.IMPlatformQQ: func(chCfg im.ChannelConfig, logf func(string, ...any)) (im.Channel, error) {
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
	api.IMPlatformTelegram: func(chCfg im.ChannelConfig, logf func(string, ...any)) (im.Channel, error) {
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
	api.IMPlatformDingTalk: func(chCfg im.ChannelConfig, logf func(string, ...any)) (im.Channel, error) {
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

// buildIMRuntime 将 adapters/im/im.db 中已启用且已绑定 Agent 的渠道编译为运行时实例。
// 严格 1:1：1 Agent 最多绑定 1 个渠道，1 渠道最多归属 1 个 Agent。
func buildIMRuntime(cfg *im.Config, logf func(string, ...any)) ([]im.Binding, error) {
	if cfg == nil || len(cfg.Channels) == 0 {
		return nil, nil
	}

	var bindings []im.Binding
	seenAgent := make(map[string]string, len(cfg.Channels))
	for _, chName := range slices.Sorted(maps.Keys(cfg.Channels)) {
		chCfg := cfg.Channels[chName]
		agentID := strings.TrimSpace(chCfg.AgentID)
		if agentID != "" {
			if prev, dup := seenAgent[agentID]; dup {
				return nil, fmt.Errorf("im.channels[%q]: agent %q is already bound to channel %q", chName, agentID, prev)
			}
			seenAgent[agentID] = chName
		}
		if !chCfg.Enabled || agentID == "" {
			continue
		}
		factory, ok := imChannelFactories[chCfg.Type]
		if !ok {
			return nil, fmt.Errorf("im.channels[%q]: unsupported type %q", chName, chCfg.Type)
		}
		ch, err := factory(chCfg, logf)
		if err != nil {
			return nil, fmt.Errorf("im.channels[%q]: %w", chName, err)
		}
		bindings = append(bindings, im.Binding{
			Channel:       ch,
			AgentID:       agentID,
			AllowUsers:    chCfg.AllowUsers,
			SenderIDLabel: im.SenderIDLabel(chCfg.Type),
		})
	}

	return bindings, nil
}
