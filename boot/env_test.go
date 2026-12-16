package boot

import (
	stdlog "log"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/gateway"

	"trpc.group/trpc-go/trpc-agent-go/log"
)

func TestPrepareProcessEnvFirstRunCreatesSkillsWithoutConfig(t *testing.T) {
	const helperEnv = "HYPERBOT_TEST_PREPARE_ENV_FIRST_RUN"
	if os.Getenv(helperEnv) == "1" {
		env, err := PrepareProcessEnv()
		if err != nil {
			t.Fatalf("PrepareProcessEnv() error = %v", err)
		}
		defer env.Close()

		if _, err := os.Stat(env.ConfigPath); !os.IsNotExist(err) {
			t.Fatalf("首启不得写出半成品 gateway.json，stat err = %v", err)
		}
		wantCfg := filepath.Join(env.ExeDir, gateway.DefaultConfigFolder, gateway.DefaultConfigFile)
		if env.ConfigPath != wantCfg {
			t.Fatalf("ConfigPath = %q, want %q", env.ConfigPath, wantCfg)
		}
		wantSkills := filepath.Join(env.ExeDir, gateway.DefaultConfigFolder, gateway.DefaultSkillsFolder)
		if env.SkillsDir != wantSkills {
			t.Fatalf("SkillsDir = %q, want %q", env.SkillsDir, wantSkills)
		}
		info, err := os.Stat(env.SkillsDir)
		if err != nil {
			t.Fatalf("首启应创建 skills 目录: %v", err)
		}
		if !info.IsDir() {
			t.Fatalf("SkillsDir %q 不是目录", env.SkillsDir)
		}
		wantOut := filepath.Join(env.ExeDir, gateway.DefaultOutputFolder)
		if env.OutputDir != wantOut {
			t.Fatalf("OutputDir = %q, want %q", env.OutputDir, wantOut)
		}
		return
	}

	// 复制测试二进制到临时目录运行子进程，使 os.Executable 指向隔离目录
	exePath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(exePath)
	if err != nil {
		t.Fatal(err)
	}
	exeCopy := filepath.Join(t.TempDir(), filepath.Base(exePath))
	if err := os.WriteFile(exeCopy, binary, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exeCopy, "-test.run=^TestPrepareProcessEnvFirstRunCreatesSkillsWithoutConfig$")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("首启子进程失败: %v\n%s", err, output)
	}
}

func TestRedirectFrameworkLogFallsBackToDiscard(t *testing.T) {
	oldDefault, oldContext, oldStd := log.Default, log.ContextDefault, stdlog.Writer()
	defer func() {
		log.Default, log.ContextDefault = oldDefault, oldContext
		stdlog.SetOutput(oldStd)
	}()

	// 用普通文件作父路径以触发 ENOTDIR，避免 root 下只读目录权限测试失效
	tmp := t.TempDir()
	parent := filepath.Join(tmp, "notadir")
	if err := os.WriteFile(parent, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := &ProcessEnv{ConfigDir: parent}
	env.redirectFrameworkLog()

	if env.LogFile != nil {
		t.Fatalf("LogFile 应保持 nil（打开失败时无句柄可持有），got %v", env.LogFile)
	}
	if len(env.Notices) != 1 || env.Notices[0].Kind != engine.NoticeWarning || env.Notices[0].Code != "boot_log_unwritable" {
		t.Fatalf("打开失败应推送 1 条 boot_log_unwritable warning notice，got %+v", env.Notices)
	}
	if stdlog.Writer() == os.Stderr {
		t.Fatal("标准库 log 未被重定向（仍指向 os.Stderr）")
	}
	if log.Default == nil || log.ContextDefault == nil {
		t.Fatal("框架 logger 被置空：丢弃路径也必须给出可用的 logger")
	}
}

func TestStartObservabilityDisabledAndUnsupported(t *testing.T) {
	ob, notices := StartObservability(config.Observability{Enabled: false, Service: "unknown"})
	if ob != nil || len(notices) != 0 {
		t.Fatalf("disabled observability = (%v, %+v), want (nil, empty)", ob, notices)
	}

	ob, notices = StartObservability(config.Observability{Enabled: true, Service: "unknown"})
	if ob != nil || len(notices) != 1 || notices[0].Code != "obs_unsupported" || notices[0].Kind != engine.NoticeWarning {
		t.Fatalf("unsupported observability = (%v, %+v), want obs_unsupported warning", ob, notices)
	}
}
