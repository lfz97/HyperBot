package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"HyperBot/service/engine/config"
	"trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/model"
	"trpc.group/trpc-go/trpc-agent-go/runner"
)

const realHyperbotDir = "/home/lfz/hyperbot/.hyperbot"

// buildMeasureEngine 按生产配置构造隔离临时目录的测试引擎。
func buildMeasureEngine(t *testing.T) *Engine {
	gwPath := filepath.Join(realHyperbotDir, "gateway.json")
	raw, err := os.ReadFile(gwPath)
	if err != nil {
		t.Skipf("真实配置不存在: %v", err)
	}
	var disk struct {
		User struct {
			UserID string `json:"userid"`
		} `json:"user"`
		Models       map[string]config.Model `json:"models"`
		DefaultAgent string                  `json:"default_agent"`
	}
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatalf("parse gateway.json: %v", err)
	}
	agentID := disk.DefaultAgent
	if agentID == "" {
		agentID = "main"
	}
	var ag struct {
		Name     string            `json:"name"`
		Model    string            `json:"model"`
		HttpMcp  []config.HttpMCP  `json:"http_mcp"`
		StdinMcp []config.StdinMCP `json:"stdin_mcp"`
	}
	if agRaw, err := os.ReadFile(filepath.Join(realHyperbotDir, "agents", agentID, "agent.json")); err == nil {
		if err := json.Unmarshal(agRaw, &ag); err != nil {
			t.Fatalf("parse agent.json: %v", err)
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("read agent.json: %v", err)
	}
	if ag.Model == "" {
		ag.Model = "default"
	}
	if ag.Name == "" {
		ag.Name = agentID
	}
	mdl := disk.Models[ag.Model]

	root := t.TempDir()
	cfgDir := filepath.Join(root, ".hyperbot")
	skillsDst := filepath.Join(cfgDir, "skills")
	dataDir := filepath.Join(cfgDir, "agents", agentID)
	cwd := filepath.Join(root, "cwd")
	for _, d := range []string{cfgDir, skillsDst, dataDir, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	if err := copyMeasureDir(filepath.Join(realHyperbotDir, "skills"), skillsDst); err != nil {
		t.Fatalf("copy skills: %v", err)
	}

	e := New()
	cfg := &config.Config{
		AgentID:       agentID,
		AgentName:     ag.Name,
		DefaultUserID: disk.User.UserID,
		Workspace:     cwd,
		DataDir:       dataDir,
		SkillDirs:     []string{skillsDst},
		OutputDir:     filepath.Join(root, "output"),
		Model:         mdl,
		HttpMcp:       ag.HttpMcp,
		StdinMcp:      ag.StdinMcp,
	}
	if _, _, err := e.Start(context.Background(), cfg); err != nil {
		t.Fatalf("Start: %v", err)
	}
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
		e.runtime.config.snapshot().DefaultUserID,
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
	if err := e.runtime.refreshSkills(context.Background()); err != nil {
		t.Fatalf("refreshSkills(冷): %v", err)
	}
	coldRefresh := time.Since(t0)
	warmRefresh := []time.Duration{}
	for i := 0; i < 6; i++ {
		t0 = time.Now()
		if err := e.runtime.refreshSkills(context.Background()); err != nil {
			t.Fatalf("refreshSkills(热%d): %v", i, err)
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

	const reqID = "measure-esc-1"
	done := make(chan TurnOutcome, 1)
	go func() {
		done <- e.RunTurn(context.Background(), TurnRequest{
			SessionID: "measure-session-001",
			RequestID: reqID,
			Prompt:    "measurement probe",
		})
	}()

	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := e.runtime.agentRunner.Runner.RunStatus(reqID); ok {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if time.Now().After(deadline) {
		t.Fatal("run 未在 60s 内注册")
	}

	if !e.Cancel(reqID) {
		t.Fatal("运行期 Cancel 必须返回 true")
	}

	select {
	case out := <-done:
		if out != TurnOutcomeCancelled {
			t.Fatalf("outcome=%q, want %q（RunOutcome → 会话已取消）", out, TurnOutcomeCancelled)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("turn 未在 30s 内被取消收尾")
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
