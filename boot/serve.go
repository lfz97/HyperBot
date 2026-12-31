package boot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"HyperBot/service/adapter"
	"HyperBot/service/adapter/im"
	"HyperBot/service/adapter/scheduler"
	"HyperBot/service/api"
	"HyperBot/service/engine/config"
	"HyperBot/service/gateway"
	"HyperBot/service/httpapi"
	"HyperBot/service/layout"
	"HyperBot/service/logx"
	"HyperBot/service/observability"
	"HyperBot/service/sysservice"
	"golang.org/x/sync/errgroup"
)

// daemonBackend 在进程组合根把核心网关与 IM 适配器存储拼装为 httpapi.Backend，
// 使 Gateway 与 Adapter 维持单向零依赖；同时用编译期断言确认 *gateway.Gateway 直接满足 adapter.Port。
type daemonBackend struct {
	*gateway.Gateway
	*im.Store
}

var (
	_ adapter.Port    = (*gateway.Gateway)(nil)
	_ httpapi.Backend = (*daemonBackend)(nil)
)

// ServeOptions 控制常驻 Daemon（HyperBot serve）的命令行/环境变量临时覆盖参数（优先于 http/config.json）。
type ServeOptions struct {
	EnvOptions
	Addr    string
	Token   string
	WorkDir string
}

func resolveServeSettings(httpStore *httpapi.ConfigStore, opts ServeOptions) (addr, token string, err error) {
	httpCfg, err := httpStore.Ensure()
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
		return "", "", fmt.Errorf("invalid http config: %w", err)
	}
	token, err = httpapi.ResolveToken(httpCfg.Token)
	if err != nil {
		return "", "", err
	}
	return httpCfg.Addr, token, nil
}

