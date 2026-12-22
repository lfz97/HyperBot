package sysservice

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kardianos/service"
)

type noopProgram struct{}

func (noopProgram) Start(service.Service) error { return nil }
func (noopProgram) Stop(service.Service) error  { return nil }

type serviceManager struct {
	goos        string
	platform    func() string
	newService  func(service.Interface, *service.Config) (service.Service, error)
	isRoot      func() bool
	resolveUser func(Scope) (string, string)
	runCmd      func(ctx context.Context, name string, args ...string) (string, error)
	runCmdEnv   func(ctx context.Context, extraEnv []string, name string, args ...string) (string, error)
	lookPath    func(file string) (string, error)
	removeFile  func(path string) error
	mkdirAll    func(path string, perm os.FileMode) error
}

func defaultServiceManager() *serviceManager {
	return &serviceManager{
		goos:        runtime.GOOS,
		platform:    service.Platform,
		newService:  service.New,
		isRoot:      isRootUser,
		resolveUser: ResolveEffectiveUser,
		runCmd:      runExecCommand,
		runCmdEnv:   runExecCommandEnv,
		lookPath:    exec.LookPath,
		removeFile:  os.Remove,
		mkdirAll:    os.MkdirAll,
	}
}

func runExecCommand(ctx context.Context, name string, args ...string) (string, error) {
	return runExecCommandEnv(ctx, nil, name, args...)
}

