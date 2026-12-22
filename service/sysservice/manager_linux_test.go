//go:build linux

package sysservice

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinuxManagerLifecycle(t *testing.T) {
	tmp := t.TempDir()
	unitPath := filepath.Join(tmp, "systemd", "user", DefaultLinuxUnitName)
	homeDir := filepath.Join(tmp, "home")
	workDir := filepath.Join(tmp, "work")

	var calls []string
	active := false
	enabled := false

	mgr := &linuxManager{
		unitPathOverride: unitPath,
		lookPath: func(file string) (string, error) {
			return "/usr/bin/" + file, nil
		},
		geteuid: func() int { return 1000 },
		runCmd: func(_ context.Context, name string, args ...string) (string, error) {
			line := name + " " + strings.Join(args, " ")
			calls = append(calls, line)
			switch {
			case name == "loginctl":
				return "no", nil
			case name == "systemctl" && containsArg(args, "enable"):
				enabled = true
				return "", nil
			case name == "systemctl" && containsArg(args, "restart"):
				active = true
				return "", nil
			case name == "systemctl" && containsArg(args, "start"):
				active = true
				return "", nil
			case name == "systemctl" && containsArg(args, "stop"):
				active = false
				return "", nil
			case name == "systemctl" && containsArg(args, "disable"):
				enabled = false
				active = false
				return "", nil
			case name == "systemctl" && containsArg(args, "is-active"):
				if active {
					return "active", nil
				}
				return "inactive", errors.New("exit status 3")
			case name == "systemctl" && containsArg(args, "is-enabled"):
				if enabled {
					return "enabled", nil
				}
				return "disabled", errors.New("exit status 1")
			default:
				return "", nil
			}
		},
	}

	ctx := context.Background()
	res, err := mgr.install(ctx, Config{
		Scope:      ScopeUser,
		Executable: "/usr/local/bin/HyperBot",
		HomeDir:    homeDir,
		WorkDir:    workDir,
		UserName:   "alice",
		UserHome:   tmp,
	})
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !res.Installed || !res.Running || !res.Enabled || res.State != "active" {
		t.Fatalf("unexpected install status: %+v", res.Status)
	}
	if len(res.Notes) == 0 || !strings.Contains(res.Notes[0], "enable-linger alice") {
		t.Fatalf("expected linger tip in notes, got %+v", res.Notes)
	}

	raw, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatalf("read written unit: %v", err)
	}
	if !strings.Contains(string(raw), `"--home" "`+homeDir+`"`) || !strings.Contains(string(raw), "WantedBy=default.target") {
		t.Fatalf("unexpected unit content:\n%s", raw)
	}

	// Stop -> inactive, Start -> active, Restart -> active.
	st, err := mgr.stop(ctx, ScopeUser)
	if err != nil || st.Running || !st.Installed {
		t.Fatalf("stop status = (%+v, %v)", st, err)
	}
	st, err = mgr.start(ctx, ScopeUser)
	if err != nil || !st.Running {
		t.Fatalf("start status = (%+v, %v)", st, err)
	}
	st, err = mgr.restart(ctx, ScopeUser)
	if err != nil || !st.Running {
		t.Fatalf("restart status = (%+v, %v)", st, err)
	}

	// Uninstall removes unit file and reports not installed.
	st, err = mgr.uninstall(ctx, ScopeUser)
	if err != nil || st.Installed || st.Running {
		t.Fatalf("uninstall status = (%+v, %v)", st, err)
	}
	if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
		t.Fatalf("unit file still exists after uninstall: %v", err)
	}

	// Starting after uninstall fails cleanly.
	if _, err := mgr.start(ctx, ScopeUser); err == nil {
		t.Fatal("start on uninstalled unit must fail")
	}

	// Verify systemctl --user was used for user scope.
	foundReload := false
	for _, c := range calls {
		if c == "systemctl --user daemon-reload" {
			foundReload = true
			break
		}
	}
	if !foundReload {
		t.Fatalf("expected systemctl --user daemon-reload in %v", calls)
	}
}

func TestLinuxManagerSystemScopePrivilegeAndBusHint(t *testing.T) {
	mgr := &linuxManager{
		unitPathOverride: filepath.Join(t.TempDir(), DefaultLinuxUnitName),
		lookPath:         func(string) (string, error) { return "/usr/bin/systemctl", nil },
		geteuid:          func() int { return 1000 },
		runCmd: func(_ context.Context, _ string, _ ...string) (string, error) {
			return "Failed to connect to bus: No medium found", errors.New("exit status 1")
		},
	}

	if _, err := mgr.install(context.Background(), Config{
		Scope:      ScopeSystem,
		Executable: "/usr/local/bin/HyperBot",
		HomeDir:    t.TempDir(),
		WorkDir:    t.TempDir(),
	}); err == nil || !strings.Contains(err.Error(), "sudo") {
		t.Fatalf("non-root system install must require sudo, got %v", err)
	}

	_, err := mgr.install(context.Background(), Config{
		Scope:      ScopeUser,
		Executable: "/usr/local/bin/HyperBot",
		HomeDir:    t.TempDir(),
		WorkDir:    t.TempDir(),
		UserHome:   t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "XDG_RUNTIME_DIR") {
		t.Fatalf("user bus error must include XDG_RUNTIME_DIR hint, got %v", err)
	}
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}
