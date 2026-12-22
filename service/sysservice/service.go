package sysservice

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	// DefaultLinuxUnitName 是 Linux systemd 服务单元名。
	DefaultLinuxUnitName = "hyperbot.service"
	// DefaultDarwinLabel 是 macOS launchd 服务标签。
	DefaultDarwinLabel = "com.hyperbot.daemon"
	// DefaultWindowsServiceName 是 Windows SCM 服务名。
	DefaultWindowsServiceName = "HyperBot"
	// DefaultDisplayName 是系统服务管理器展示名。
	DefaultDisplayName = "HyperBot AI Agent Daemon"
	// DefaultDescription 是系统服务描述。
	DefaultDescription = "HyperBot resident AI agent daemon (Gateway + HTTP/SSE + Scheduler + IM adapters)"
)

// ErrUnsupportedOS 表示当前操作系统未实现系统服务托管。
var ErrUnsupportedOS = errors.New("system service management is not supported on this operating system")

// Scope 表示系统服务安装范围（用户级 / 系统级）。
type Scope string

const (
	// ScopeUser 表示用户级服务（Linux systemd --user / macOS ~/Library/LaunchAgents，无需 sudo）。
	ScopeUser Scope = "user"
	// ScopeSystem 表示系统级服务（Linux /etc/systemd/system / macOS /Library/LaunchDaemons / Windows SCM）。
	ScopeSystem Scope = "system"
)

// Normalize 规范化 Scope，空值默认回落为 ScopeUser。
func (s Scope) Normalize() Scope {
	switch strings.ToLower(strings.TrimSpace(string(s))) {
	case string(ScopeSystem):
		return ScopeSystem
	default:
		return ScopeUser
	}
}

// Action 表示对系统服务执行的控制动作。
type Action string

const (
	ActionInstall   Action = "install"
	ActionUninstall Action = "uninstall"
	ActionStart     Action = "start"
	ActionStop      Action = "stop"
	ActionRestart   Action = "restart"
	ActionStatus    Action = "status"
)

// Config 描述注册系统服务所需的全部参数；所有路径在生成配置前均转为绝对路径。
type Config struct {
	Scope      Scope
	Executable string
	HomeDir    string
	WorkDir    string
	LogsDir    string
	LogLevel   string
	Addr       string
	Token      string
	EnvPath    string
	UserHome   string
	UserName   string
}

// Status 描述系统服务当前的安装与运行状态。
type Status struct {
	Backend     string
	Scope       Scope
	ServiceName string
	UnitPath    string
	Installed   bool
	Running     bool
	Enabled     bool
	State       string
	Detail      string
}

// InstallResult 描述服务注册后的最终状态与面向用户的附加提示。
type InstallResult struct {
	Status
	Notes []string
}

// NormalizeForInstall 补齐并校验安装所需的路径与范围参数。
func (c Config) NormalizeForInstall() (Config, error) {
	out := c
	out.Scope = out.Scope.Normalize()
	if runtime.GOOS == "windows" {
		out.Scope = ScopeSystem
	}

	out.Executable = strings.TrimSpace(out.Executable)
	if out.Executable == "" {
		exe, err := os.Executable()
		if err != nil {
			return Config{}, fmt.Errorf("resolve executable path: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
			exe = resolved
		}
		out.Executable = exe
	}
	absExe, err := filepath.Abs(out.Executable)
	if err != nil {
		return Config{}, fmt.Errorf("resolve absolute executable path: %w", err)
	}
	out.Executable = absExe

	out.HomeDir = strings.TrimSpace(out.HomeDir)
	if out.HomeDir == "" {
		return Config{}, fmt.Errorf("home directory is required to install service")
	}
	absHome, err := filepath.Abs(out.HomeDir)
	if err != nil {
		return Config{}, fmt.Errorf("resolve absolute home directory: %w", err)
	}
	out.HomeDir = absHome

	out.WorkDir = strings.TrimSpace(out.WorkDir)
	if out.WorkDir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			cwd = out.HomeDir
		}
		out.WorkDir = cwd
	}
	absWork, err := filepath.Abs(out.WorkDir)
	if err != nil {
		return Config{}, fmt.Errorf("resolve absolute working directory: %w", err)
	}
	out.WorkDir = absWork

	out.LogsDir = strings.TrimSpace(out.LogsDir)
	if out.LogsDir == "" {
		out.LogsDir = filepath.Join(out.HomeDir, "logs")
	} else {
		absLogs, err := filepath.Abs(out.LogsDir)
		if err != nil {
			return Config{}, fmt.Errorf("resolve absolute logs directory: %w", err)
		}
		out.LogsDir = absLogs
	}

	out.LogLevel = strings.TrimSpace(out.LogLevel)
	out.Addr = strings.TrimSpace(out.Addr)
	out.Token = strings.TrimSpace(out.Token)
	out.EnvPath = strings.TrimSpace(out.EnvPath)
	out.UserHome = strings.TrimSpace(out.UserHome)
	out.UserName = strings.TrimSpace(out.UserName)
	return out, nil
}

// BuildServeArgs 构造注册给系统服务管理器的 HyperBot serve 启动参数（不含可执行文件本身）。
// 始终显式固化 --home 与 --workdir，避免系统服务在 / 或 C:\Windows\System32 下误寻配置目录。
func BuildServeArgs(cfg Config) []string {
	args := []string{"serve"}
	if v := strings.TrimSpace(cfg.HomeDir); v != "" {
		args = append(args, "--home", v)
	}
	if v := strings.TrimSpace(cfg.WorkDir); v != "" {
		args = append(args, "--workdir", v)
	}
	if v := strings.TrimSpace(cfg.LogLevel); v != "" {
		args = append(args, "--log-level", v)
	}
	if v := strings.TrimSpace(cfg.Addr); v != "" {
		args = append(args, "--addr", v)
	}
	if v := strings.TrimSpace(cfg.Token); v != "" {
		args = append(args, "--token", v)
	}
	return args
}

// IsLikelyTempGoRunBinary 判断可执行路径是否位于 go run 的临时构建目录中，用于向用户发出提示。
func IsLikelyTempGoRunBinary(exePath string) bool {
	norm := strings.ToLower(filepath.ToSlash(strings.TrimSpace(exePath)))
	return strings.Contains(norm, "/go-build") && strings.Contains(norm, "/exe/")
}

// DefaultScope 返回当前操作系统下推荐的默认服务安装范围。
func DefaultScope() Scope {
	if runtime.GOOS == "windows" {
		return ScopeSystem
	}
	return ScopeUser
}
