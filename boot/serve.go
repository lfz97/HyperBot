package boot

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"HyperBot/service/api"
	"HyperBot/service/channel/qqbot"
	"HyperBot/service/channel/telegram"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/observability"
	"HyperBot/service/gateway"
	"HyperBot/service/gateway/im"

	"trpc.group/trpc-go/trpc-agent-go/log"
)

// BootServe 以无 TUI 的常驻监听模式启动多 Agent 网关与 gateway.json 中启用的 IM 渠道。
func BootServe() error {
	env, err := PrepareProcessEnv()
	if err != nil {
		return err
	}
	defer env.Close()

	var ob observability.ObserverService
	defer func() {
		if ob != nil {
			if stopErr := ob.Stop(); stopErr != nil {
				log.Default.Warnf("observability shutdown: %v", stopErr)
			}
		}
	}()

	store := gateway.NewConfigStore(gateway.StoreOptions{
		ConfigPath: env.ConfigPath,
		ConfigDir:  env.ConfigDir,
		WorkDir:    env.CWD,
		OutputDir:  env.OutputDir,
	})

	gw := gateway.New(gateway.Options{
		Store:          store,
		InitialNotices: env.Notices,
		OnObservability: func(obs config.Observability) []engine.Notice {
			if ob != nil {
				return nil
			}
			var notices []engine.Notice
			ob, notices = StartObservability(obs)
			return notices
		},
	})
	defer gw.Close()

	if err := gw.Init(); err != nil {
		return err
	}
	if bs := gw.Bootstrap(); bs.State != api.BootReady {
		return fmt.Errorf("gateway is not configured yet (state=%q); run HyperBot without arguments to initialize %s first", bs.State, env.ConfigPath)
	}

	cfg := store.Snapshot()
	bindings, err := buildChannelBindings(cfg, func(format string, args ...any) {
		log.Default.Infof(format, args...)
	})
	if err != nil {
		return err
	}
	if len(bindings) == 0 {
		return fmt.Errorf("no enabled and bound IM channels configured in %s", env.ConfigPath)
	}
	if err := gw.AttachChannels(bindings); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logPath := filepath.Join(env.ConfigDir, gateway.DefaultLogFile)
	fmt.Fprintf(os.Stderr, "HyperBot serve mode started (%d IM channel(s)):\n", len(bindings))
	for _, b := range bindings {
		fmt.Fprintf(os.Stderr, "  - %s (%s) -> agent %q\n", b.Channel.ID(), b.Channel.Platform(), b.AgentID)
	}
	fmt.Fprintf(os.Stderr, "Logs: %s\nPress Ctrl+C to stop.\n", logPath)

	return gw.RunChannels(ctx)
}

func buildChannelBindings(cfg *gateway.GatewayConfig, logf func(string, ...any)) ([]im.Binding, error) {
	if cfg == nil {
		return nil, nil
	}
	var bindings []im.Binding
	for _, agentID := range slices.Sorted(maps.Keys(cfg.IMBindings)) {
		chName := strings.TrimSpace(cfg.IMBindings[agentID])
		chCfg, ok := cfg.Channels[chName]
		if !ok {
			return nil, fmt.Errorf("im_bindings[%q]: unknown channel %q", agentID, chName)
		}
		if !chCfg.Enabled {
			continue
		}
		switch chCfg.Type {
		case api.IMPlatformQQ:
			secret := gateway.ResolveSecret(chCfg.AppSecret)
			if secret == "" {
				return nil, fmt.Errorf("channels[%q]: app_secret resolved to empty value", chName)
			}
			runtimeID := chCfg.RuntimeID()
			if runtimeID == "" {
				return nil, fmt.Errorf("channels[%q]: cannot derive runtime id for type %q", chName, chCfg.Type)
			}
			ch, err := qqbot.New(qqbot.Config{
				ID:        runtimeID,
				AppID:     chCfg.AppID,
				AppSecret: secret,
				Logger:    logf,
			})
			if err != nil {
				return nil, err
			}
			bindings = append(bindings, im.Binding{
				Channel:    ch,
				AgentID:    agentID,
				AllowUsers: chCfg.AllowUsers,
			})
		case api.IMPlatformTelegram:
			token := gateway.ResolveSecret(chCfg.BotToken)
			if token == "" {
				return nil, fmt.Errorf("channels[%q]: bot_token resolved to empty value", chName)
			}
			runtimeID := chCfg.RuntimeID()
			if runtimeID == "" {
				return nil, fmt.Errorf("channels[%q]: cannot derive runtime id for type %q", chName, chCfg.Type)
			}
			ch, err := telegram.New(telegram.Config{
				ID:       runtimeID,
				BotToken: token,
				Proxy:    chCfg.Proxy,
				Logger:   logf,
			})
			if err != nil {
				return nil, err
			}
			bindings = append(bindings, im.Binding{
				Channel:    ch,
				AgentID:    agentID,
				AllowUsers: chCfg.AllowUsers,
			})
		default:
			return nil, fmt.Errorf("channels[%q]: unsupported type %q", chName, chCfg.Type)
		}
	}
	return bindings, nil
}
