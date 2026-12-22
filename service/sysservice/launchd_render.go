package sysservice

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"path/filepath"
	"strings"
)

const defaultDarwinPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

// LaunchdPlistPath 返回指定 Scope 下 macOS launchd plist 文件路径。
func LaunchdPlistPath(scope Scope, userHome string) (string, error) {
	filename := DefaultDarwinLabel + ".plist"
	if scope.Normalize() == ScopeSystem {
		return filepath.Join("/Library/LaunchDaemons", filename), nil
	}
	userHome = strings.TrimSpace(userHome)
	if userHome == "" {
		return "", fmt.Errorf("user home directory is required for user-level macOS LaunchAgent")
	}
	return filepath.Join(userHome, "Library", "LaunchAgents", filename), nil
}

// RenderLaunchdPlist 生成符合 Apple launchd.plist(5) 规范的 XML plist 内容。
func RenderLaunchdPlist(cfg Config) (string, error) {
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
	logsDir := strings.TrimSpace(cfg.LogsDir)
	if logsDir == "" {
		logsDir = filepath.Join(cfg.HomeDir, "logs")
	}
	stdoutLog := filepath.Join(logsDir, "launchd.stdout.log")
	stderrLog := filepath.Join(logsDir, "launchd.stderr.log")

	envPath := mergeDarwinPath(cfg.EnvPath)

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n")
	b.WriteString("<dict>\n")
	writePlistString(&b, "Label", DefaultDarwinLabel)

	b.WriteString("  <key>ProgramArguments</key>\n")
	b.WriteString("  <array>\n")
	b.WriteString("    <string>" + xmlEscape(cfg.Executable) + "</string>\n")
	for _, arg := range BuildServeArgs(cfg) {
		b.WriteString("    <string>" + xmlEscape(arg) + "</string>\n")
	}
	b.WriteString("  </array>\n")

	if scope == ScopeSystem && strings.TrimSpace(cfg.UserName) != "" {
		writePlistString(&b, "UserName", cfg.UserName)
	}
	writePlistString(&b, "WorkingDirectory", cfg.WorkDir)

	b.WriteString("  <key>EnvironmentVariables</key>\n")
	b.WriteString("  <dict>\n")
	if v := strings.TrimSpace(cfg.UserHome); v != "" {
		b.WriteString("    <key>HOME</key>\n")
		b.WriteString("    <string>" + xmlEscape(v) + "</string>\n")
	}
	b.WriteString("    <key>PATH</key>\n")
	b.WriteString("    <string>" + xmlEscape(envPath) + "</string>\n")
	b.WriteString("  </dict>\n")

	b.WriteString("  <key>RunAtLoad</key>\n")
	b.WriteString("  <true/>\n")
	b.WriteString("  <key>KeepAlive</key>\n")
	b.WriteString("  <dict>\n")
	b.WriteString("    <key>SuccessfulExit</key>\n")
	b.WriteString("    <false/>\n")
	b.WriteString("  </dict>\n")
	b.WriteString("  <key>ThrottleInterval</key>\n")
	b.WriteString("  <integer>5</integer>\n")

	writePlistString(&b, "StandardOutPath", stdoutLog)
	writePlistString(&b, "StandardErrorPath", stderrLog)

	b.WriteString("</dict>\n")
	b.WriteString("</plist>\n")
	return b.String(), nil
}

func writePlistString(b *strings.Builder, key, val string) {
	b.WriteString("  <key>" + xmlEscape(key) + "</key>\n")
	b.WriteString("  <string>" + xmlEscape(val) + "</string>\n")
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

// mergeDarwinPath 确保 launchd 环境下至少包含 Homebrew 与标准系统目录，防止子进程找不到外部工具。
func mergeDarwinPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultDarwinPath
	}
	seen := make(map[string]struct{})
	var parts []string
	for _, p := range append(strings.Split(raw, ":"), strings.Split(defaultDarwinPath, ":")...) {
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
	return strings.Join(parts, ":")
}
