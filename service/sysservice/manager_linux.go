//go:build linux

package sysservice

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"HyperBot/service/fsutil"
)

type linuxManager struct {
	runCmd           func(ctx context.Context, name string, args ...string) (string, error)
	lookPath         func(file string) (string, error)
	geteuid          func() int
	unitPathOverride string
}

func defaultLinuxManager() *linuxManager {
	return &linuxManager{
		runCmd:   runExecCommand,
		lookPath: exec.LookPath,
		geteuid:  os.Geteuid,
	}
}

func runExecCommand(ctx context.Context, name string, args ...string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Install 注册并启动 Linux systemd 服务（默认用户级 ~/.config/systemd/user，ScopeSystem 写入 /etc/systemd/system）。
func Install(ctx context.Context, cfg Config) (InstallResult, error) {
	return defaultLinuxManager().install(ctx, cfg)
}

// Uninstall 停止并移除 Linux systemd 服务。
func Uninstall(ctx context.Context, scope Scope) (Status, error) {
	return defaultLinuxManager().uninstall(ctx, scope)
}

// Start 启动已安装的 Linux systemd 服务。
func Start(ctx context.Context, scope Scope) (Status, error) {
	return defaultLinuxManager().start(ctx, scope)
}

// Stop 停止正在运行的 Linux systemd 服务。
func Stop(ctx context.Context, scope Scope) (Status, error) {
	return defaultLinuxManager().stop(ctx, scope)
}

// Restart 重启已安装的 Linux systemd 服务。
func Restart(ctx context.Context, scope Scope) (Status, error) {
	return defaultLinuxManager().restart(ctx, scope)
}

// QueryStatus 查询 Linux systemd 服务安装与运行状态。
func QueryStatus(ctx context.Context, scope Scope) (Status, error) {
	return defaultLinuxManager().queryStatus(ctx, scope)
}

func (m *linuxManager) resolveUnitPath(scope Scope, userHome string) (string, error) {
	if strings.TrimSpace(m.unitPathOverride) != "" {
		return m.unitPathOverride, nil
	}
	if scope.Normalize() == ScopeUser && strings.TrimSpace(userHome) == "" {
		_, userHome = ResolveEffectiveUser(scope)
	}
	return SystemdUnitPath(scope, userHome)
}

func (m *linuxManager) ensureSystemd(scope Scope, requireRootForSystem bool) error {
	if requireRootForSystem && scope.Normalize() == ScopeSystem && m.geteuid() != 0 {
		return fmt.Errorf("managing system-level systemd service requires root privileges (re-run with sudo)")
	}
	if _, err := m.lookPath("systemctl"); err != nil {
		return fmt.Errorf("systemctl not found in PATH: systemd is required on Linux (%w)", err)
	}
	return nil
}

func (m *linuxManager) systemctl(ctx context.Context, scope Scope, args ...string) (string, error) {
	fullArgs := args
	if scope.Normalize() == ScopeUser {
		fullArgs = append([]string{"--user"}, args...)
	}
	return m.runCmd(ctx, "systemctl", fullArgs...)
}

func wrapSystemctlErr(scope Scope, op, out string, err error) error {
	msg := fmt.Sprintf("systemctl %s failed: %v", op, err)
	if out != "" {
		msg += " (" + out + ")"
	}
	if scope.Normalize() == ScopeUser && (strings.Contains(out, "Failed to connect to bus") || strings.Contains(out, "No medium found")) {
		msg += "; hint: ensure a systemd user session is active (XDG_RUNTIME_DIR=/run/user/$(id -u)), or install with --system using sudo"
	}
	return errors.New(msg)
}

func (m *linuxManager) install(ctx context.Context, cfg Config) (InstallResult, error) {
	scope := cfg.Scope.Normalize()
	if err := m.ensureSystemd(scope, true); err != nil {
		return InstallResult{}, err
	}

	effUser, effHome := ResolveEffectiveUser(scope)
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
	unitPath, err := m.resolveUnitPath(norm.Scope, norm.UserHome)
	if err != nil {
		return InstallResult{}, err
	}
	content, err := RenderSystemdUnit(norm)
	if err != nil {
		return InstallResult{}, err
	}
	if err := fsutil.WriteFileAtomic(unitPath, []byte(content), 0o644); err != nil {
		return InstallResult{}, fmt.Errorf("write systemd unit %s: %w", unitPath, err)
	}

	if out, err := m.systemctl(ctx, norm.Scope, "daemon-reload"); err != nil {
		return InstallResult{}, wrapSystemctlErr(norm.Scope, "daemon-reload", out, err)
	}
	if out, err := m.systemctl(ctx, norm.Scope, "enable", DefaultLinuxUnitName); err != nil {
		return InstallResult{}, wrapSystemctlErr(norm.Scope, "enable", out, err)
	}
	if out, err := m.systemctl(ctx, norm.Scope, "restart", DefaultLinuxUnitName); err != nil {
		return InstallResult{}, wrapSystemctlErr(norm.Scope, "restart", out, err)
	}

	st, err := m.queryStatusWithPath(ctx, norm.Scope, unitPath)
	if err != nil {
		return InstallResult{}, err
	}

	var notes []string
	if IsLikelyTempGoRunBinary(norm.Executable) {
		notes = append(notes, "Warning: executable points to a temporary 'go run' build path; build a permanent binary (e.g. './build.sh') and re-run 'HyperBot serve install'.")
	}
	if norm.Scope == ScopeUser && norm.UserName != "" {
		if _, err := m.lookPath("loginctl"); err == nil {
			if out, err := m.runCmd(ctx, "loginctl", "show-user", norm.UserName, "-p", "Linger", "--value"); err == nil && strings.EqualFold(strings.TrimSpace(out), "no") {
				notes = append(notes, fmt.Sprintf("Tip: user linger is disabled; to keep the service running after logout or reboot, run: sudo loginctl enable-linger %s", norm.UserName))
			}
		}
	}
	return InstallResult{Status: st, Notes: notes}, nil
}

func (m *linuxManager) uninstall(ctx context.Context, scope Scope) (Status, error) {
	scope = scope.Normalize()
	if err := m.ensureSystemd(scope, true); err != nil {
		return Status{}, err
	}
	unitPath, err := m.resolveUnitPath(scope, "")
	if err != nil {
		return Status{}, err
	}

	_, _ = m.systemctl(ctx, scope, "disable", "--now", DefaultLinuxUnitName)
	if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
		return Status{}, fmt.Errorf("remove systemd unit %s: %w", unitPath, err)
	}
	_, _ = m.systemctl(ctx, scope, "daemon-reload")
	_, _ = m.systemctl(ctx, scope, "reset-failed", DefaultLinuxUnitName)

	return Status{
		Backend:     "systemd",
		Scope:       scope,
		ServiceName: DefaultLinuxUnitName,
		UnitPath:    unitPath,
		Installed:   false,
		Running:     false,
		Enabled:     false,
		State:       "not installed",
	}, nil
}

