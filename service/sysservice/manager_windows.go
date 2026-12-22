//go:build windows

package sysservice

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	winControlTimeout = 15 * time.Second
	winPollInterval   = 250 * time.Millisecond
)

func connectSCM() (*mgr.Mgr, error) {
	m, err := mgr.Connect()
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return nil, fmt.Errorf("Windows Service management requires Administrator privileges (open PowerShell/CMD as Administrator): %w", err)
		}
		return nil, fmt.Errorf("connect to Windows Service Control Manager: %w", err)
	}
	return m, nil
}

func isServiceMissing(err error) bool {
	return errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST)
}

// Install 注册并启动 Windows Service（SCM 系统服务，自动固化 --home 与 --workdir）。
func Install(ctx context.Context, cfg Config) (InstallResult, error) {
	cfg.Scope = ScopeSystem
	norm, err := cfg.NormalizeForInstall()
	if err != nil {
		return InstallResult{}, err
	}

	m, err := connectSCM()
	if err != nil {
		return InstallResult{}, err
	}
	defer m.Disconnect()

	// 若同名服务已存在，先优雅停止并删除，再以最新可执行路径与参数重建（保证重装幂等）。
	if existing, err := m.OpenService(DefaultWindowsServiceName); err == nil {
		_ = stopAndWait(ctx, existing)
		if delErr := existing.Delete(); delErr != nil && !errors.Is(delErr, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
			_ = existing.Close()
			return InstallResult{}, fmt.Errorf("delete existing Windows service %q: %w", DefaultWindowsServiceName, delErr)
		}
		_ = existing.Close()
	} else if !isServiceMissing(err) {
		return InstallResult{}, fmt.Errorf("open existing Windows service %q: %w", DefaultWindowsServiceName, err)
	}

	args := BuildServeArgs(norm)
	scmCfg := mgr.Config{
		DisplayName: DefaultDisplayName,
		Description: DefaultDescription,
		StartType:   mgr.StartAutomatic,
	}

	var s *mgr.Service
	deadline := time.Now().Add(5 * time.Second)
	for {
		s, err = m.CreateService(DefaultWindowsServiceName, norm.Executable, scmCfg, args...)
		if err == nil {
			break
		}
		if (errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) || errors.Is(err, windows.ERROR_SERVICE_EXISTS)) && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return InstallResult{}, ctx.Err()
			case <-time.After(winPollInterval):
				continue
			}
		}
		return InstallResult{}, fmt.Errorf("create Windows service %q: %w", DefaultWindowsServiceName, err)
	}
	defer s.Close()

	var notes []string
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
	}, 86400); err != nil {
		notes = append(notes, fmt.Sprintf("Note: failed to configure failure recovery actions: %v", err))
	}
	if IsLikelyTempGoRunBinary(norm.Executable) {
		notes = append(notes, "Warning: executable points to a temporary 'go run' build path; build a permanent HyperBot.exe (e.g. '.\\build.ps1') and re-run 'HyperBot.exe serve install'.")
	}

	if err := s.Start(); err != nil {
		return InstallResult{}, fmt.Errorf("start Windows service %q: %w", DefaultWindowsServiceName, err)
	}
	if err := waitServiceState(ctx, s, svc.Running); err != nil {
		return InstallResult{}, fmt.Errorf("wait for Windows service %q to start: %w", DefaultWindowsServiceName, err)
	}

	st, err := statusFromService(s)
	if err != nil {
		return InstallResult{}, err
	}
	return InstallResult{Status: st, Notes: notes}, nil
}

// Uninstall 停止并卸载 Windows Service。
func Uninstall(ctx context.Context, _ Scope) (Status, error) {
	m, err := connectSCM()
	if err != nil {
		return Status{}, err
	}
	defer m.Disconnect()

	st := Status{
		Backend:     "windows-scm",
		Scope:       ScopeSystem,
		ServiceName: DefaultWindowsServiceName,
		State:       "not installed",
	}

	s, err := m.OpenService(DefaultWindowsServiceName)
	if err != nil {
		if isServiceMissing(err) {
			return st, nil
		}
		return Status{}, fmt.Errorf("open Windows service %q: %w", DefaultWindowsServiceName, err)
	}
	defer s.Close()

	_ = stopAndWait(ctx, s)
	if err := s.Delete(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		return Status{}, fmt.Errorf("delete Windows service %q: %w", DefaultWindowsServiceName, err)
	}
	return st, nil
}

// Start 启动已注册的 Windows Service。
func Start(ctx context.Context, _ Scope) (Status, error) {
	m, err := connectSCM()
	if err != nil {
		return Status{}, err
	}
	defer m.Disconnect()

	s, err := m.OpenService(DefaultWindowsServiceName)
	if err != nil {
		if isServiceMissing(err) {
			return Status{}, fmt.Errorf("Windows service %q is not installed (run 'HyperBot.exe serve install' first)", DefaultWindowsServiceName)
		}
		return Status{}, err
	}
	defer s.Close()

	cur, err := s.Query()
	if err == nil && cur.State == svc.Running {
		return statusFromService(s)
	}
	if err := s.Start(); err != nil {
		return Status{}, fmt.Errorf("start Windows service %q: %w", DefaultWindowsServiceName, err)
	}
	if err := waitServiceState(ctx, s, svc.Running); err != nil {
		return Status{}, err
	}
	return statusFromService(s)
}

