package boot

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"

	"HyperBot/service/api"
	"HyperBot/service/channel/qqbot"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/observability"
	"HyperBot/service/gateway"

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
		return fmt.Errorf("no enabled IM channels configured in %s", env.ConfigPath)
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

func buildChannelBindings(cfg *gateway.GatewayConfig, logf func(string, ...any)) ([]gateway.ChannelBinding, error) {
	if cfg == nil {
		return nil, nil
	}
	var bindings []gateway.ChannelBinding
	for _, key := range slices.Sorted(maps.Keys(cfg.Channels.QQ)) {
		qc := cfg.Channels.QQ[key]
		if !qc.Enabled {
			continue
		}
		secret := gateway.ResolveSecret(qc.AppSecret)
		if secret == "" {
			return nil, fmt.Errorf("channels.qq[%q]: app_secret resolved to empty value", key)
		}
		ch, err := qqbot.New(qqbot.Config{
			ID:        "qq:" + key,
			AppID:     qc.AppID,
			AppSecret: secret,
			Logger:    logf,
		})
		if err != nil {
			return nil, err
		}
		bindings = append(bindings, gateway.ChannelBinding{
			Channel:    ch,
			AgentID:    qc.Agent,
			AllowUsers: qc.AllowUsers,
		})
	}
	return bindings, nil
}
