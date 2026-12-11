package engine

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

const realHyperbotDir = "/home/lfz/hyperbot/.hyperbot"

// buildMeasureEngine 按生产配置构造隔离临时目录的测试引擎。
func buildMeasureEngine(t *testing.T) *Engine {
	if _, err := os.Stat(realHyperbotDir); err != nil {
		t.Skipf("真实配置目录不存在: %v", err)
	}
	root := t.TempDir()
	cfgDir := filepath.Join(root, ".hyperbot")
	skillsDst := filepath.Join(cfgDir, "skills")
	for _, d := range []string{cfgDir, skillsDst, filepath.Join(root, "cwd")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	if err := copyMeasureFile(
		filepath.Join(realHyperbotDir, "hyperbot.yaml"),
		filepath.Join(cfgDir, "hyperbot.yaml"),
	); err != nil {
		t.Fatalf("copy config: %v", err)
	}
	if err := copyMeasureDir(filepath.Join(realHyperbotDir, "skills"), skillsDst); err != nil {
		t.Fatalf("copy skills: %v", err)
	}

	e := GetEngineService("HyperBot")
	r := e.runtime
	r.agentName = "HyperBot"
	r.cwd = filepath.Join(root, "cwd")
	r.exeDir = root
	r.configFolderPath = cfgDir
	r.hyperBotConfigPath = filepath.Join(cfgDir, "hyperbot.yaml")
	r.skillFolderPath = skillsDst
	if err := e.flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	// 须初始化 SessionId，否则 Run 会被 session key 校验拒绝
	e.runtime.newSessionID()
	t.Cleanup(func() { e.Shutdown() })
	return e
}

// windowResult 记录单次 Run 的注册耗时与返回耗时。
type windowResult struct {
	regDur time.Duration
	retDur time.Duration
}

// measureWindow 测量单次 Run 从发起到注册完成的时间并随即取消。
func measureWindow(t *testing.T, e *Engine, mr runner.ManagedRunner, reqID, sessionID string) windowResult {
	t.Helper()
	registered := make(chan time.Duration, 1)
	t0 := time.Now()

	go func() {
		for {
			if _, ok := mr.RunStatus(reqID); ok {
				registered <- time.Since(t0)
				return // 仅记录注册时刻，取消延后到 Run 返回后执行
			}
			if time.Since(t0) > 90*time.Second {
				registered <- time.Since(t0)
				return
			}
			time.Sleep(500 * time.Microsecond)
		}
	}()

	ch, err := e.runtime.agentRunner.Runner.Run(
		context.Background(),
		e.runtime.config.snapshot().User.UserID,
		sessionID,
		model.NewUserMessage("measurement probe"),
		agent.WithRequestID(reqID),
	)
	regDur := <-registered
	mr.Cancel(reqID)
	if err != nil {
		t.Logf("!! Run 返回错误（regDur=%v）: %v", regDur, err)
		return windowResult{regDur: regDur, retDur: time.Since(t0)}
	}
	for range ch {
	}
	return windowResult{regDur: regDur, retDur: time.Since(t0)}
}

func TestMeasureRegistrationWindow(t *testing.T) {
	e := buildMeasureEngine(t)
	mr, ok := e.runtime.agentRunner.Runner.(runner.ManagedRunner)
	if !ok {
		t.Fatal("runner 未实现 ManagedRunner")
	}

	t0 := time.Now()
	if err := e.runtime.refresh(context.Background()); err != nil {
		t.Fatalf("refresh(冷): %v", err)
	}
	coldRefresh := time.Since(t0)
	warmRefresh := []time.Duration{}
	for i := 0; i < 6; i++ {
		t0 = time.Now()
		if err := e.runtime.refresh(context.Background()); err != nil {
			t.Fatalf("refresh(热%d): %v", i, err)
		}
		warmRefresh = append(warmRefresh, time.Since(t0))
	}

	agentDur := []time.Duration{}
	for i := 0; i < 6; i++ {
		t0 = time.Now()
		if _, err := e.runtime.initMainAgent(); err != nil {
			t.Fatalf("initMainAgent(%d): %v", i, err)
		}
		agentDur = append(agentDur, time.Since(t0))
	}

	const sessionID = "measure-session-001"
	coldWindow := measureWindow(t, e, mr, "measure-cold", sessionID)
	warmWindows := []windowResult{}
	for i := 0; i < 6; i++ {
		warmWindows = append(warmWindows, measureWindow(
			t, e, mr, fmt.Sprintf("measure-warm-%d", i), sessionID))
	}

	rd := measureStats(warmRefresh)
	ad := measureStats(agentDur)
	regD := measureStats(warmMeasureReg(warmWindows))
	retD := measureStats(warmMeasureRet(warmWindows))

	t.Log("\n========== 注册前窗口测量（真实装配）==========")
	t.Logf("refresh()        冷=%v   热 p50=%v max=%v", coldRefresh, rd.p50, rd.max)
	t.Logf("initMainAgent()  热 p50=%v max=%v", ad.p50, ad.max)
	t.Logf("注册窗口(冷)     reg=%v  run返回=%v", coldWindow.regDur, coldWindow.retDur)
	t.Logf("注册窗口(热)     reg p50=%v max=%v   run返回 p50=%v max=%v",
		regD.p50, regD.max, retD.p50, retD.max)
	t.Logf("分解(热): refresh p50=%v + initAgent p50=%v + 框架/session开销 ≈ %v",
		rd.p50, ad.p50, regD.p50-rd.p50-ad.p50)
	t.Log("判读: reg p50/max 即 Esc 丢失区时长（Cancel 查不到 run 的窗口）")
}

func TestEscInterruptEndToEnd(t *testing.T) {
	e := buildMeasureEngine(t)

	if !e.SubmitInput("measurement probe") {
		t.Fatal("空闲时必须接受提交")
	}

	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		id := e.turns.requestID()
		if id != "" {
			if _, ok := e.runtime.agentRunner.Runner.RunStatus(id); ok {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	if time.Now().After(deadline) {
		t.Fatal("run 未在 60s 内注册")
	}

	if !e.Interrupt() {
		t.Fatal("运行期 Interrupt 必须返回 true")
	}

	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) && e.turns.isRunning() {
		time.Sleep(10 * time.Millisecond)
	}
	if e.turns.isRunning() {
		t.Fatal("turn 未在 30s 内被取消收尾（running 仍为 true）")
	}
	if got := noticeKind(t, e); got != NoticeCancelled {
		t.Fatalf("notice=%q, want %q（RunOutcome → 会话已取消）", got, NoticeCancelled)
	}
}

type measureStat struct{ p50, max time.Duration }

func measureStats(ds []time.Duration) measureStat {
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return measureStat{p50: s[len(s)/2], max: s[len(s)-1]}
}

func warmMeasureReg(ws []windowResult) []time.Duration {
	var out []time.Duration
	for _, w := range ws {
		out = append(out, w.regDur)
	}
	return out
}

func warmMeasureRet(ws []windowResult) []time.Duration {
	var out []time.Duration
	for _, w := range ws {
		out = append(out, w.retDur)
	}
	return out
}

func copyMeasureFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

func copyMeasureDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyMeasureFile(path, target)
	})
}
