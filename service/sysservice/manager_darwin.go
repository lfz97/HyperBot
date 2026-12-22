//go:build darwin

package sysservice

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"HyperBot/service/fsutil"
)

type darwinManager struct {
	runCmd            func(ctx context.Context, name string, args ...string) (string, error)
	lookPath          func(file string) (string, error)
	geteuid           func() int
	getuid            func() int
	plistPathOverride string
}

func defaultDarwinManager() *darwinManager {
	return &darwinManager{
		runCmd:   runExecCommand,
		lookPath: exec.LookPath,
		geteuid:  os.Geteuid,
		getuid:   os.Getuid,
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

// Install 注册并启动 macOS launchd 服务（默认 ~/Library/LaunchAgents，ScopeSystem 写入 /Library/LaunchDaemons）。
func Install(ctx context.Context, cfg Config) (InstallResult, error) {
	return defaultDarwinManager().install(ctx, cfg)
}

// Uninstall 停止并移除 macOS launchd 服务。
func Uninstall(ctx context.Context, scope Scope) (Status, error) {
	return defaultDarwinManager().uninstall(ctx, scope)
}

// Start 启动已安装的 macOS launchd 服务。
func Start(ctx context.Context, scope Scope) (Status, error) {
	return defaultDarwinManager().start(ctx, scope)
}

// Stop 停止正在运行的 macOS launchd 服务。
func Stop(ctx context.Context, scope Scope) (Status, error) {
	return defaultDarwinManager().stop(ctx, scope)
}

// Restart 重启已安装的 macOS launchd 服务。
func Restart(ctx context.Context, scope Scope) (Status, error) {
	return defaultDarwinManager().restart(ctx, scope)
}

// QueryStatus 查询 macOS launchd 服务安装与运行状态。
func QueryStatus(ctx context.Context, scope Scope) (Status, error) {
	return defaultDarwinManager().queryStatus(ctx, scope)
}

func (m *darwinManager) domain(scope Scope) string {
	if scope.Normalize() == ScopeSystem {
		return "system"
	}
	return fmt.Sprintf("gui/%d", m.getuid())
}

func (m *darwinManager) serviceTarget(scope Scope) string {
	return m.domain(scope) + "/" + DefaultDarwinLabel
}

func (m *darwinManager) resolvePlistPath(scope Scope, userHome string) (string, error) {
	if strings.TrimSpace(m.plistPathOverride) != "" {
		return m.plistPathOverride, nil
	}
	if scope.Normalize() == ScopeUser && strings.TrimSpace(userHome) == "" {
		_, userHome = ResolveEffectiveUser(scope)
	}
	return LaunchdPlistPath(scope, userHome)
}

func (m *darwinManager) ensureLaunchctl(scope Scope, requireRootForSystem bool) error {
	if requireRootForSystem && scope.Normalize() == ScopeSystem && m.geteuid() != 0 {
		return fmt.Errorf("managing system-level macOS LaunchDaemon requires root privileges (re-run with sudo)")
	}
	if _, err := m.lookPath("launchctl"); err != nil {
		return fmt.Errorf("launchctl not found in PATH (%w)", err)
	}
	return nil
}

func (m *darwinManager) bootstrap(ctx context.Context, scope Scope, plistPath string) error {
	domain := m.domain(scope)
	out, err := m.runCmd(ctx, "launchctl", "bootstrap", domain, plistPath)
	if err == nil {
		return nil
	}
	// 兼容较旧版本 macOS（无 bootstrap 子命令时回退 load -w）。
	if strings.Contains(out, "Unrecognized subcommand") || strings.Contains(out, "Usage:") {
		if out2, err2 := m.runCmd(ctx, "launchctl", "load", "-w", plistPath); err2 != nil {
			return fmt.Errorf("launchctl load failed: %v (%s)", err2, out2)
		}
		return nil
	}
	return fmt.Errorf("launchctl bootstrap %s %s failed: %v (%s)", domain, plistPath, err, out)
}

func (m *darwinManager) bootout(ctx context.Context, scope Scope, plistPath string) {
	domain := m.domain(scope)
	if _, err := m.runCmd(ctx, "launchctl", "bootout", domain, plistPath); err == nil {
		return
	}
	if _, err := m.runCmd(ctx, "launchctl", "bootout", m.serviceTarget(scope)); err == nil {
		return
	}
	_, _ = m.runCmd(ctx, "launchctl", "unload", "-w", plistPath)
}

func (m *darwinManager) install(ctx context.Context, cfg Config) (InstallResult, error) {
	scope := cfg.Scope.Normalize()
	if err := m.ensureLaunchctl(scope, true); err != nil {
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
	plistPath, err := m.resolvePlistPath(norm.Scope, norm.UserHome)
	if err != nil {
		return InstallResult{}, err
	}
	if err := os.MkdirAll(norm.LogsDir, 0o755); err != nil {
		return InstallResult{}, fmt.Errorf("create logs directory %s: %w", norm.LogsDir, err)
	}

	content, err := RenderLaunchdPlist(norm)
	if err != nil {
		return InstallResult{}, err
	}
	if err := fsutil.WriteFileAtomic(plistPath, []byte(content), 0o644); err != nil {
		return InstallResult{}, fmt.Errorf("write launchd plist %s: %w", plistPath, err)
	}

	m.bootout(ctx, norm.Scope, plistPath)
	if err := m.bootstrap(ctx, norm.Scope, plistPath); err != nil {
		return InstallResult{}, err
	}
	_, _ = m.runCmd(ctx, "launchctl", "kickstart", "-k", m.serviceTarget(norm.Scope))

	st, err := m.queryStatusWithPath(ctx, norm.Scope, plistPath)
	if err != nil {
		return InstallResult{}, err
	}

	var notes []string
	if IsLikelyTempGoRunBinary(norm.Executable) {
		notes = append(notes, "Warning: executable points to a temporary 'go run' build path; build a permanent binary and re-run 'HyperBot serve install'.")
	}
	notes = append(notes, fmt.Sprintf("launchd logs: %s", filepath.Join(norm.LogsDir, "launchd.stderr.log")))
	return InstallResult{Status: st, Notes: notes}, nil
}

func (m *darwinManager) uninstall(ctx context.Context, scope Scope) (Status, error) {
	scope = scope.Normalize()
	if err := m.ensureLaunchctl(scope, true); err != nil {
		return Status{}, err
	}
	plistPath, err := m.resolvePlistPath(scope, "")
	if err != nil {
		return Status{}, err
	}

	m.bootout(ctx, scope, plistPath)
	if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
		return Status{}, fmt.Errorf("remove launchd plist %s: %w", plistPath, err)
	}
	return Status{
		Backend:     "launchd",
		Scope:       scope,
		ServiceName: DefaultDarwinLabel,
		UnitPath:    plistPath,
		Installed:   false,
		Running:     false,
		Enabled:     false,
		State:       "not installed",
	}, nil
}

func (m *darwinManager) start(ctx context.Context, scope Scope) (Status, error) {
	scope = scope.Normalize()
	if err := m.ensureLaunchctl(scope, true); err != nil {
		return Status{}, err
	}
	plistPath, err := m.resolvePlistPath(scope, "")
	if err != nil {
		return Status{}, err
	}
	if _, err := os.Stat(plistPath); err != nil {
		if os.IsNotExist(err) {
			return Status{}, fmt.Errorf("launchd plist %s is not installed (run 'HyperBot serve install' first)", plistPath)
		}
		return Status{}, err
	}
	target := m.serviceTarget(scope)
	if _, err := m.runCmd(ctx, "launchctl", "print", target); err != nil {
		if err := m.bootstrap(ctx, scope, plistPath); err != nil {
			return Status{}, err
		}
	}
	if out, err := m.runCmd(ctx, "launchctl", "kickstart", target); err != nil {
		return Status{}, fmt.Errorf("launchctl kickstart %s failed: %v (%s)", target, err, out)
	}
	return m.queryStatusWithPath(ctx, scope, plistPath)
}

func (m *darwinManager) stop(ctx context.Context, scope Scope) (Status, error) {
	scope = scope.Normalize()
	if err := m.ensureLaunchctl(scope, true); err != nil {
		return Status{}, err
	}
	plistPath, err := m.resolvePlistPath(scope, "")
	if err != nil {
		return Status{}, err
	}
	if _, err := os.Stat(plistPath); err != nil {
		if os.IsNotExist(err) {
			return Status{}, fmt.Errorf("launchd plist %s is not installed (run 'HyperBot serve install' first)", plistPath)
		}
		return Status{}, err
	}
	m.bootout(ctx, scope, plistPath)
	return m.queryStatusWithPath(ctx, scope, plistPath)
}

func (m *darwinManager) restart(ctx context.Context, scope Scope) (Status, error) {
	scope = scope.Normalize()
	if err := m.ensureLaunchctl(scope, true); err != nil {
		return Status{}, err
	}
	plistPath, err := m.resolvePlistPath(scope, "")
	if err != nil {
		return Status{}, err
	}
	if _, err := os.Stat(plistPath); err != nil {
		if os.IsNotExist(err) {
			return Status{}, fmt.Errorf("launchd plist %s is not installed (run 'HyperBot serve install' first)", plistPath)
		}
		return Status{}, err
	}
	target := m.serviceTarget(scope)
	if _, err := m.runCmd(ctx, "launchctl", "print", target); err != nil {
		return m.start(ctx, scope)
	}
	if out, err := m.runCmd(ctx, "launchctl", "kickstart", "-k", target); err != nil {
		return Status{}, fmt.Errorf("launchctl kickstart -k %s failed: %v (%s)", target, err, out)
	}
	return m.queryStatusWithPath(ctx, scope, plistPath)
}

func (m *darwinManager) queryStatus(ctx context.Context, scope Scope) (Status, error) {
	scope = scope.Normalize()
	plistPath, err := m.resolvePlistPath(scope, "")
	if err != nil {
		return Status{}, err
	}
	return m.queryStatusWithPath(ctx, scope, plistPath)
}

func (m *darwinManager) queryStatusWithPath(ctx context.Context, scope Scope, plistPath string) (Status, error) {
	st := Status{
		Backend:     "launchd",
		Scope:       scope,
		ServiceName: DefaultDarwinLabel,
		UnitPath:    plistPath,
		State:       "not installed",
	}
	if _, err := os.Stat(plistPath); err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return Status{}, err
	}
	st.Installed = true
	st.Enabled = true

	out, err := m.runCmd(ctx, "launchctl", "print", m.serviceTarget(scope))
	if err != nil {
		st.State = "stopped (not loaded)"
		return st, nil
	}
	if strings.Contains(out, "state = running") {
		st.Running = true
		st.State = "running"
	} else {
		st.State = "loaded (not running)"
	}
	return st, nil
}
