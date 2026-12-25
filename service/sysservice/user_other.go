//go:build !unix

package sysservice

import (
	"os"
	"os/user"
)

// ResolveEffectiveUser 在非 Unix 平台返回当前运行用户及其主目录。
func ResolveEffectiveUser(_ Scope) (username, userHome string) {
	if u, err := user.Current(); err == nil {
		return u.Username, u.HomeDir
	}
	if h, err := os.UserHomeDir(); err == nil {
		return "", h
	}
	return "", ""
}

func isRootUser() bool {
	return true
}
