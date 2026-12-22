package sysservice

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/kardianos/service"
)

var (
	isInteractiveRuntime = service.Interactive
	newRunService        = service.New
)

// RunInteractiveOrService 自动区分前台交互运行与系统服务管理器（Windows SCM / systemd / launchd）托管运行：
//   - 前台交互模式：直接监听 SIGINT/SIGTERM 并运行 run；
//   - 系统服务模式：通过 github.com/kardianos/service 接入原生服务生命周期（含 Windows SCM 就绪与停止握手）。
func RunInteractiveOrService(serviceName string, run func(ctx context.Context, onReady func()) error) error {
	if isInteractiveRuntime() {
		return runInteractive(run)
	}
	return runUnderServiceManager(runtime.GOOS, serviceName, run, newRunService)
}

func runInteractive(run func(ctx context.Context, onReady func()) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, nil)
}

func runUnderServiceManager(
	goos string,
	serviceName string,
	run func(ctx context.Context, onReady func()) error,
	factory func(service.Interface, *service.Config) (service.Service, error),
) error {
	name := strings.TrimSpace(serviceName)
	if name == "" {
		name = defaultServiceName(goos)
	}
	prg := newServiceProgram(goos, run)
	sc := &service.Config{
		Name:        name,
		DisplayName: DefaultDisplayName,
		Description: DefaultDescription,
		Option: service.KeyValue{
			"RunWait": prg.waitUnix,
		},
	}
	s, err := factory(prg, sc)
	if err != nil {
		if errors.Is(err, service.ErrNoServiceSystemDetected) {
			return runInteractive(run)
		}
		return err
	}
	return s.Run()
}

type serviceProgram struct {
	goos string
	run  func(ctx context.Context, onReady func()) error

	mu       sync.Mutex
	cancel   context.CancelFunc
	ready    bool
	stopping bool
	runErr   error

	readyCh  chan struct{}
	errCh    chan error
	doneCh   chan struct{}
	stopOnce sync.Once
}

func newServiceProgram(goos string, run func(ctx context.Context, onReady func()) error) *serviceProgram {
	return &serviceProgram{
		goos:    goos,
		run:     run,
		readyCh: make(chan struct{}),
		errCh:   make(chan error, 1),
		doneCh:  make(chan struct{}),
	}
}

// Start 在后台拉起 daemon 主循环，并等待 onReady（绑定端口 + 写入 daemon.json）或启动失败后返回，
// 使 Windows SCM 在 StartPending 期间能准确感知启动成功或快速失败。
func (p *serviceProgram) Start(s service.Service) error {
	ctx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	p.cancel = cancel
	p.mu.Unlock()

	var readyOnce sync.Once
	onReady := func() {
		readyOnce.Do(func() {
			p.mu.Lock()
			p.ready = true
			p.mu.Unlock()
			close(p.readyCh)
		})
	}

	go func() {
		defer close(p.doneCh)
		err := p.run(ctx, onReady)

		p.mu.Lock()
		p.runErr = err
		wasReady := p.ready
		wasStopping := p.stopping
		p.mu.Unlock()

		p.errCh <- err
		// Windows SCM 的 Execute 循环仅在收到 Stop/Shutdown 控制请求时退出；
		// 若服务就绪后主循环自行退出，主动触发 SCM 停止，避免服务僵死在 Running 状态。
		if p.goos == "windows" && wasReady && !wasStopping && s != nil {
			go func() { _ = s.Stop() }()
		}
	}()

	select {
	case <-p.readyCh:
		return nil
	case err := <-p.errCh:
		return err
	}
}

// Stop 触发 daemon 优雅退出并等待收尾完成。
func (p *serviceProgram) Stop(_ service.Service) error {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		p.stopping = true
		cancel := p.cancel
		p.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	})
	<-p.doneCh
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.runErr
}

// Shutdown 实现 service.Shutdowner，在 Windows 系统关机时走同一优雅停机路径。
func (p *serviceProgram) Shutdown(s service.Service) error {
	return p.Stop(s)
}

func (p *serviceProgram) waitUnix() {
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	select {
	case <-sigCh:
	case <-p.doneCh:
	}
}