func (m *linuxManager) control(ctx context.Context, scope Scope, op string) (Status, error) {
	scope = scope.Normalize()
	if err := m.ensureSystemd(scope, true); err != nil {
		return Status{}, err
	}
	unitPath, err := m.resolveUnitPath(scope, "")
	if err != nil {
		return Status{}, err
	}
	if _, err := os.Stat(unitPath); err != nil {
		if os.IsNotExist(err) {
			return Status{}, fmt.Errorf("systemd unit %s is not installed (run 'HyperBot serve install' first)", unitPath)
		}
		return Status{}, err
	}
	if out, err := m.systemctl(ctx, scope, op, DefaultLinuxUnitName); err != nil {
		return Status{}, wrapSystemctlErr(scope, op, out, err)
	}
	return m.queryStatusWithPath(ctx, scope, unitPath)
}

func (m *linuxManager) start(ctx context.Context, scope Scope) (Status, error) {
	return m.control(ctx, scope, "start")
}

func (m *linuxManager) stop(ctx context.Context, scope Scope) (Status, error) {
	return m.control(ctx, scope, "stop")
}

func (m *linuxManager) restart(ctx context.Context, scope Scope) (Status, error) {
	return m.control(ctx, scope, "restart")
}

func (m *linuxManager) queryStatus(ctx context.Context, scope Scope) (Status, error) {
	scope = scope.Normalize()
	unitPath, err := m.resolveUnitPath(scope, "")
	if err != nil {
		return Status{}, err
	}
	return m.queryStatusWithPath(ctx, scope, unitPath)
}

func (m *linuxManager) queryStatusWithPath(ctx context.Context, scope Scope, unitPath string) (Status, error) {
	st := Status{
		Backend:     "systemd",
		Scope:       scope,
		ServiceName: DefaultLinuxUnitName,
		UnitPath:    unitPath,
		State:       "not installed",
	}
	if _, err := os.Stat(unitPath); err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return Status{}, err
	}
	st.Installed = true

	if _, err := m.lookPath("systemctl"); err != nil {
		st.State = "installed (systemctl unavailable)"
		return st, nil
	}

	activeOut, activeErr := m.systemctl(ctx, scope, "is-active", DefaultLinuxUnitName)
	state := strings.TrimSpace(activeOut)
	if state == "" {
		if activeErr == nil {
			state = "active"
		} else {
			state = "inactive"
		}
	}
	st.State = state
	st.Running = activeErr == nil && state == "active"

	enabledOut, enabledErr := m.systemctl(ctx, scope, "is-enabled", DefaultLinuxUnitName)
	enabledState := strings.TrimSpace(enabledOut)
	st.Enabled = enabledErr == nil && (enabledState == "enabled" || enabledState == "static" || enabledState == "indirect")
	return st, nil
}
