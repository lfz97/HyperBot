package boot

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"time"

	"HyperBot/service/adapter/httpapi"
	"HyperBot/service/api"
	"HyperBot/service/layout"
	"HyperBot/service/logx"
	"HyperBot/service/tui"
)

func discoverHealthyDaemon(stateDir string, hc *http.Client) (httpapi.DaemonInfo, error) {
	daemonPath := filepath.Join(stateDir, layout.DaemonStateFile)
	info, err := httpapi.ReadDaemonInfo(daemonPath)
	if err != nil {
		return httpapi.DaemonInfo{}, fmt.Errorf("HyperBot serve is not running (checked %s). Please start the daemon first with: HyperBot serve", daemonPath)
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := httpapi.ProbeHealth(probeCtx, info, hc); err != nil {
		return httpapi.DaemonInfo{}, fmt.Errorf("HyperBot serve is not reachable at %s (%v). Please start or restart: HyperBot serve", info.Addr, err)
	}
	return info, nil
}

func formatDaemonVersion(info httpapi.DaemonInfo) string {
	return (api.BuildInfo{Version: info.Version, Commit: info.Commit}).String()
}

// TUI 以严格纯客户端模式启动 TUI，通过 <HYPERBOT_HOME>/state/daemon.json 附着到常驻 HyperBot serve 进程。
func TUI(opts EnvOptions) error {
	homeDir, err := ResolveHomeDirWith(opts.HomeDir)
	if err != nil {
		return err
	}
	info, err := discoverHealthyDaemon(layout.NewHome(homeDir).StateDir(), nil)
	if err != nil {
		return err
	}

	env, err := PrepareProcessEnvWithOptions(logx.ModeTUI, opts)
	if err != nil {
		return err
	}
	defer env.Close()

	tuiCfg, err := tui.LoadOrCreateConfig(env.TUIConfigPath)
	if err != nil {
		return err
	}

	bi := api.CurrentBuildInfo()
	logx.TUI().Infof("tui attaching: daemon=%s client_version=%s daemon_version=%s user=%s home=%s", info.Addr, bi.Version, info.Version, tuiCfg.UserID, env.HomeDir)
	if (info.Version != "" && info.Version != bi.Version) || (info.Commit != "" && bi.Commit != "" && info.Commit != bi.Commit) {
		logx.TUI().Warnf("version mismatch: client=%s daemon=%s (consider restarting HyperBot serve)", bi.String(), formatDaemonVersion(info))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	remote := httpapi.NewRemoteClient(info.Addr, info.Token, httpapi.WithUserID(tuiCfg.UserID))
	remote.Start(ctx)
	defer remote.Close()

	tui.NewTUI(
		remote,
		tui.WithUserID(tuiCfg.UserID),
		tui.WithLastAgent(tuiCfg.LastAgent),
		tui.WithOnAgentChange(func(agentID string) {
			tuiCfg.LastAgent = agentID
			if err := tui.SaveConfig(env.TUIConfigPath, tuiCfg); err != nil {
				logx.TUI().Warnf("persist last_agent (%s) failed: %v", agentID, err)
			}
		}),
	).Run()
	logx.TUI().Infof("tui detached: user=%s", tuiCfg.UserID)
	return nil
}
