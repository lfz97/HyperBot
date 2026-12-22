//go:build !linux && !darwin && !windows

package sysservice

import "context"

func Install(context.Context, Config) (InstallResult, error) {
	return InstallResult{}, ErrUnsupportedOS
}
func Uninstall(context.Context, Scope) (Status, error)   { return Status{}, ErrUnsupportedOS }
func Start(context.Context, Scope) (Status, error)       { return Status{}, ErrUnsupportedOS }
func Stop(context.Context, Scope) (Status, error)        { return Status{}, ErrUnsupportedOS }
func Restart(context.Context, Scope) (Status, error)     { return Status{}, ErrUnsupportedOS }
func QueryStatus(context.Context, Scope) (Status, error) { return Status{}, ErrUnsupportedOS }
