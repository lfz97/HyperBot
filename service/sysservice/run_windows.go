//go:build windows

package sysservice

import (
	"context"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/windows/svc"
)

// RunInteractiveOrService 自动识别当前进程是否由 Windows SCM（服务控制管理器）拉起：
//   - 交互式终端启动：直接监听中断信号并前台运行；
//   - Windows Service 启动：接管 SCM 控制循环（StartPending -> Running -> StopPending），
//     在 onReady 回调后才向 SCM 报告 Running，并在收到 Stop/Shutdown 时取消 ctx 完成优雅收尾。
func RunInteractiveOrService(serviceName string, run func(ctx context.Context, onReady func()) error) error {
	isService, err := svc.IsWindowsService()
	if err != nil || !isService {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return run(ctx, func() {})
	}

	name := strings.TrimSpace(serviceName)
	if name == "" {
		name = DefaultWindowsServiceName
	}
	h := &windowsServiceHandler{run: run}
	if err := svc.Run(name, h); err != nil {
		return err
	}
	return h.runErr
}

type windowsServiceHandler struct {
	run    func(ctx context.Context, onReady func()) error
	runErr error
}

func (h *windowsServiceHandler) Execute(_ []string, req <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown

	changes <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan struct{})
	var readyOnce sync.Once
	onReady := func() {
		readyOnce.Do(func() { close(readyCh) })
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- h.run(ctx, onReady)
	}()

	state := svc.StartPending
	stopping := false

	for {
		select {
		case <-readyCh:
			readyCh = nil
			if !stopping {
				state = svc.Running
				changes <- svc.Status{State: svc.Running, Accepts: accepted}
			}

		case err := <-errCh:
			h.runErr = err
			if !stopping {
				changes <- svc.Status{State: svc.StopPending}
			}
			if err != nil && !stopping {
				// 返回非零退出码以便 Windows SCM 触发预设的失败自动重启策略。
				return false, 1
			}
			return false, 0

		case c, ok := <-req:
			if !ok {
				cancel()
				h.runErr = <-errCh
				return false, 0
			}
			switch c.Cmd {
			case svc.Interrogate:
				if state == svc.Running {
					changes <- svc.Status{State: state, Accepts: accepted}
				} else {
					changes <- svc.Status{State: state}
				}
			case svc.Stop, svc.Shutdown:
				if !stopping {
					stopping = true
					state = svc.StopPending
					changes <- svc.Status{State: svc.StopPending}
					cancel()
				}
			}
		}
	}
}
