//go:build !windows

package sysservice

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// RunInteractiveOrService 在非 Windows 平台上直接监听 SIGINT/SIGTERM 并以前台方式运行守护进程。
// Linux systemd (Type=simple) 与 macOS launchd 均直接以前台进程托管并通过 SIGTERM 优雅停机。
func RunInteractiveOrService(_ string, run func(ctx context.Context, onReady func()) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, func() {})
}
