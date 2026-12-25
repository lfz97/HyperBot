package sysservice

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"HyperBot/service/layout"

	"github.com/kardianos/service"
)

const (
	// DefaultLinuxServiceName 是 Linux 系统服务名（systemd 自动补齐 .service 后缀）。
	DefaultLinuxServiceName = "hyperbot"
	// DefaultLinuxUnitName 是 Linux systemd 服务单元全名。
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

// ErrUnsupportedOS 表示当前操作系统或初始化系统不支持系统服务托管。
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
	Platform    string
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
		out.LogsDir = layout.NewHome(out.HomeDir).LogsDir()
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

func defaultServiceName(goos string) string {
	switch goos {
	case "darwin":
		return DefaultDarwinLabel
	case "windows":
		return DefaultWindowsServiceName
	default:
		return DefaultLinuxServiceName
	}
}

func displayServiceName(goos, platform string) string {
	if platform == "linux-systemd" {
		return DefaultLinuxUnitName
	}
	return defaultServiceName(goos)
}

func unitPathForPlatform(goos, platform string, scope Scope, userHome string) string {
	scope = scope.Normalize()
	switch platform {
	case "linux-systemd":
		if scope == ScopeSystem {
			return "/etc/systemd/system/" + DefaultLinuxUnitName
		}
		if strings.TrimSpace(userHome) == "" {
			return ""
		}
		return filepath.Join(userHome, ".config", "systemd", "user", DefaultLinuxUnitName)
	case "linux-openrc", "linux-sysv":
		if scope == ScopeSystem {
			return "/etc/init.d/" + DefaultLinuxServiceName
		}
		return ""
	case "darwin-launchd":
		if scope == ScopeSystem {
			return "/Library/LaunchDaemons/" + DefaultDarwinLabel + ".plist"
		}
		if strings.TrimSpace(userHome) == "" {
			return ""
		}
		return filepath.Join(userHome, "Library", "LaunchAgents", DefaultDarwinLabel+".plist")
	default:
		_ = goos
		return ""
	}
}

// buildKardianosConfig 将 HyperBot 的跨平台配置映射为 github.com/kardianos/service.Config。
// forInstall 为 true 时填充安装所需的 Executable、Arguments、WorkingDirectory、EnvVars 与平台 Option。
func buildKardianosConfig(goos, platform string, cfg Config, forInstall bool) *service.Config {
	scope := cfg.Scope.Normalize()
	if goos == "windows" {
		scope = ScopeSystem
	}

	opts := service.KeyValue{}
	if goos != "windows" && scope == ScopeUser {
		opts["UserService"] = true
	}

	sc := &service.Config{
		Name:        defaultServiceName(goos),
		DisplayName: DefaultDisplayName,
		Description: DefaultDescription,
		Option:      opts,
	}

	if !forInstall {
		return sc
	}

	sc.Executable = cfg.Executable
	sc.Arguments = BuildServeArgs(cfg)

	if goos != "windows" {
		sc.WorkingDirectory = cfg.WorkDir
		if scope == ScopeSystem && cfg.UserName != "" && cfg.UserName != "root" {
			sc.UserName = cfg.UserName
		}

		envVars := make(map[string]string)
		if cfg.UserHome != "" {
			envVars["HOME"] = cfg.UserHome
		}
		// OpenRC 的 /etc/init.d 脚本会被 openrc-run 直接 source，覆盖 PATH 会冲掉
		// /usr/libexec/rc/bin（及各发行版的 rc helper 路径），导致 service_started/einfo 等命令找不到。
		if platform != "linux-openrc" {
			envPath := cfg.EnvPath
			if goos == "darwin" {
				envPath = mergeDarwinPath(envPath)
			}
			if envPath != "" {
				envVars["PATH"] = envPath
			}
		}
		switch platform {
		case "linux-systemd":
			for k, v := range envVars {
				envVars[k] = escapeSystemdEnvValue(v)
			}
		case "linux-openrc":
			for k, v := range envVars {
				envVars[k] = escapeShellEnvValue(v)
			}
		}
		if len(envVars) > 0 {
			sc.EnvVars = envVars
		}
	}

	switch {
	case platform == "linux-systemd":
		if scope == ScopeSystem {
			sc.Dependencies = []string{"After=network-online.target", "Wants=network-online.target"}
		}
		opts["Restart"] = "on-failure"
		opts["SystemdScript"] = systemdUnitTemplate(scope)
	case goos == "darwin":
		opts["RunAtLoad"] = true
		opts["KeepAlive"] = true
		if cfg.LogsDir != "" {
			opts["LogDirectory"] = cfg.LogsDir
		}
	case goos == "windows":
		// 使用字符串字面量，避免仅在 windows 构建标签下导出的 kardianos/service 常量破坏跨平台编译。
		opts["StartType"] = "automatic"
		opts["OnFailure"] = "restart"
		opts["OnFailureDelayDuration"] = "5s"
		opts["OnFailureResetPeriod"] = 86400
	default:
		if goos == "linux" {
			opts["Restart"] = "on-failure"
		}
	}

	return sc
}

// systemdUnitTemplate 使用 kardianos/service 内置模板引擎语法与 cmdEscape/cmd 转义函数，
// 为用户级服务修正 WantedBy=default.target（上游默认硬编码 multi-user.target）并将 RestartSec 调整为 5s。
func systemdUnitTemplate(scope Scope) string {
	wantedBy := "default.target"
	if scope.Normalize() == ScopeSystem {
		wantedBy = "multi-user.target"
	}
	return `[Unit]
Description={{Description}}
ConditionFileIsExecutable={{Path | cmdEscape}}
{{range Dependencies}}{{.}}
{{end}}
[Service]
ExecStart={{Path | cmdEscape}}{{range Arguments}} {{. | cmd}}{{end}}
{{if WorkingDirectory}}WorkingDirectory={{WorkingDirectory | cmdEscape}}
{{end}}{{if UserName}}User={{UserName}}
{{end}}{{if Restart}}Restart={{Restart}}
{{end}}RestartSec=5
TimeoutStopSec=30
{{range EnvVars}}{{.}}
{{end}}
[Install]
WantedBy=` + wantedBy + "\n"
}

// escapeSystemdEnvValue 对 systemd Environment=KEY=VALUE 中的 VALUE 做安全转义：
// 1. 将 '%' 转义为 '%%'，避免被 systemd 展开为单元说明符；
// 2. 包含空白、引号或反斜杠（例如 WSL2 的 PATH 中带 /mnt/c/Program Files/...）时按 systemd.syntax(7) 加双引号。
func escapeSystemdEnvValue(v string) string {
	v = strings.ReplaceAll(v, "%", "%%")
	if !strings.ContainsAny(v, " \t\r\n\"'\\") {
		return v
	}
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	return `"` + v + `"`
}

// escapeShellEnvValue 对 kardianos OpenRC 模板生成的 `export KEY=VALUE` 中的 VALUE 做 POSIX sh 安全转义：
// 常规绝对路径（如 /root、/home/alice）保持原样，包含空白或 shell 元字符时使用单引号包裹。
func escapeShellEnvValue(v string) string {
	if !strings.ContainsAny(v, " \t\r\n\"'\\$`!&|;<>()*?[]#~") {
		return v
	}
	return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'"
}

func mergeDarwinPath(envPath string) string {
	defaults := []string{
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	}
	seen := make(map[string]struct{}, len(defaults)+8)
	var parts []string
	add := func(raw string) {
		for _, p := range strings.Split(raw, ":") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			parts = append(parts, p)
		}
	}
	add(envPath)
	for _, p := range defaults {
		add(p)
	}
	return strings.Join(parts, ":")
}