func runExecCommandEnv(ctx context.Context, extraEnv []string, name string, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Install 注册并启动操作系统原生后台服务（基于 github.com/kardianos/service，支持重复执行以幂等更新配置）。
func Install(ctx context.Context, cfg Config) (InstallResult, error) {
	return defaultServiceManager().install(ctx, cfg)
}

// Uninstall 停止并移除已注册的操作系统服务（未安装时幂等成功）。
func Uninstall(ctx context.Context, scope Scope) (Status, error) {
	return defaultServiceManager().uninstall(ctx, scope)
}

// Start 启动已安装的操作系统服务。
func Start(ctx context.Context, scope Scope) (Status, error) {
	return defaultServiceManager().start(ctx, scope)
}

// Stop 停止正在运行的操作系统服务。
func Stop(ctx context.Context, scope Scope) (Status, error) {
	return defaultServiceManager().stop(ctx, scope)
}

// Restart 重启已安装的操作系统服务。
func Restart(ctx context.Context, scope Scope) (Status, error) {
	return defaultServiceManager().restart(ctx, scope)
}

// QueryStatus 查询操作系统服务的当前安装与运行状态。
func QueryStatus(ctx context.Context, scope Scope) (Status, error) {
	return defaultServiceManager().queryStatus(ctx, scope)
}

func (m *serviceManager) normalizeScope(scope Scope) Scope {
	if m.goos == "windows" {
		return ScopeSystem
	}
	return scope.Normalize()
}

func (m *serviceManager) requirePrivileges(scope Scope) error {
	if m.goos != "windows" && scope == ScopeSystem && !m.isRoot() {
		return fmt.Errorf("managing system-level service requires root privileges (re-run with sudo)")
	}
	return nil
}

func (m *serviceManager) newHandle(cfg Config, forInstall bool) (service.Service, string, string, error) {
	detectedPlatform := strings.TrimSpace(m.platform())
	sc := buildKardianosConfig(m.goos, detectedPlatform, cfg, forInstall)
	s, err := m.newService(noopProgram{}, sc)
	if err != nil {
		if errors.Is(err, service.ErrNoServiceSystemDetected) {
			return nil, detectedPlatform, "", fmt.Errorf("%w: %v", ErrUnsupportedOS, err)
		}
		return nil, detectedPlatform, "", err
	}
	actualPlatform := strings.TrimSpace(s.Platform())
	if actualPlatform == "" {
		actualPlatform = detectedPlatform
	}
	userHome := strings.TrimSpace(cfg.UserHome)
	if userHome == "" && cfg.Scope.Normalize() == ScopeUser {
		_, userHome = m.resolveUser(cfg.Scope)
	}
	unitPath := unitPathForPlatform(m.goos, actualPlatform, cfg.Scope, userHome)
	return s, actualPlatform, unitPath, nil
}

func (m *serviceManager) install(ctx context.Context, cfg Config) (InstallResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return InstallResult{}, ctx.Err()
	}
	scope := m.normalizeScope(cfg.Scope)
	cfg.Scope = scope
	if err := m.requirePrivileges(scope); err != nil {
		return InstallResult{}, err
	}

	effUser, effHome := m.resolveUser(scope)
	if strings.TrimSpace(cfg.UserHome) == "" {
		cfg.UserHome = effHome
	}
	if strings.TrimSpace(cfg.UserName) == "" {
		cfg.UserName = effUser
	}
	if strings.TrimSpace(cfg.EnvPath) == "" {
		cfg.EnvPath = os.Getenv("PATH")
	}

	norm, err := cfg.NormalizeForInstall()
	if err != nil {
		return InstallResult{}, err
	}
	norm.Scope = scope

	if norm.LogsDir != "" {
		if err := m.mkdirAll(norm.LogsDir, 0o755); err != nil {
			return InstallResult{}, fmt.Errorf("create logs directory %s: %w", norm.LogsDir, err)
		}
	}

	s, platform, unitPath, err := m.newHandle(norm, true)
	if err != nil {
		return InstallResult{}, err
	}

	// kardianos/service 的 Install 不覆盖已存在服务，重复安装时先停止并卸载旧定义以保证幂等覆盖。
	if _, stErr := s.Status(); !errors.Is(stErr, service.ErrNotInstalled) {
		_ = s.Stop()
		if uErr := s.Uninstall(); uErr != nil {
			if _, postErr := s.Status(); !errors.Is(postErr, service.ErrNotInstalled) {
				if unitPath != "" {
					if rmErr := m.removeFile(unitPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
						return InstallResult{}, m.wrapActionErr(scope, platform, "reinstall cleanup", uErr)
					}
				} else {
					return InstallResult{}, m.wrapActionErr(scope, platform, "reinstall cleanup", uErr)
				}
			}
		}
	}
	// 若残留了损坏的旧 unit/plist 文件（例如旧版本语法错误导致 Status 误判未安装），先清理避免 Install 报 Init already exists。
	if unitPath != "" {
		if rmErr := m.removeFile(unitPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return InstallResult{}, fmt.Errorf("remove stale service file %s: %w", unitPath, rmErr)
		}
	}
	m.stopOrphanedOpenRCSupervisor(ctx, platform, scope)

	if err := s.Install(); err != nil {
		return InstallResult{}, m.wrapActionErr(scope, platform, "install", err)
	}
	if err := s.Start(); err != nil {
		return InstallResult{}, m.wrapActionErr(scope, platform, "start", err)
	}

	st, err := m.queryHandleStatus(s, scope, platform, unitPath)
	if err != nil {
		return InstallResult{}, err
	}

	var notes []string
	if IsLikelyTempGoRunBinary(norm.Executable) {
		notes = append(notes, "Warning: executable points to a temporary 'go run' build path; build a permanent binary (e.g. './build.sh') and re-run 'HyperBot serve install'.")
	}
	if platform == "linux-systemd" && scope == ScopeUser && norm.UserName != "" {
		if _, err := m.lookPath("loginctl"); err == nil {
			if out, err := m.runCmd(ctx, "loginctl", "show-user", norm.UserName, "-p", "Linger", "--value"); err == nil && strings.EqualFold(strings.TrimSpace(out), "no") {
				notes = append(notes, fmt.Sprintf("Tip: user linger is disabled; to keep the service running after logout or reboot, run: sudo loginctl enable-linger %s", norm.UserName))
			}
		}
	}
	if platform == "darwin-launchd" && norm.LogsDir != "" {
		notes = append(notes, fmt.Sprintf("launchd logs: %s", filepath.Join(norm.LogsDir, DefaultDarwinLabel+".err.log")))
	}

	return InstallResult{Status: st, Notes: notes}, nil
}

