package engine

import (
	stdlog "log"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"trpc.group/trpc-go/trpc-agent-go/log"
)

func TestCheckFirstRunCreatesSkills(t *testing.T) {
	const helperEnv = "HYPERBOT_TEST_CHECK_FIRST_RUN"
	if os.Getenv(helperEnv) == "1" {
		env, err := Check()
		if err != nil {
			t.Fatalf("Check() error = %v", err)
		}
		if env.LogFile != nil {
			defer env.LogFile.Close()
		}
		if env.ConfigExists {
			t.Fatal("首启不应自行创建配置文件，ConfigExists 应为 false")
		}
		if _, err := os.Stat(env.HyperBotConfigPath); !os.IsNotExist(err) {
			t.Fatalf("首启不得写出半成品 hyperbot.yaml，stat err = %v", err)
		}
		if env.SkillFolderPath == "" {
			t.Fatal("首启创建默认配置后仍应设置 SkillFolderPath")
		}
		wantSkills := filepath.Join(env.ExeDir, HyperBotConfigFolder, SkillsFolder)
		if env.SkillFolderPath != wantSkills {
			t.Fatalf("SkillFolderPath = %q, want %q", env.SkillFolderPath, wantSkills)
		}
		info, err := os.Stat(env.SkillFolderPath)
		if err != nil {
			t.Fatalf("首启应创建 skills 目录: %v", err)
		}
		if !info.IsDir() {
			t.Fatalf("SkillFolderPath %q 不是目录", env.SkillFolderPath)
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
	cmd := exec.Command(exeCopy, "-test.run=^TestCheckFirstRunCreatesSkills$")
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

	env := &BootEnv{ConfigFolderPath: parent}
	env.redirectFrameworkLog()

	if env.LogFile != nil {
		t.Fatalf("LogFile 应保持 nil（打开失败时无句柄可持有），got %v", env.LogFile)
	}
	if len(env.Notices) != 1 || env.Notices[0].Kind != NoticeWarning {
		t.Fatalf("打开失败应推送 1 条 warning notice，got %+v", env.Notices)
	}
	if stdlog.Writer() == os.Stderr {
		t.Fatal("标准库 log 未被重定向（仍指向 os.Stderr）：静默放弃路径复活了")
	}
	if log.Default == nil || log.ContextDefault == nil {
		t.Fatal("框架 logger 被置空：丢弃路径也必须给出可用的 logger")
	}
}
