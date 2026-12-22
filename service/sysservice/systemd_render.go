package sysservice

import (
	"fmt"
	"path/filepath"
	"strings"
)

// SystemdUnitPath 返回指定 Scope 下 HyperBot systemd 单元文件的绝对路径。
func SystemdUnitPath(scope Scope, userHome string) (string, error) {
	if scope.Normalize() == ScopeSystem {
		return filepath.Join("/etc/systemd/system", DefaultLinuxUnitName), nil
	}
	userHome = strings.TrimSpace(userHome)
	if userHome == "" {
		return "", fmt.Errorf("user home directory is required for user-level systemd service")
	}
	return filepath.Join(userHome, ".config", "systemd", "user", DefaultLinuxUnitName), nil
}

// RenderSystemdUnit 生成符合 systemd.syntax(7) 规范的 hyperbot.service 单元内容。
func RenderSystemdUnit(cfg Config) (string, error) {
	if strings.TrimSpace(cfg.Executable) == "" {
		return "", fmt.Errorf("executable path is required")
	}
	if strings.TrimSpace(cfg.HomeDir) == "" {
		return "", fmt.Errorf("home directory is required")
	}
	if strings.TrimSpace(cfg.WorkDir) == "" {
		return "", fmt.Errorf("working directory is required")
	}

	scope := cfg.Scope.Normalize()
	execTokens := make([]string, 0, 1+len(BuildServeArgs(cfg)))
	execTokens = append(execTokens, quoteSystemdArg(cfg.Executable))
	for _, arg := range BuildServeArgs(cfg) {
		execTokens = append(execTokens, quoteSystemdArg(arg))
	}

	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=" + escapeSystemdValue(DefaultDisplayName) + "\n")
	b.WriteString("After=network-online.target\n")
	b.WriteString("Wants=network-online.target\n\n")

	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	if scope == ScopeSystem && strings.TrimSpace(cfg.UserName) != "" {
		b.WriteString("User=" + escapeSystemdValue(cfg.UserName) + "\n")
	}
	b.WriteString("WorkingDirectory=" + quoteSystemdArg(cfg.WorkDir) + "\n")
	b.WriteString("ExecStart=" + strings.Join(execTokens, " ") + "\n")
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=5\n")
	if v := strings.TrimSpace(cfg.UserHome); v != "" {
		b.WriteString("Environment=" + quoteSystemdEnv("HOME", v) + "\n")
	}
	if v := strings.TrimSpace(cfg.EnvPath); v != "" {
		b.WriteString("Environment=" + quoteSystemdEnv("PATH", v) + "\n")
	}
	b.WriteString("\n[Install]\n")
	if scope == ScopeSystem {
		b.WriteString("WantedBy=multi-user.target\n")
	} else {
		b.WriteString("WantedBy=default.target\n")
	}
	return b.String(), nil
}

// escapeSystemdValue 仅处理 systemd specifier（%）及换行字符，避免配置项注入。
func escapeSystemdValue(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.ReplaceAll(s, "%", "%%")
}

// quoteSystemdArg 按 systemd.syntax(7) 将路径或参数用双引号包裹，并转义反斜杠、引号与 % specifier。
func quoteSystemdArg(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, `%`, `%%`)
	return `"` + s + `"`
}

func quoteSystemdEnv(key, val string) string {
	return quoteSystemdArg(key + "=" + val)
}
