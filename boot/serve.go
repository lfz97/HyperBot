package boot

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/adapter/httpapi"
	"HyperBot/service/adapter/im"
	"HyperBot/service/adapter/im/qqbot"
	"HyperBot/service/adapter/im/telegram"
	"HyperBot/service/adapter/scheduler"
	"HyperBot/service/api"
	"HyperBot/service/engine/config"
	"HyperBot/service/gateway"
	"HyperBot/service/logx"
	"HyperBot/service/observability"
	"HyperBot/service/sysservice"
)

// daemonBackend 在进程组合根把核心网关与外围适配器配置存储拼装为 httpapi.Backend，
// 使 Gateway 与 Adapter 维持单向零依赖；同时用编译期断言确认 *gateway.Gateway 直接满足 adapter.Port。
type daemonBackend struct {
	*gateway.Gateway
	*adapter.ConfigStore
}

var (
	_ adapter.Port    = (*gateway.Gateway)(nil)
	_ httpapi.Backend = (*daemonBackend)(nil)
)

// ServeOptions 控制常驻 Daemon（HyperBot serve）的命令行/环境变量临时覆盖参数（优先于 adapters.json 的 http 段）。
type ServeOptions struct {
	EnvOptions
	Addr    string
	Token   string
	WorkDir string
}

func resolveServeSettings(adapterStore *adapter.ConfigStore, opts ServeOptions) (addr, token string, err error) {
	httpCfg, err := adapterStore.EnsureHTTPConfig()
	if err != nil {
		return "", "", err
	}
	if v := strings.TrimSpace(opts.Addr); v != "" {
		httpCfg.Addr = v
	}
	if v := strings.TrimSpace(opts.Token); v != "" {
		httpCfg.Token = v
	}
	httpCfg.Normalize()
	if err := httpCfg.Validate(); err != nil {
		return "", "", fmt.Errorf("invalid http adapter config: %w", err)
	}
	token, err = adapter.ResolveHTTPToken(httpCfg.Token)
	if err != nil {
		return "", "", err
	}
	return httpCfg.Addr, token, nil
}

// Serve 启动唯一常驻的 HyperBot Gateway Daemon（统一以 adapter.RunAll 托管 HTTP/SSE、Scheduler 与可选 IM 适配器）。
// 允许在未配模型或 0 个 IM 渠道下启动，以便 TUI 客户端附着完成首启配置或日常纯终端使用。
// 在 Windows 下会自动识别是否由 SCM 拉起并接入原生服务控制循环。
func Serve(opts ServeOptions) error {
	return sysservice.RunInteractiveOrService(sysservice.DefaultWindowsServiceName, func(ctx context.Context, onReady func()) error {
		return serveWithContext(ctx, opts, onReady)
	})
}