// Stop 停止正在运行的 Windows Service。
func Stop(ctx context.Context, _ Scope) (Status, error) {
	m, err := connectSCM()
	if err != nil {
		return Status{}, err
	}
	defer m.Disconnect()

	s, err := m.OpenService(DefaultWindowsServiceName)
	if err != nil {
		if isServiceMissing(err) {
			return Status{}, fmt.Errorf("Windows service %q is not installed (run 'HyperBot.exe serve install' first)", DefaultWindowsServiceName)
		}
		return Status{}, err
	}
	defer s.Close()

	if err := stopAndWait(ctx, s); err != nil {
		return Status{}, err
	}
	return statusFromService(s)
}

// Restart 重启已注册的 Windows Service。
func Restart(ctx context.Context, _ Scope) (Status, error) {
	m, err := connectSCM()
	if err != nil {
		return Status{}, err
	}
	defer m.Disconnect()

	s, err := m.OpenService(DefaultWindowsServiceName)
	if err != nil {
		if isServiceMissing(err) {
			return Status{}, fmt.Errorf("Windows service %q is not installed (run 'HyperBot.exe serve install' first)", DefaultWindowsServiceName)
		}
		return Status{}, err
	}
	defer s.Close()

	if err := stopAndWait(ctx, s); err != nil {
		return Status{}, err
	}
	if err := s.Start(); err != nil {
		return Status{}, fmt.Errorf("start Windows service %q: %w", DefaultWindowsServiceName, err)
	}
	if err := waitServiceState(ctx, s, svc.Running); err != nil {
		return Status{}, err
	}
	return statusFromService(s)
}

// QueryStatus 查询 Windows Service 安装与运行状态（以只读权限连接 SCM，无需管理员终端即可查询）。
func QueryStatus(_ context.Context, _ Scope) (Status, error) {
	scHandle, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return Status{}, fmt.Errorf("connect to Windows Service Control Manager: %w", err)
	}
	m := &mgr.Mgr{Handle: scHandle}
	defer m.Disconnect()

	namePtr, err := windows.UTF16PtrFromString(DefaultWindowsServiceName)
	if err != nil {
		return Status{}, err
	}
	svcHandle, err := windows.OpenService(m.Handle, namePtr, windows.SERVICE_QUERY_STATUS|windows.SERVICE_QUERY_CONFIG)
	if err != nil {
		if isServiceMissing(err) {
			return Status{
				Backend:     "windows-scm",
				Scope:       ScopeSystem,
				ServiceName: DefaultWindowsServiceName,
				State:       "not installed",
			}, nil
		}
		return Status{}, fmt.Errorf("open Windows service %q: %w", DefaultWindowsServiceName, err)
	}
	s := &mgr.Service{Name: DefaultWindowsServiceName, Handle: svcHandle}
	defer s.Close()
	return statusFromService(s)
}

func stopAndWait(ctx context.Context, s *mgr.Service) error {
	cur, err := s.Query()
	if err == nil && cur.State == svc.Stopped {
		return nil
	}
	if _, err := s.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return fmt.Errorf("stop Windows service %q: %w", DefaultWindowsServiceName, err)
	}
	return waitServiceState(ctx, s, svc.Stopped)
}

func waitServiceState(ctx context.Context, s *mgr.Service, want svc.State) error {
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := time.Now().Add(winControlTimeout)
	for {
		st, err := s.Query()
		if err != nil {
			return err
		}
		if st.State == want {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for Windows service state %s (current: %s)", formatWinState(want), formatWinState(st.State))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(winPollInterval):
		}
	}
}

func statusFromService(s *mgr.Service) (Status, error) {
	q, err := s.Query()
	if err != nil {
		return Status{}, err
	}
	enabled := true
	if cfg, err := s.Config(); err == nil {
		enabled = cfg.StartType != mgr.StartDisabled
	}
	return Status{
		Backend:     "windows-scm",
		Scope:       ScopeSystem,
		ServiceName: DefaultWindowsServiceName,
		Installed:   true,
		Running:     q.State == svc.Running,
		Enabled:     enabled,
		State:       formatWinState(q.State),
	}, nil
}

func formatWinState(state svc.State) string {
	switch state {
	case svc.Stopped:
		return "stopped"
	case svc.StartPending:
		return "start_pending"
	case svc.StopPending:
		return "stop_pending"
	case svc.Running:
		return "running"
	case svc.ContinuePending:
		return "continue_pending"
	case svc.PausePending:
		return "pause_pending"
	case svc.Paused:
		return "paused"
	default:
		return fmt.Sprintf("unknown(%d)", state)
	}
}