func (m *serviceManager) uninstall(ctx context.Context, scope Scope) (Status, error) {
	if ctx != nil && ctx.Err() != nil {
		return Status{}, ctx.Err()
	}
	scope = m.normalizeScope(scope)
	if err := m.requirePrivileges(scope); err != nil {
		return Status{}, err
	}
	s, platform, unitPath, err := m.newHandle(Config{Scope: scope}, false)
	if err != nil {
		return Status{}, err
	}

	notInstalled := Status{
		Backend:     platform,
		Scope:       scope,
		ServiceName: displayServiceName(m.goos, platform),
		UnitPath:    unitPath,
		Installed:   false,
		Running:     false,
		Enabled:     false,
		State:       "not installed",
	}

	if _, stErr := s.Status(); errors.Is(stErr, service.ErrNotInstalled) {
		if unitPath != "" {
			if rmErr := m.removeFile(unitPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				return Status{}, fmt.Errorf("remove stale service file %s: %w", unitPath, rmErr)
			}
		}
		m.stopOrphanedOpenRCSupervisor(ctx, platform, scope)
		return notInstalled, nil
	}

	_ = s.Stop()
	m.stopOrphanedOpenRCSupervisor(ctx, platform, scope)
	if err := s.Uninstall(); err != nil {
		if !isNotInstalledErr(err) {
			// 若旧 unit 文件本身已损坏导致 systemctl disable 失败，尝试直接删除文件并确认卸载完成。
			cleaned := false
			if unitPath != "" {
				if rmErr := m.removeFile(unitPath); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
					if _, postErr := s.Status(); errors.Is(postErr, service.ErrNotInstalled) {
						cleaned = true
					}
				}
			}
			if !cleaned {
				return Status{}, m.wrapActionErr(scope, platform, "uninstall", err)
			}
		}
	}
	return notInstalled, nil
}

func (m *serviceManager) start(ctx context.Context, scope Scope) (Status, error) {
	if ctx != nil && ctx.Err() != nil {
		return Status{}, ctx.Err()
	}
	scope = m.normalizeScope(scope)
	if err := m.requirePrivileges(scope); err != nil {
		return Status{}, err
	}
	s, platform, unitPath, err := m.newHandle(Config{Scope: scope}, false)
	if err != nil {
		return Status{}, err
	}

	cur, stErr := s.Status()
	if errors.Is(stErr, service.ErrNotInstalled) {
		return Status{}, notInstalledActionErr(scope, platform)
	}
	if stErr == nil && cur == service.StatusRunning {
		return m.queryHandleStatus(s, scope, platform, unitPath)
	}
	if err := s.Start(); err != nil {
		return Status{}, m.wrapActionErr(scope, platform, "start", err)
	}
	return m.queryHandleStatus(s, scope, platform, unitPath)
}

func (m *serviceManager) stop(ctx context.Context, scope Scope) (Status, error) {
	if ctx != nil && ctx.Err() != nil {
		return Status{}, ctx.Err()
	}
	scope = m.normalizeScope(scope)
	if err := m.requirePrivileges(scope); err != nil {
		return Status{}, err
	}
	s, platform, unitPath, err := m.newHandle(Config{Scope: scope}, false)
	if err != nil {
		return Status{}, err
	}

	cur, stErr := s.Status()
	if errors.Is(stErr, service.ErrNotInstalled) {
		return Status{}, notInstalledActionErr(scope, platform)
	}
	if stErr == nil && cur == service.StatusStopped {
		return m.queryHandleStatus(s, scope, platform, unitPath)
	}
	if err := s.Stop(); err != nil {
		return Status{}, m.wrapActionErr(scope, platform, "stop", err)
	}
	return m.queryHandleStatus(s, scope, platform, unitPath)
}

func (m *serviceManager) restart(ctx context.Context, scope Scope) (Status, error) {
	if ctx != nil && ctx.Err() != nil {
		return Status{}, ctx.Err()
	}
	scope = m.normalizeScope(scope)
	if err := m.requirePrivileges(scope); err != nil {
		return Status{}, err
	}
	s, platform, unitPath, err := m.newHandle(Config{Scope: scope}, false)
	if err != nil {
		return Status{}, err
	}

	cur, stErr := s.Status()
	if errors.Is(stErr, service.ErrNotInstalled) {
		return Status{}, notInstalledActionErr(scope, platform)
	}
	// Windows SCM 与 macOS launchd 在服务未运行时调用 Restart（先 Stop 再 Start）会报错，停机或失败态改为直接 Start。
	var actErr error
	if stErr == nil && cur == service.StatusRunning {
		actErr = s.Restart()
	} else {
		actErr = s.Start()
	}
	if actErr != nil {
		return Status{}, m.wrapActionErr(scope, platform, "restart", actErr)
	}
	return m.queryHandleStatus(s, scope, platform, unitPath)
}

