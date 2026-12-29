package tui

import (
	"strings"
	"testing"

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
		"Room Buffer Status", "RUNNING", "tool(exec)", "18s",
		"task [user]: fix race condition in gateway",
		"goal: keep tests green",
		"todo [2/4]: running go test",
		"User Steer", "Worker Done", "Scheduled", "run:1 · inf:0",
	} {
		if !strings.Contains(widePlain, want) {
			t.Fatalf("wide status modal missing %q:\n%s", want, widePlain)
		}
	}

	tt.statusModal.handleKey(tt, specialKey(tea.KeyPgDown))
	scrolledPlain := ansi.Strip(tt.statusModal.View(100, 30))
	for _, want := range []string{"wrk-1111", "scan gateway locks", "wrk-3333", "nightly check"} {
		if !strings.Contains(scrolledPlain, want) {
			t.Fatalf("scrolled wide status modal missing %q:\n%s", want, scrolledPlain)
		}
	}

	// 关闭后重新打开 /status 应回到顶部，窄屏视图从头展示树状结构。
	tt.statusModal.handleKey(tt, specialKey(tea.KeyEsc))
	if tt.statusModal.isVisible() {
		t.Fatal("pressing esc should close statusModal")
	}
	res = tt.dispatchSlash("/status")
	m, _ = tt.Update(res.cmd())
	tt = m.(*TUI)
	narrowPlain := ansi.Strip(tt.statusModal.View(50, 24))
	for _, want := range []string{"├── User Steer", "├── Worker Pool", "├── Worker Done", "└── Scheduled"} {
		if !strings.Contains(narrowPlain, want) {
			t.Fatalf("narrow status modal missing %q:\n%s", want, narrowPlain)
		}
	}

	// 按 r 刷新返回异步命令，按 esc 关闭
	_, refreshCmd := tt.statusModal.handleKey(tt, tea.KeyPressMsg{Code: 'r', Text: "r"})
	if refreshCmd == nil || !tt.statusModal.busy {
		t.Fatal("pressing r should trigger refresh command")
	}
	tt.statusModal.handleKey(tt, specialKey(tea.KeyEsc))
	if tt.statusModal.isVisible() {
		t.Fatal("pressing esc should close statusModal")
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
