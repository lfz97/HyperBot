package tui

import (
	"fmt"
	"image/color"
	"strings"

	"HyperBot/service/api"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

const (
	statusModalMaxW   = 68
	statusModalMaxH   = 22
	statusLabelColW   = 14
)

// statusModal 展示 /status 拉取的当前会话运行态、任务摘要、在途 Worker 及缓冲区状态。
type statusModal struct {
	visible bool
	busy    bool
	status  api.RoomBufferStatus
	vp      viewport.Model
}

func newStatusModal() *statusModal {
	return &statusModal{vp: newViewport(0, 1)}
}

func (m *statusModal) isVisible() bool { return m.visible }

func (m *statusModal) boxSize() (int, int) { return statusModalMaxW, statusModalMaxH }

func (m *statusModal) handleKey(t *TUI, msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	input := msg.String()
	switch input {
	case "ctrl+c":
		return t, tea.Quit
	case "esc", "q", "enter":
		m.visible = false
		return t, nil
	case "r":
		if m.busy {
			return t, nil
		}
		m.busy = true
		return t, t.loadRoomStatusCmd(t.currentTarget())
	case "up", "k":
		m.vp.ScrollUp(1)
		return t, nil
	case "down", "j":
		m.vp.ScrollDown(1)
		return t, nil
	case "pgup":
		m.vp.PageUp()
		return t, nil
	case "pgdown":
		m.vp.PageDown()
		return t, nil
	}
	return t, nil
}

func (m *statusModal) handlePaste(t *TUI, _ tea.PasteMsg) (tea.Model, tea.Cmd) {
	return t, nil
}

func (m *statusModal) View(termWidth, termHeight int) string {
	textW, textH := modalTextBounds(statusModalMaxW, statusModalMaxH, 32, termWidth, termHeight)
	title := lipgloss.NewStyle().Foreground(cFgBase).Bold(true).Render("Room Status")
	hintStr := "r refresh · ↑↓ scroll · esc close"
	if m.busy {
		hintStr = "refreshing..."
	}
	hint := colorText(cFgMuted, hintStr)
	// title + blank line + body viewport + blank line + hint
	bodyH := max(1, textH-4)

	body := renderRoomStatus(m.status, textW)
	contentH := lipgloss.Height(body)
	m.vp.SetWidth(textW)
	m.vp.SetHeight(min(contentH, bodyH))
	m.vp.SetContent(body)

	return title + "\n\n" + m.vp.View() + "\n\n" + hint
}

func renderRoomStatus(st api.RoomBufferStatus, textW int) string {
	if textW < 24 {
		textW = 24
	}
	lines := []string{renderStatusHeader(st, textW), ""}

	addRow := func(label string, labelCol color.Color, summary string, items []string) {
		head := padRightW(boldText(labelCol, label), statusLabelColW) + summary
		if ansi.StringWidth(head) > textW {
			head = ansi.Truncate(ansi.Strip(head), textW, "…")
		}
		lines = append(lines, head)
		for _, item := range items {
			row := "  · " + compactLine(item)
			lines = append(lines, colorText(cFgSubtle, ansi.Truncate(row, textW, "…")))
		}
	}

	// 1. User Steer
	steerSummary := colorText(cFgSubtle, formatCap(len(st.Queued), st.QueuedMax))
	if st.QueuedPaused {
		steerSummary += colorText(cFgMostSubtle, " · ") + boldText(cWarning, "PAUSED")
	}
	if len(st.InflightSteer) > 0 {
		steerSummary += colorText(cFgMuted, fmt.Sprintf(" · inflight %d", len(st.InflightSteer)))
	}
	steerItems := make([]string, 0, len(st.Queued)+len(st.InflightSteer))
	steerItems = append(steerItems, st.Queued...)
	for _, item := range st.InflightSteer {
		steerItems = append(steerItems, "[in-flight] "+item)
	}
	addRow("User Steer", cPrimary, steerSummary, steerItems)

	// 2. Worker Pool
	runningItems := make([]string, len(st.RunningWorkers))
	for i, w := range st.RunningWorkers {
		runningItems[i] = formatRunningWorkerLine(w)
	}
	addRow("Worker Pool", cInfo, colorText(cFgSubtle, fmt.Sprintf("%d running", len(st.RunningWorkers))), runningItems)

	// 3. Worker Done
	wDoneSummary := colorText(cFgSubtle, formatCap(len(st.WorkerEvents), st.WorkerMax))
	if len(st.InflightWorker) > 0 {
		wDoneSummary += colorText(cFgMuted, fmt.Sprintf(" · inflight %d", len(st.InflightWorker)))
	}
	wDoneItems := make([]string, 0, len(st.WorkerEvents)+len(st.InflightWorker))
	for _, ev := range st.WorkerEvents {
		wDoneItems = append(wDoneItems, formatWorkerEventLine(ev))
	}
	for _, ev := range st.InflightWorker {
		wDoneItems = append(wDoneItems, "[in-flight] "+formatWorkerEventLine(ev))
	}
	addRow("Worker Done", cInfo, wDoneSummary, wDoneItems)

	// 4. Scheduled
	schedSummary := colorText(cFgSubtle, formatCap(len(st.Deferred), st.DeferredMax))
	if len(st.Deferred) > 0 {
		schedSummary += colorText(cFgMostSubtle, " · FIFO")
	}
	addRow("Scheduled", cFgMuted, schedSummary, st.Deferred)

	return strings.Join(lines, "\n")
}

func formatTurnPhaseLabel(phase string, tools []string) string {
	switch phase {
	case api.TurnPhaseToolRunning:
		if len(tools) > 0 {
			return "tool(" + strings.Join(tools, ", ") + ")"
		}
		return "tool"
	case api.TurnPhaseWaitingModel:
		return "waiting"
	case api.TurnPhaseThinking:
		return "thinking"
	case api.TurnPhaseResponding:
		return "responding"
	case api.TurnPhaseRetrying:
		return "retrying"
	case api.TurnPhaseCancelling:
		return "cancelling"
	case api.TurnPhaseSessionOp:
		return "session op"
	default:
		return "idle"
	}
}

func phaseColor(phase string) color.Color {
	switch phase {
	case api.TurnPhaseRetrying, api.TurnPhaseCancelling, api.TurnPhaseSessionOp:
		return cWarning
	case api.TurnPhaseToolRunning:
		return cInfo
	case api.TurnPhaseWaitingModel, api.TurnPhaseThinking, api.TurnPhaseResponding:
		return cSuccess
	default:
		return cFgMuted
	}
}

func renderStatusHeader(st api.RoomBufferStatus, textW int) string {
	agent := strings.TrimSpace(st.SessionKey.AgentID)
	if agent == "" {
		agent = "-"
	}
	sess := shortSessionLabel(st.SessionKey.SessionID)
	var badge string
	switch {
	case st.Running:
		label := "● RUNNING"
		hasDetail := false
		if st.ActivePhase != "" && st.ActivePhase != api.TurnPhaseIdle {
			label += " · " + formatTurnPhaseLabel(st.ActivePhase, st.ActiveTools)
			hasDetail = true
		}
		if elapsed := strings.TrimSpace(st.ActiveElapsed); elapsed != "" {
			label += " · " + elapsed
			hasDetail = true
		}
		if !hasDetail {
			if req := shortSessionLabel(st.ActiveReqID); req != "-" {
				label += " (" + req + ")"
			}
		}
		badge = boldText(phaseColor(st.ActivePhase), label)
	case st.SessionOp:
		badge = boldText(cWarning, "● SESSION OP")
	default:
		badge = colorText(cFgMuted, "○ IDLE")
	}
	meta := colorText(cFgSubtle, agent) + colorText(cFgMostSubtle, " / ") + colorText(cFgMuted, sess)
	plain := agent + " / " + sess + "  " + ansi.Strip(badge)
	var lines []string
	if ansi.StringWidth(plain) > textW {
		lines = append(lines, meta, ansi.Truncate(badge, textW, "…"))
	} else {
		gap := max(2, textW-ansi.StringWidth(meta)-ansi.StringWidth(badge))
		lines = append(lines, meta+strings.Repeat(" ", gap)+badge)
	}
	if st.Running && strings.TrimSpace(st.ActiveTask) != "" {
		prefix := "task: "
		if src := strings.TrimSpace(st.ActiveSource); src != "" {
			prefix = "task [" + src + "]: "
		}
		lines = append(lines, colorText(cFgSubtle, ansi.Truncate(prefix+compactLine(st.ActiveTask), textW, "…")))
	}
	if goal := strings.TrimSpace(st.ActiveGoal); goal != "" {
		lines = append(lines, colorText(cInfo, ansi.Truncate("goal: "+compactLine(goal), textW, "…")))
	}
	if st.TodoProgress != nil && st.TodoProgress.Total > 0 {
		todoLine := fmt.Sprintf("todo [%d/%d]", st.TodoProgress.Completed, st.TodoProgress.Total)
		if cur := strings.TrimSpace(st.TodoProgress.InProgress); cur != "" {
			todoLine += ": " + compactLine(cur)
		}
		lines = append(lines, colorText(cFgMuted, ansi.Truncate(todoLine, textW, "…")))
	}
	return strings.Join(lines, "\n")
}

func formatCap(n, max int) string {
	if max > 0 {
		return fmt.Sprintf("%d/%d", n, max)
	}
	return fmt.Sprintf("%d", n)
}

func shortSessionLabel(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "-"
	}
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func formatRunningWorkerLine(w api.RoomRunningWorker) string {
	name := strings.TrimSpace(w.AgentName)
	if name == "" {
		name = "Worker"
	}
	s := fmt.Sprintf("%s(%s) %s", name, shortSessionLabel(w.RunID), w.Status)
	if strings.TrimSpace(w.Elapsed) != "" {
		s += " " + w.Elapsed
	}
	if task := strings.TrimSpace(w.Task); task != "" {
		s += " · " + compactLine(task)
	}
	return s
}

func formatWorkerEventLine(ev api.RoomWorkerEvent) string {
	name := strings.TrimSpace(ev.AgentName)
	if name == "" {
		name = "Worker"
	}
	s := fmt.Sprintf("%s(%s) %s", name, shortSessionLabel(ev.RunID), ev.Status)
	if strings.TrimSpace(ev.Elapsed) != "" {
		s += " (" + ev.Elapsed + ")"
	}
	if strings.TrimSpace(ev.Error) != "" {
		s += ": " + ev.Error
	}
	return s
}
