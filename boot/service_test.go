package boot

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/layout"
	"HyperBot/service/sysservice"
)

func TestBuildServiceConfigAndValidation(t *testing.T) {
	tmp := t.TempDir()
	homeDir := filepath.Join(tmp, "hb-home")
	workDir := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg, err := buildServiceConfig(sysservice.ScopeUser, ServeOptions{
		EnvOptions: EnvOptions{
			HomeDir:  homeDir,
			LogLevel: "info",
		},
		Addr:    "127.0.0.1:19876",
		WorkDir: workDir,
	})
	if err != nil {
		t.Fatalf("buildServiceConfig: %v", err)
	}
	if cfg.HomeDir != homeDir || cfg.WorkDir != workDir || cfg.LogLevel != "info" || cfg.Addr != "127.0.0.1:19876" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if cfg.LogsDir != layout.NewHome(homeDir).LogsDir() {
		t.Fatalf("LogsDir = %q, want %q", cfg.LogsDir, layout.NewHome(homeDir).LogsDir())
	}

	// Non-existent workdir must fail fast before writing any OS service unit.
	if _, err := buildServiceConfig(sysservice.ScopeUser, ServeOptions{
		EnvOptions: EnvOptions{HomeDir: homeDir},
		WorkDir:    filepath.Join(tmp, "missing-dir"),
	}); err == nil {
		t.Fatal("expected error for non-existent workdir")
	}

	// Regular file passed as workdir must also fail.
	filePath := filepath.Join(tmp, "not-a-dir.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := buildServiceConfig(sysservice.ScopeUser, ServeOptions{
		EnvOptions: EnvOptions{HomeDir: homeDir},
		WorkDir:    filePath,
	}); err == nil {
		t.Fatal("expected error when workdir is a file")
	}
}

func TestPrintServiceOutputs(t *testing.T) {
	var buf bytes.Buffer
	printInstallResult(&buf, sysservice.InstallResult{
		Status: sysservice.Status{
			Platform:    "linux-systemd",
			Scope:       sysservice.ScopeUser,
			ServiceName: sysservice.DefaultLinuxUnitName,
			UnitPath:    "/home/alice/.config/systemd/user/hyperbot.service",
			Installed:   true,
			Enabled:     true,
			Running:     true,
			State:       "active",
		},
		Notes: []string{"Tip: enable-linger"},
	}, sysservice.Config{
		Executable: "/usr/local/bin/HyperBot",
		HomeDir:    "/home/alice/.hyperbot",
		WorkDir:    "/home/alice",
	})
	out := buf.String()
	for _, want := range []string{"linux-systemd", "hyperbot.service", "/usr/local/bin/HyperBot", "Tip: enable-linger"} {
		if !strings.Contains(out, want) {
			t.Errorf("install output missing %q:\n%s", want, out)
		}
	}

	buf.Reset()
	printServiceStatus(&buf, sysservice.Status{
		Platform:    "darwin-launchd",
		Scope:       sysservice.ScopeUser,
		ServiceName: sysservice.DefaultDarwinLabel,
		Installed:   true,
		Enabled:     true,
		Running:     false,
		State:       "stopped (not loaded)",
	})
	if !strings.Contains(buf.String(), "darwin-launchd") || !strings.Contains(buf.String(), "com.hyperbot.daemon") || !strings.Contains(buf.String(), "Running:   false") {
		t.Fatalf("unexpected status output:\n%s", buf.String())
	}
}
