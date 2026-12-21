package boot

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"HyperBot/service/daemon"
	"HyperBot/service/gateway"
	"HyperBot/service/tui"
)

func discoverHealthyDaemon(configDir string, hc *http.Client) (daemon.DaemonInfo, error) {
	daemonPath := filepath.Join(configDir, daemon.DefaultDaemonFile)
	info, err := daemon.ReadDaemonInfo(daemonPath)
	if err != nil {
		return daemon.DaemonInfo{}, fmt.Errorf("HyperBot serve is not running (checked %s). Please start the daemon first with: HyperBot serve", daemonPath)
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := daemon.ProbeHealth(probeCtx, info, hc); err != nil {
		return daemon.DaemonInfo{}, fmt.Errorf("HyperBot serve is not reachable at %s (%v). Please start or restart: HyperBot serve", info.Addr, err)
	}
	return info, nil
}

// Boot 以严格纯客户端模式启动 TUI，通过 .hyperbot/daemon.json 附着到常驻 HyperBot serve 进程。
func Boot() error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to get executable directory: %w", err)
	}
	configDir := filepath.Join(filepath.Dir(exePath), gateway.DefaultConfigFolder)
	info, err := discoverHealthyDaemon(configDir, nil)
	if err != nil {
		return err
	}

	env, err := PrepareProcessEnv()
	if err != nil {
		return err
	}
	defer env.Close()

	tuiCfg, err := tui.LoadOrCreateConfig(filepath.Join(env.ConfigDir, tui.DefaultConfigFile))
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	remote := daemon.NewRemoteClient(info.Addr, info.Token, daemon.WithUserID(tuiCfg.UserID))
	remote.Start(ctx)
	defer remote.Close()

	tui.NewTui(remote, tui.WithUserID(tuiCfg.UserID)).Run()
	return nil
}