func (m *serviceManager) queryStatus(ctx context.Context, scope Scope) (Status, error) {
	if ctx != nil && ctx.Err() != nil {
		return Status{}, ctx.Err()
	}
	scope = m.normalizeScope(scope)
	s, platform, unitPath, err := m.newHandle(Config{Scope: scope}, false)
	if err != nil {
		return Status{}, err
	}
	return m.queryHandleStatus(s, scope, platform, unitPath)
}

func (m *serviceManager) queryHandleStatus(s service.Service, scope Scope, platform, unitPath string) (Status, error) {
	st := Status{
		Backend:     platform,
		Scope:       scope,
		ServiceName: displayServiceName(m.goos, platform),
		UnitPath:    unitPath,
		State:       "unknown",
	}

	raw, err := s.Status()
	if errors.Is(err, service.ErrNotInstalled) {
		st.State = "not installed"
		return st, nil
	}
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "failed") {
			st.Installed = true
			st.Enabled = true
			st.Running = false
			st.State = "failed"
			st.Detail = err.Error()
			return st, nil
		}
		return Status{}, m.wrapActionErr(scope, platform, "status", err)
	}

	st.Installed = true
	st.Enabled = true
	switch raw {
	case service.StatusRunning:
		st.Running = true
		st.State = "running"
	case service.StatusStopped:
		st.Running = false
		st.State = "stopped"
	default:
		st.State = "unknown"
	}
	return st, nil
}

func isNotInstalledErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, service.ErrNotInstalled) || errors.Is(err, os.ErrNotExist) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "not installed") || strings.Contains(lower, "does not exist")
}

func notInstalledActionErr(scope Scope, platform string) error {
	hint := "run 'HyperBot serve install' first"
	if scope == ScopeSystem && platform != "windows-service" {
		hint = "run 'sudo HyperBot serve install --system' first"
	}
	return fmt.Errorf("HyperBot service (%s, scope=%s) is not installed (%s)", platform, scope, hint)
}

// stopOrphanedOpenRCSupervisor 在 OpenRC 场景下兜底停止残留的 supervise-daemon 进程。
// 当历史 init 脚本损坏导致首次 start 失败时，OpenRC 状态会停在 stopped 但 supervise-daemon 仍在后台运行，
// 后续 rc-service stop 不会停止该孤儿进程，重装后的 rc-service start 会报 "already running"。
func (m *serviceManager) stopOrphanedOpenRCSupervisor(ctx context.Context, platform string, scope Scope) {
	if platform != "linux-openrc" || scope != ScopeSystem {
		return
	}
	if m.lookPath == nil || m.runCmdEnv == nil {
		return
	}
	if _, err := m.lookPath("supervise-daemon"); err != nil {
		return
	}
	_, _ = m.runCmdEnv(ctx, []string{"RC_SVCNAME=" + DefaultLinuxServiceName}, "supervise-daemon", DefaultLinuxServiceName, "--stop")
}

func (m *serviceManager) wrapActionErr(scope Scope, platform, op string, err error) error {
	if err == nil {
		return nil
	}
	msg := fmt.Sprintf("service %s (%s) failed: %v", op, platform, err)
	lower := strings.ToLower(err.Error())
	switch platform {
	case "linux-systemd":
		if scope == ScopeUser {
			msg += fmt.Sprintf("; hint: inspect with 'systemctl --user status %s' or 'journalctl --user -u %s -n 30' (or install system-wide with 'sudo HyperBot serve install --system')", DefaultLinuxUnitName, DefaultLinuxUnitName)
		} else {
			msg += fmt.Sprintf("; hint: inspect with 'systemctl status %s' or 'journalctl -u %s -n 30'", DefaultLinuxUnitName, DefaultLinuxUnitName)
		}
	case "linux-openrc":
		if scope == ScopeUser {
			msg += "; hint: OpenRC only supports system-level services; re-run with 'sudo HyperBot serve install --system'"
		} else {
			msg += fmt.Sprintf("; hint: inspect with 'rc-service %s status'", DefaultLinuxServiceName)
		}
	case "windows-service":
		if strings.Contains(lower, "access is denied") {
			msg += "; hint: run from an elevated Administrator terminal"
		}
	}
	return errors.New(msg)
}