// Serve 启动唯一常驻的 HyperBot Gateway Daemon（协同托管 HTTP/SSE 控制面以及 Scheduler/IM 业务适配器）。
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

	var ob observability.Service
	defer func() {
		if ob != nil {
			if stopErr := ob.Stop(); stopErr != nil {
				logx.Daemon().Warnf("observability shutdown: %v", stopErr)
			}
		}
	}()

	store := gateway.NewConfigStore(gateway.StoreOptions{
		DBPath:    env.GatewayDBPath,
		HomeDir:   env.HomeDir,
		WorkDir:   env.WorkDir,
		OutputDir: env.CacheDir,
	})
	defer func() { _ = store.Close() }()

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
		WorkDir:   env.WorkDir,
	})
	if err != nil {
		return fmt.Errorf("init scheduler adapter: %w", err)
	}
	defer func() { _ = schedMgr.Close() }()
	gw.SetScheduleService(schedMgr)

	if err := gw.Init(); err != nil {
		return err
	}

	httpStore := httpapi.NewConfigStore(env.HTTPConfigPath)
	listenAddr, token, err := resolveServeSettings(httpStore, opts)
	if err != nil {
		return err
	}

	imStore, err := im.OpenStore(im.StoreOptions{
		DBPath:   env.IMDBPath,
		HasAgent: gw.HasAgent,
		OnNotice: gw.PublishNotice,
	})
	if err != nil {
		return fmt.Errorf("init IM store: %w", err)
	}
	defer func() { _ = imStore.Close() }()
	// gw.Close() 为 sync.Once 幂等：此处再注册一次使其在 LIFO 停机序中先于 imStore/schedMgr 执行，
	// 保证在途 turn/tool 排空后再关闭底层存储（更早的 defer 仍兜底启动失败路径）。
	defer gw.Close()
	gw.SetIMChannelLister(imStore.IMChannels)
	gw.SetBeforeAgentDelete(func(agentID string) error {
		routes, err := imStore.IMRoutesE()
		if err != nil {
			return fmt.Errorf("check IM routes for agent %q: %w", agentID, err)
		}
		routeCount := 0
		for _, r := range routes {
			if r.AgentID == agentID {
				routeCount++
			}
		}
		if routeCount > 0 {
			return fmt.Errorf("agent %q is referenced by %d IM route(s); delete them in /im first", agentID, routeCount)
		}
		if jobs := schedMgr.List(agentID); len(jobs) > 0 {
			return fmt.Errorf("agent %q has %d scheduled job(s); delete them first", agentID, len(jobs))
		}
		return nil
	})

	bs := gw.Bootstrap()
	srv := httpapi.NewServer(&daemonBackend{Gateway: gw, Store: imStore}, token)
	adapters := []adapter.Adapter{schedMgr}

	var bindings []im.Binding
	var routes []im.RouteRule
	imCfg, err := imStore.SnapshotE()
	if err != nil {
		return fmt.Errorf("load IM config from %s: %w", env.IMDBPath, err)
	}
	if imCfg != nil && len(imCfg.Routes) > 0 {
		bindings, routes, err = buildIMRuntime(imCfg, func(format string, args ...any) {
			logx.Adapter().Infof(format, args...)
		})
		if err != nil {
			return err
		}
		if len(bindings) > 0 {
			inboxDir := env.Layout.IMInboxDir()
			if inboxDir == "" || env.CacheDir != env.Layout.CacheDir() {
				inboxDir = filepath.Join(env.CacheDir, layout.IMInboxFolder)
			}
			mgr, err := im.NewManager(im.ManagerOptions{
				Port:            gw,
				Bindings:        bindings,
				Routes:          routes,
				SessionStore:    imStore,
				InboxDir:        inboxDir,
				OnSessionRotate: schedMgr.RebindSession,
			})
			if err != nil {
				return err
			}
			defer func() { _ = mgr.Close() }()
			imStore.SetOnAllowUsersChanged(mgr.UpdateAllowUsers)
			adapters = append(adapters, mgr)
		}
	}

	boundAddr, err := srv.Bind(listenAddr)
	if err != nil {
		return fmt.Errorf("start daemon HTTP server: %w", err)
	}
	defer func() { _ = srv.Close() }()

	pid := os.Getpid()
	bi := api.CurrentBuildInfo()
	localAddr := httpapi.LocalConnectAddr(boundAddr)
	if err := httpapi.WriteDaemonInfo(daemonPath, httpapi.DaemonInfo{
		PID:       pid,
		Addr:      localAddr,
		Token:     token,
		Version:   bi.Version,
		Commit:    bi.Commit,
		StartedAt: time.Now().UTC(),
	}); err != nil {
		return err
	}
	defer func() {
		logx.Daemon().Infof("daemon stopping: pid=%d addr=%s", pid, boundAddr)
		_ = httpapi.RemoveDaemonInfoIfMatch(daemonPath, pid, token)
	}()

	logx.Daemon().Infof("daemon started: pid=%d version=%s has_models=%t agents=%d listen=%s local=%s home=%s adapters=%d im_channels=%d im_routes=%d",
		pid, bi.String(), bs.HasModels, len(bs.Agents), boundAddr, localAddr, env.HomeDir, len(adapters), len(bindings), len(routes))

	if localAddr != boundAddr {
		fmt.Fprintf(os.Stderr, "HyperBot daemon started (version=%s, listen=%s, local=%s, agents=%d)\n", bi.Version, boundAddr, localAddr, len(bs.Agents))
	} else {
		fmt.Fprintf(os.Stderr, "HyperBot daemon started (version=%s, addr=%s, agents=%d)\n", bi.Version, boundAddr, len(bs.Agents))
	}
	if !bs.HasModels {
		fmt.Fprintln(os.Stderr, "Note: no model configured yet. Run 'HyperBot init' or attach 'HyperBot' and use /model.")
	}
	fmt.Fprintf(os.Stderr, "Home: %s\n", env.HomeDir)
	fmt.Fprintf(os.Stderr, "Gateway store: %s\n", env.GatewayDBPath)
	fmt.Fprintf(os.Stderr, "HTTP config: %s\n", env.HTTPConfigPath)
	fmt.Fprintf(os.Stderr, "IM store: %s\n", env.IMDBPath)
	fmt.Fprintf(os.Stderr, "Control file: %s\n", daemonPath)
	if len(bindings) > 0 {
		fmt.Fprintf(os.Stderr, "IM adapters (%d):\n", len(bindings))
		for _, b := range bindings {
			fmt.Fprintf(os.Stderr, "  - %s (%s)\n", b.Channel.ID(), b.Channel.Platform())
		}
		for _, r := range routes {
			scope := r.ChatType
			if scope == "" {
				scope = "*"
			}
			if r.PeerID != "" {
				scope += ":" + r.PeerID
			}
			fmt.Fprintf(os.Stderr, "    route %s [%s] -> agent %q\n", r.ChannelID, scope, r.AgentID)
		}
	} else {
		fmt.Fprintln(os.Stderr, "IM adapters: none (headless daemon ready for TUI clients)")
	}
	fmt.Fprintf(os.Stderr, "Logs: %s\nRun 'HyperBot' in another terminal to attach TUI. Press Ctrl+C to stop.\n", env.LogsDir)

	if onReady != nil {
		onReady()
	}
	g, runCtx := errgroup.WithContext(ctx)
	g.Go(func() error {
		if err := srv.Run(runCtx); err != nil && runCtx.Err() == nil {
			return err
		}
		return nil
	})
	g.Go(func() error {
		return adapter.RunAll(runCtx, adapters...)
	})
	return g.Wait()
}
