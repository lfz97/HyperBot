//go:build unix

package sysservice

import (
	"os"
	"os/user"
	"strings"
)

// ResolveEffectiveUser 解析服务应归属的用户与主目录：
// 当通过 sudo 安装系统级服务（ScopeSystem 且 euid == 0）时，优先取 SUDO_USER 对应的真实用户，避免误落到 /root。
func ResolveEffectiveUser(scope Scope) (username, userHome string) {
	if scope.Normalize() == ScopeSystem && os.Geteuid() == 0 {
		if sudoUser := strings.TrimSpace(os.Getenv("SUDO_USER")); sudoUser != "" && sudoUser != "root" {
			if u, err := user.Lookup(sudoUser); err == nil {
				return u.Username, u.HomeDir
			}
		}
	}
	if u, err := user.Current(); err == nil {
		return u.Username, u.HomeDir
	}
	if h, err := os.UserHomeDir(); err == nil {
		return "", h
	}
	return "", ""
}

func isRootUser() bool {
	return os.Geteuid() == 0
}