func serveWithContext(ctx context.Context, opts ServeOptions, onReady func()) error {
	if wd := strings.TrimSpace(opts.WorkDir); wd != "" {
		absWD, err := resolveExistingDir(wd)
		if err != nil {
			return fmt.Errorf("invalid workdir %q: %w", wd, err)
		}
		if err := os.Chdir(absWD); err != nil {
			return fmt.Errorf("switch working directory to %s: %w", absWD, err)
		}
	}

	env, err := PrepareProcessEnvWithOptions(logx.ModeDaemon, opts.EnvOptions)
	if err != nil {
		return err
	}
	defer env.Close()

	daemonPath := env.DaemonInfoPath
	if existing, err := httpapi.ReadDaemonInfo(daemonPath); err == nil {
		probeCtx, probeCancel := context.WithTimeout(context.Background(), time.Second)
		probeErr := httpapi.ProbeHealth(probeCtx, existing, nil)
		probeCancel()
		if probeErr == nil {
			return fmt.Errorf("HyperBot serve is already running (pid=%d, addr=%s)", existing.PID, existing.Addr)
		}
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
		OnObservability: func(obs config.Observability) []api.Notice {
			if ob != nil {
				return nil
			}
			var notices []api.Notice
			ob, notices = StartObservability(obs)
			return notices
		},
	})
	defer gw.Close()

	schedMgr, err := scheduler.NewManager(scheduler.Options{
		Port:      gw,
		StorePath: env.SchedulesPath,
		WorkDir:   env.CWD,
	})
	if err != nil {
		return fmt.Errorf("init scheduler adapter: %w", err)
	}
	gw.SetScheduleService(schedMgr)

	if err := gw.Init(); err != nil {
		return err
	}

	adapterStore := adapter.NewConfigStore(adapter.StoreOptions{
		ConfigPath: env.AdaptersCfgPath,
		HasAgent:   gw.HasAgent,
		OnNotice:   gw.PublishNotice,
	})
	gw.SetIMChannelLister(adapterStore.IMChannels)
	listenAddr, token, err := resolveServeSettings(adapterStore, opts)
	if err != nil {
		return err
	}

	bs := gw.Bootstrap()
	srv := httpapi.NewServer(&daemonBackend{Gateway: gw, ConfigStore: adapterStore}, token)
	adapters := []adapter.Adapter{srv, schedMgr}

	var bindings []im.Binding
	if adapterCfg := adapterStore.Snapshot(); adapterCfg != nil && adapterCfg.IM != nil && len(adapterCfg.IM.Bindings) > 0 {
		bindings, err = buildChannelBindings(adapterCfg.IM, func(format string, args ...any) {
			logx.Adapter().Infof(format, args...)
		})
		if err != nil {
			return err
		}
		if len(bindings) > 0 {
			mgr, err := im.NewManager(im.ManagerOptions{
				Port:            gw,
				Bindings:        bindings,
				ConfigPath:      env.AdaptersCfgPath,
				InboxDir:        filepath.Join(env.CacheDir, im.DefaultInboxFolder),
				BindingsPath:    env.IMBindingsPath,
				OnSessionRotate: schedMgr.RebindSession,
			})
			if err != nil {
				return err
			}
			adapters = append(adapters, mgr)
		}
	}

	boundAddr, err := srv.Bind(listenAddr)
	if err != nil {
		return fmt.Errorf("start daemon HTTP server: %w", err)
	}
	defer func() { _ = srv.Close() }()

	pid := os.Getpid()
	localAddr := httpapi.LocalConnectAddr(boundAddr)
	if err := httpapi.WriteDaemonInfo(daemonPath, httpapi.DaemonInfo{
		PID:       pid,
		Addr:      localAddr,
		Token:     token,
		StartedAt: time.Now().UTC(),
	}); err != nil {
		return err
	}
	defer func() {
		logx.Daemon().Infof("daemon stopping: pid=%d addr=%s", pid, boundAddr)
		_ = httpapi.RemoveDaemonInfoIfMatch(daemonPath, pid, token)
	}()

	logx.Daemon().Infof("daemon started: pid=%d has_models=%t agents=%d listen=%s local=%s home=%s adapters=%d im_bindings=%d",
		pid, bs.HasModels, len(bs.Agents), boundAddr, localAddr, env.HomeDir, len(adapters), len(bindings))

	if localAddr != boundAddr {
		fmt.Fprintf(os.Stderr, "HyperBot daemon started (listen=%s, local=%s, agents=%d)\n", boundAddr, localAddr, len(bs.Agents))
	} else {
		fmt.Fprintf(os.Stderr, "HyperBot daemon started (addr=%s, agents=%d)\n", boundAddr, len(bs.Agents))
	}
	if !bs.HasModels {
		fmt.Fprintln(os.Stderr, "Note: no model configured yet. Run 'HyperBot init' or attach 'HyperBot' and use /model.")
	}
	fmt.Fprintf(os.Stderr, "Home: %s\n", env.HomeDir)
	fmt.Fprintf(os.Stderr, "Adapters config: %s\n", env.AdaptersCfgPath)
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

	if onReady != nil {
		onReady()
	}
	return adapter.RunAll(ctx, adapters...)
}

func buildChannelBindings(cfg *adapter.IMConfig, logf func(string, ...any)) ([]im.Binding, error) {
	if cfg == nil {
		return nil, nil
	}
	var bindings []im.Binding
	for _, agentID := range slices.Sorted(maps.Keys(cfg.Bindings)) {
		chName := strings.TrimSpace(cfg.Bindings[agentID])
		chCfg, ok := cfg.Channels[chName]
		if !ok {
			return nil, fmt.Errorf("im.bindings[%q]: unknown channel %q", agentID, chName)
		}
		if !chCfg.Enabled {
			continue
		}
		switch chCfg.Type {
		case api.IMPlatformQQ:
			secret := adapter.ResolveSecret(chCfg.AppSecret)
			if secret == "" {
				return nil, fmt.Errorf("im.channels[%q]: app_secret resolved to empty value", chName)
			}
			runtimeID := chCfg.RuntimeID()
			if runtimeID == "" {
				return nil, fmt.Errorf("im.channels[%q]: cannot derive runtime id for type %q", chName, chCfg.Type)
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
			token := adapter.ResolveSecret(chCfg.BotToken)
			if token == "" {
				return nil, fmt.Errorf("im.channels[%q]: bot_token resolved to empty value", chName)
			}
			runtimeID := chCfg.RuntimeID()
			if runtimeID == "" {
				return nil, fmt.Errorf("im.channels[%q]: cannot derive runtime id for type %q", chName, chCfg.Type)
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
			return nil, fmt.Errorf("im.channels[%q]: unsupported type %q", chName, chCfg.Type)
		}
	}
	return bindings, nil
}
