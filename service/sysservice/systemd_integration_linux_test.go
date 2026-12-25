//go:build linux

package sysservice

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kardianos/service"

	"HyperBot/service/layout"
)

// TestSystemdRenderEndToEndWithKardianosAndAnalyze 直接驱动 kardianos/service 的真实 linux-systemd
// 后端把单元文件渲染到临时目录，校验 WorkingDirectory / ExecStart / Environment / WantedBy，
// 并在宿主机存在 systemd-analyze 时执行真实语法验证，防止再次出现 bad-setting。
func TestSystemdRenderEndToEndWithKardianosAndAnalyze(t *testing.T) {
	var systemdSys service.System
	for _, sys := range service.AvailableSystems() {
		if sys.String() == "linux-systemd" {
			systemdSys = sys
			break
		}
	}
	if systemdSys == nil {
		t.Fatal("linux-systemd backend not registered in kardianos/service")
	}

	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 创建真实可执行文件与假 systemctl，使 kardianos/service 的 Install() 仅写入临时 HOME 下的 unit 文件。
	fakeExe := filepath.Join(tmp, "my app", "hyperbot")
	if err := os.MkdirAll(filepath.Dir(fakeExe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeExe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeSystemctl := filepath.Join(binDir, "systemctl")
	if err := os.WriteFile(fakeSystemctl, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	workDir := filepath.Join(tmp, "work dir")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", tmp)
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	sc := buildKardianosConfig("linux", "linux-systemd", Config{
		Scope:      ScopeUser,
		Executable: fakeExe,
		HomeDir:    layout.DefaultHome(tmp).Dir(),
		WorkDir:    workDir,
		UserHome:   tmp,
		UserName:   "lfz",
		EnvPath:    `/usr/local/bin:/mnt/c/Program Files/Git/cmd`,
	}, true)

	svc, err := systemdSys.New(noopProgram{}, sc)
	if err != nil {
		t.Fatalf("systemdSys.New: %v", err)
	}
	if err := svc.Install(); err != nil {
		t.Fatalf("systemd Install: %v", err)
	}

	unitPath := filepath.Join(tmp, ".config", "systemd", "user", DefaultLinuxUnitName)
	raw, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatalf("read generated unit %s: %v", unitPath, err)
	}
	content := string(raw)

	// 回归校验：WorkingDirectory 绝不能带双引号，空格必须按 systemd \x20 转义。
	wantWD := "WorkingDirectory=" + strings.ReplaceAll(workDir, " ", `\x20`)
	for _, want := range []string{
		wantWD,
		"ConditionFileIsExecutable=" + strings.ReplaceAll(fakeExe, " ", `\x20`),
		`ExecStart=` + strings.ReplaceAll(fakeExe, " ", `\x20`) + ` "serve" "--home"`,
		`Environment=PATH="/usr/local/bin:/mnt/c/Program Files/Git/cmd"`,
		"Restart=on-failure",
		"RestartSec=5",
		"WantedBy=default.target",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("generated unit missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, `WorkingDirectory="`) {
		t.Fatalf("WorkingDirectory must not be double-quoted:\n%s", content)
	}
	if strings.Contains(content, "\nUser=") {
		t.Fatalf("user-scope unit must not contain User= directive:\n%s", content)
	}

	// 若环境装有 systemd-analyze，则执行真实 systemd 解析器校验，确保 0 error / 0 syntax warning。
	if analyzeBin, err := exec.LookPath("systemd-analyze"); err == nil {
		// 使用绝对路径运行 systemd-analyze verify，并把 PATH 恢复为含真实系统工具（避免被 fake binDir 影响）。
		cmd := exec.Command(analyzeBin, "verify", unitPath)
		out, err := cmd.CombinedOutput()
		outStr := strings.TrimSpace(string(out))
		if err != nil || strings.Contains(outStr, "Invalid environment assignment") || strings.Contains(outStr, "is not absolute") || strings.Contains(outStr, "bad-setting") {
			t.Fatalf("systemd-analyze verify failed (err=%v): %s\n--- unit ---\n%s", err, outStr, content)
		}
	}
}
