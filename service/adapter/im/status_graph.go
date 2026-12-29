package im

import (
	"fmt"
	"strings"

	"HyperBot/service/api"
)

func formatIMRoomStatusGraph(st api.RoomBufferStatus) string {
	agent := strings.TrimSpace(st.SessionKey.AgentID)
	if agent == "" {
		agent = "-"
	}
	sess := shortID(st.SessionKey.SessionID)
	if sess == "" {
		sess = "-"
	}

	turnState := "IDLE"
	if st.Running {
		turnState = "RUNNING"
		if req := shortID(st.ActiveReqID); req != "" {
			turnState += " (" + req + ")"
		}
	}
	if st.SessionOp {
		turnState += " [SESSION_OP]"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Room Status · %s / %s\n", agent, sess)
	fmt.Fprintf(&b, "Active Turn: %s\n", turnState)

	// User Steer
	steerMeta := formatIMCap(len(st.Queued), st.QueuedMax)
	if st.QueuedPaused {
		steerMeta += " PAUSED"
	}
	if len(st.InflightSteer) > 0 {
		steerMeta += fmt.Sprintf(" inf:%d", len(st.InflightSteer))
	}
	fmt.Fprintf(&b, "├── User Steer  %s\n", steerMeta)
	for _, item := range imPreviewSlice(st.Queued, 3) {
		fmt.Fprintf(&b, "│   · %s\n", compactIMLine(item, 60))
	}

	// Worker Pool (running)
	fmt.Fprintf(&b, "├── Worker Pool %d running\n", len(st.RunningWorkers))
	for _, w := range st.RunningWorkers {
		name := strings.TrimSpace(w.AgentName)
		if name == "" {
			name = "Worker"
		}
		line := fmt.Sprintf("%s(%s) %s", name, shortID(w.RunID), w.Status)
		if strings.TrimSpace(w.Elapsed) != "" {
			line += " " + w.Elapsed
		}
		fmt.Fprintf(&b, "│   · %s\n", compactIMLine(line, 60))
	}

	// Worker Done buffer
	wDoneMeta := formatIMCap(len(st.WorkerEvents), st.WorkerMax)
	if len(st.InflightWorker) > 0 {
		wDoneMeta += fmt.Sprintf(" inf:%d", len(st.InflightWorker))
	}
	fmt.Fprintf(&b, "├── Worker Done %s\n", wDoneMeta)
	for _, ev := range st.WorkerEvents {
		name := strings.TrimSpace(ev.AgentName)
		if name == "" {
			name = "Worker"
		}
		line := fmt.Sprintf("%s(%s) %s", name, shortID(ev.RunID), ev.Status)
		if strings.TrimSpace(ev.Elapsed) != "" {
			line += " (" + ev.Elapsed + ")"
		}
		if strings.TrimSpace(ev.Error) != "" {
			line += ": " + ev.Error
		}
		fmt.Fprintf(&b, "│   · %s\n", compactIMLine(line, 60))
	}

	// Scheduled (deferred FIFO)
	fmt.Fprintf(&b, "└── Scheduled   %s (FIFO)\n", formatIMCap(len(st.Deferred), st.DeferredMax))
	for _, item := range imPreviewSlice(st.Deferred, 5) {
		fmt.Fprintf(&b, "    · %s\n", compactIMLine(item, 60))
	}
	if len(st.Deferred) > 5 {
		fmt.Fprintf(&b, "    · ... +%d more\n", len(st.Deferred)-5)
	}

	b.WriteString("\nFlow: (Steer + WorkerDone) ─轮中/轮末─▶ Active Turn ─轮末─▶ Scheduled")
	return b.String()
}

func formatIMCap(n, max int) string {
	if max > 0 {
		return fmt.Sprintf("%d/%d", n, max)
	}
	return fmt.Sprintf("%d", n)
}

func imPreviewSlice(items []string, limit int) []string {
	if limit <= 0 || len(items) <= limit {
		return items
	}
	return items[:limit]
}

func compactIMLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return string(rs[:maxRunes]) + "…"
}
