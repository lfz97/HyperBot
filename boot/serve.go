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
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/adapter/im"
	"HyperBot/service/api"
	"HyperBot/service/channel/qqbot"
	"HyperBot/service/channel/telegram"
	"HyperBot/service/daemon"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/observability"
	"HyperBot/service/gateway"
	"HyperBot/service/logx"
)

// ServeOptions 控制常驻 Daemon（HyperBot serve）的命令行临时覆盖参数（优先于 serve.json）。
type ServeOptions struct {
	Addr  string
	Token string
}

func resolveServeSettings(serveCfgPath string, opts ServeOptions) (addr, token string, err error) {
	cfg, err := daemon.LoadOrCreateServeConfig(serveCfgPath)
	if err != nil {
		return "", "", err
	}
	addr = cfg.Addr
	if v := strings.TrimSpace(opts.Addr); v != "" {
		addr = v
	}
	rawToken := cfg.Token
	if v := strings.TrimSpace(opts.Token); v != "" {
		rawToken = v
	}
	token, err = daemon.ResolveServeToken(rawToken)
	if err != nil {
		return "", "", err
	}
	return addr, token, nil
}

// BootServe 启动唯一常驻的 HyperBot Gateway Daemon（HTTP+SSE 控制面与可选外围适配器）。
// 允许在 BootConfigNeeded 或 0 个 IM 渠道下启动，以便 TUI 客户端附着完成首启配置或日常纯终端使用。
func BootServe(opts ServeOptions) error {
	env, err := PrepareProcessEnvForMode(logx.ModeDaemon)
	if err != nil {
		return err
	}
	defer env.Close()

	daemonPath := env.DaemonInfoPath
	if existing, err := daemon.ReadDaemonInfo(daemonPath); err == nil {
		probeCtx, probeCancel := context.WithTimeout(context.Background(), time.Second)
		probeErr := daemon.ProbeHealth(probeCtx, existing, nil)
		probeCancel()
		if probeErr == nil {
			return fmt.Errorf("HyperBot serve is already running (pid=%d, addr=%s)", existing.PID, existing.Addr)
		}
	}

	serveCfgPath := env.ServeCfgPath
	listenAddr, token, err := resolveServeSettings(serveCfgPath, opts)
	if err != nil {
		return err
	}

	var ob observability.ObserverService
	defer func() {
		if ob != nil {
			if stopErr := ob.Stop(); stopErr != nil {
				logx.Daemon().Warnf("observability shutdown: %v", stopErr)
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

	bs := gw.Bootstrap()
	var bindings []im.Binding
	var adapters []adapter.Adapter
	if cfg := store.Snapshot(); cfg != nil && len(cfg.IMBindings) > 0 {
		bindings, err = buildChannelBindings(cfg, func(format string, args ...any) {
			logx.Adapter().Infof(format, args...)
		})
		if err != nil {
			return err
		}
		if len(bindings) > 0 {
			mgr, err := im.NewManager(im.ManagerOptions{
				Port:            newGatewayAdapterPort(gw),
				Bindings:        bindings,
				ConfigPath:      env.ConfigPath,
				InboxDir:        filepath.Join(env.CacheDir, im.DefaultInboxFolder),
				BindingsPath:    env.IMBindingsPath,
				ParseAllowUsers: parseIMAllowUsersConfig,
			})
			if err != nil {
				return err
			}
			adapters = append(adapters, mgr)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	srv := daemon.NewServer(gw, token)
	boundAddr, srvErrCh, err := srv.ListenAndServe(runCtx, listenAddr)
	if err != nil {
		return fmt.Errorf("start daemon HTTP server: %w", err)
	}

	pid := os.Getpid()
	localAddr := daemon.LocalConnectAddr(boundAddr)
	if err := daemon.WriteDaemonInfo(daemonPath, daemon.DaemonInfo{
		PID:       pid,
		Addr:      localAddr,
		Token:     token,
		StartedAt: time.Now().UTC(),
	}); err != nil {
		cancelRun()
		<-srvErrCh
		return err
	}
	defer func() {
		logx.Daemon().Infof("daemon stopping: pid=%d addr=%s", pid, boundAddr)
		_ = daemon.RemoveDaemonInfoIfMatch(daemonPath, pid, token)
	}()

	logx.Daemon().Infof("daemon started: pid=%d has_models=%t agents=%d listen=%s local=%s home=%s adapters=%d",
		pid, bs.HasModels, len(bs.Agents), boundAddr, localAddr, env.HomeDir, len(bindings))

	if localAddr != boundAddr {
		fmt.Fprintf(os.Stderr, "HyperBot daemon started (listen=%s, local=%s, agents=%d)\n", boundAddr, localAddr, len(bs.Agents))
	} else {
		fmt.Fprintf(os.Stderr, "HyperBot daemon started (addr=%s, agents=%d)\n", boundAddr, len(bs.Agents))
	}
	if !bs.HasModels {
		fmt.Fprintln(os.Stderr, "Note: no model configured yet. Run 'HyperBot init' or attach 'HyperBot' and use /model.")
	}
	fmt.Fprintf(os.Stderr, "Home: %s\n", env.HomeDir)
	fmt.Fprintf(os.Stderr, "Serve config: %s\n", serveCfgPath)
	fmt.Fprintf(os.Stderr, "Control file: %s\n", daemonPath)
	if len(bindings) > 0 {
		fmt.Fprintf(os.Stderr, "IM adapters (%d):\n", len(bindings))
		for _, b := range bindings {
			fmt.Fprintf(os.Stderr, "  - %s (%s) -> agent %q\n", b.Channel.ID(), b.Channel.Platform(), b.AgentID)
		}
	} else {
		fmt.Fprintln(os.Stderr, "IM adapters: none (headless daemon ready for TUI clients)")
	}
	fmt.Fprintf(os.Stderr, "Logs: %s\nRun 'HyperBot' in another terminal to attach TUI. Press Ctrl+C to stop.\n", env.LogsDir)

	adapterErrCh := make(chan error, 1)
	go func() {
		adapterErrCh <- adapter.RunAll(runCtx, adapters...)
	}()

	var runErr error
	select {
	case err := <-srvErrCh:
		runErr = err
		cancelRun()
		if aErr := <-adapterErrCh; runErr == nil && aErr != nil {
			runErr = aErr
		}
	case err := <-adapterErrCh:
		runErr = err
		cancelRun()
		if sErr := <-srvErrCh; runErr == nil && sErr != nil {
			runErr = sErr
		}
	}
	return runErr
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
