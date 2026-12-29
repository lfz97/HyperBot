package tui

import (
	"strings"
	"testing"
	"time"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestDispatchSlashStatusOpensModalEvenWhenRunning(t *testing.T) {
	tt, e := newSlashTestTUI()
	tt.running = true
	e.roomStatus = &api.RoomBufferStatus{
		SessionKey:     api.SessionKey{AgentID: "main", UserID: "uid-test", SessionID: "sess-12345678"},
		Running:        true,
		ActiveReqID:    "req-abcdef12",
		ActiveSource:   api.TurnSourceUser,
		ActiveTask:     "fix race condition in gateway",
		ActiveElapsed:  "18s",
		ActivePhase:    api.TurnPhaseToolRunning,
		ActiveTools:    []string{"exec"},
		ActiveGoal:     "keep tests green",
		TodoProgress:   &api.RoomTodoProgress{Total: 4, Completed: 2, InProgress: "running go test"},
		Queued:         []string{"follow up message"},
		QueuedMax:      3,
		QueuedPaused:   false,
		InflightSteer:  []string{"inflight-u"},
		RunningWorkers: []api.RoomRunningWorker{{RunID: "wrk-11112222", AgentName: "Worker", Status: "running", Elapsed: "8s", Task: "scan gateway locks"}},
		WorkerEvents:   []api.RoomWorkerEvent{{RunID: "wrk-33334444", AgentName: "Worker", Status: "completed", Elapsed: "4s"}},
		WorkerMax:      16,
		Deferred:       []string{"[Schedule] nightly check"},
		DeferredMax:    16,
	}

	res := tt.dispatchSlash("/status")
	if !res.handled || res.cmd == nil {
		t.Fatalf("/status handled=%v cmd=%v, want true/non-nil", res.handled, res.cmd)
	}
	m, _ := tt.Update(res.cmd())
	tt = m.(*TUI)
	if !tt.statusModal.isVisible() {
		t.Fatal("statusModal must open after roomStatusLoadedMsg")
	}

	widePlain := ansi.Strip(tt.statusModal.View(100, 30))
	for _, want := range []string{
		"Room Status", "RUNNING", "tool(exec)", "18s",
		"task [user]: fix race condition in gateway",
		"goal: keep tests green",
		"todo [2/4]: running go test",
		"User Steer", "1 queued", "follow up message",
		"Worker Pool", "1 running", "wrk-1111", "scan gateway locks",
		"Worker Done", "1 pending", "wrk-3333",
		"↑↓ scroll · esc close",
	} {
		if !strings.Contains(widePlain, want) {
			t.Fatalf("status modal missing %q:\n%s", want, widePlain)
		}
	}
	for _, forbidden := range []string{"flow:", "──►", "╭", "r refresh", "/3", "/16"} {
		if strings.Contains(widePlain, forbidden) {
			t.Fatalf("simplified status modal must not contain %q:\n%s", forbidden, widePlain)
		}
	}

	// 向下翻页确认底部条目（如 Scheduled）同样完整可见。
	tt.statusModal.handleKey(tt, specialKey(tea.KeyPgDown))
	scrolledPlain := ansi.Strip(tt.statusModal.View(100, 30))
	for _, want := range []string{"Scheduled", "1 queued", "nightly check"} {
		if !strings.Contains(scrolledPlain, want) {
			t.Fatalf("scrolled status modal missing %q:\n%s", want, scrolledPlain)
		}
	}
	for _, forbidden := range []string{"/3", "/16", "FIFO"} {
		if strings.Contains(scrolledPlain, forbidden) {
			t.Fatalf("scrolled status modal must not contain %q:\n%s", forbidden, scrolledPlain)
		}
	}

	// 关闭后重新打开 /status 应回到顶部，窄屏视图同样正常渲染。
	tt.statusModal.handleKey(tt, specialKey(tea.KeyEsc))
	if tt.statusModal.isVisible() {
		t.Fatal("pressing esc should close statusModal")
	}
	res = tt.dispatchSlash("/status")
	m, _ = tt.Update(res.cmd())
	tt = m.(*TUI)
	narrowPlain := ansi.Strip(tt.statusModal.View(48, 20))
	for _, want := range []string{"Room Status", "User Steer", "Worker Pool"} {
		if !strings.Contains(narrowPlain, want) {
			t.Fatalf("narrow status modal missing %q:\n%s", want, narrowPlain)
		}
	}

	// 自动刷新已接管，按 r 不再触发手动刷新，按 esc 关闭。
	_, refreshCmd := tt.statusModal.handleKey(tt, tea.KeyPressMsg{Code: 'r', Text: "r"})
	if refreshCmd != nil || tt.statusModal.busy {
		t.Fatalf("pressing r must not trigger manual refresh: cmd=%v busy=%v", refreshCmd, tt.statusModal.busy)
	}
	tt.statusModal.handleKey(tt, specialKey(tea.KeyEsc))
	if tt.statusModal.isVisible() {
		t.Fatal("pressing esc should close statusModal")
	}
}

func TestStatusModalAutoRefreshOnFrameTick(t *testing.T) {
	tt, e := newSlashTestTUI()
	tgt := tt.currentTarget()
	e.roomStatus = &api.RoomBufferStatus{
		SessionKey:    tgt,
		Running:       true,
		ActivePhase:   api.TurnPhaseThinking,
		ActiveElapsed: "10s",
	}

	// 1. 弹窗关闭时 applyFrame 不触发刷新。
	tt.applyFrame(frameMsg{})
	if tt.statusModal.busy {
		t.Fatal("closed statusModal must not trigger auto-refresh")
	}

	// 2. 打开弹窗后 1s 内不重复触发。
	res := tt.dispatchSlash("/status")
	m, _ := tt.Update(res.cmd())
	tt = m.(*TUI)
	if !tt.statusModal.isVisible() || tt.statusModal.busy {
		t.Fatalf("expected modal visible and idle after load: visible=%v busy=%v", tt.statusModal.isVisible(), tt.statusModal.busy)
	}
	tt.applyFrame(frameMsg{})
	if tt.statusModal.busy {
		t.Fatal("statusModal must throttle auto-refresh within 1s")
	}

	// 3. 超过 1s 后 applyFrame 触发静默刷新并更新状态。
	tt.statusModal.lastRefresh = time.Now().Add(-2 * time.Second)
	e.roomStatus = &api.RoomBufferStatus{
		SessionKey:    tgt,
		Running:       true,
		ActivePhase:   api.TurnPhaseResponding,
		ActiveElapsed: "25s",
	}
	_, cmd := tt.applyFrame(frameMsg{})
	if !tt.statusModal.busy || cmd == nil {
		t.Fatalf("expected auto-refresh dispatched after 1s: busy=%v cmdNil=%v", tt.statusModal.busy, cmd == nil)
	}
	m, _ = tt.Update(roomStatusLoadedMsg{status: *e.roomStatus, target: tgt, auto: true})
	tt = m.(*TUI)
	if tt.statusModal.busy || !tt.statusModal.isVisible() ||
		tt.statusModal.status.ActivePhase != api.TurnPhaseResponding ||
		tt.statusModal.status.ActiveElapsed != "25s" {
		t.Fatalf("unexpected state after auto-refresh load: busy=%v visible=%v status=%+v",
			tt.statusModal.busy, tt.statusModal.isVisible(), tt.statusModal.status)
	}

	// 4. 在途自动刷新期间关闭弹窗，迟到响应不得重新顶开弹窗。
	tt.statusModal.lastRefresh = time.Now().Add(-2 * time.Second)
	tt.applyFrame(frameMsg{})
	if !tt.statusModal.busy {
		t.Fatal("expected second auto-refresh in flight")
	}
	tt.statusModal.handleKey(tt, specialKey(tea.KeyEsc))
	if tt.statusModal.isVisible() {
		t.Fatal("esc should close statusModal")
	}
	m, _ = tt.Update(roomStatusLoadedMsg{status: *e.roomStatus, target: tgt, auto: true})
	tt = m.(*TUI)
	if tt.statusModal.busy || tt.statusModal.isVisible() {
		t.Fatalf("late auto-refresh must clear busy without reopening modal: busy=%v visible=%v",
			tt.statusModal.busy, tt.statusModal.isVisible())
	}
}

func TestSystemViewRendersDifferentiatedFromUserBlock(t *testing.T) {
	sys := systemView("Worker(run-123) completed (12s)", 80)
	usr := userBlock("Worker(run-123) completed (12s)", 80)
	if sys == usr {
		t.Fatal("RecSystem view must be styled differently from RecUser block")
	}
	if !strings.Contains(ansi.Strip(sys), "Worker(run-123) completed (12s)") {
		t.Fatalf("systemView lost content: %q", ansi.Strip(sys))
	}
}
