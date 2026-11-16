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
		if !env.ConfigCreated {
			t.Fatal("首启应创建默认配置并标记 ConfigCreated")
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

	// 复制测试二进制到临时目录后重跑本用例，使 os.Executable 锚定隔离的首启环境。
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

// 日志文件打不开（只读目录 / ENOTDIR）时必须降级为黑洞而非静默放弃：
// 静默放弃会让框架日志回落到 stdout/stderr，污染 TUI 终端
// （复现：exe 放在 C:\Program Files (x86) 下，OpenFile 拒绝访问）。
func TestRedirectFrameworkLogFallsBackToDiscard(t *testing.T) {
	oldDefault, oldContext, oldStd := log.Default, log.ContextDefault, stdlog.Writer()
	defer func() {
		log.Default, log.ContextDefault = oldDefault, oldContext
		stdlog.SetOutput(oldStd)
	}()

	// 父路径是普通文件 → OpenFile 必失败（ENOTDIR）。
	// 不用"只读目录"构造：root 下权限拒绝不可复现，ENOTDIR 必现。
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
	// 标准库 log 的默认输出口是 os.Stderr：仍是它 = 走了旧的静默 return 路径
	if stdlog.Writer() == os.Stderr {
		t.Fatal("标准库 log 未被重定向（仍指向 os.Stderr）：静默放弃路径复活了")
	}
	if log.Default == nil || log.ContextDefault == nil {
		t.Fatal("框架 logger 被置空：丢弃路径也必须给出可用的 logger")
	}
}
