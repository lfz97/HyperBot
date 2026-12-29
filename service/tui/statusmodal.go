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
	statusModalMaxW   = 86
	statusModalMaxH   = 24
	statusModalWideAt = 68
)

// statusModal 展示 /status 拉取的会话房间运行态、在途 Worker 及三类缓冲区流向图。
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
	title := lipgloss.NewStyle().Foreground(cFgBase).Bold(true).Render("Room Buffer Status")
	hintStr := "r refresh · ↑↓ scroll · esc close"
	if m.busy {
		hintStr = "refreshing..."
	}
	hint := colorText(cFgMuted, hintStr)
	// title + blank line + body viewport + blank line + hint
	bodyH := max(1, textH-4)

	graph := renderStatusGraph(m.status, textW)
	contentH := lipgloss.Height(graph)
	m.vp.SetWidth(textW)
	m.vp.SetHeight(min(contentH, bodyH))
	m.vp.SetContent(graph)

	return title + "\n\n" + m.vp.View() + "\n\n" + hint
}

func renderStatusGraph(st api.RoomBufferStatus, textW int) string {
	if textW < 24 {
		textW = 24
	}
	header := renderStatusHeader(st, textW)
	var body string
	if textW >= statusModalWideAt {
		body = renderStatusWideDiagram(st, textW)
	} else {
		body = renderStatusNarrowTree(st, textW)
	}
	details := renderStatusDetails(st, textW)
	parts := []string{header, "", body}
	if details != "" {
		parts = append(parts, "", details)
	}
	return strings.Join(parts, "\n")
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

func renderStatusBox(borderCol color.Color, width int, titleLine, subLine string) string {
	innerW := max(1, width-4) // "│ " + inner + " │"
	top := colorText(borderCol, "╭"+strings.Repeat("─", innerW+2)+"╮")
	bot := colorText(borderCol, "╰"+strings.Repeat("─", innerW+2)+"╯")
	l1 := colorText(borderCol, "│ ") + padRightW(titleLine, innerW) + colorText(borderCol, " │")
	l2 := colorText(borderCol, "│ ") + padRightW(subLine, innerW) + colorText(borderCol, " │")
	return strings.Join([]string{top, l1, l2, bot}, "\n")
}

func renderStatusWideDiagram(st api.RoomBufferStatus, textW int) string {
	// 3 columns: Left(22..24) + arrow(5) + Center(18..20) + arrow(5) + Right(18..20)
	arrow := " ──► "
	arrowW := ansi.StringWidth(arrow)
	leftW := 24
	centerW := 18
	rightW := 18
	avail := textW - arrowW*2
	if avail < leftW+centerW+rightW {
		leftW = max(18, avail-34)
		centerW = max(16, (avail-leftW)/2)
		rightW = max(16, avail-leftW-centerW)
	}

	steerTitle := boldText(cPrimary, "User Steer ") + colorText(cFgSubtle, formatCap(len(st.Queued), st.QueuedMax))
	steerSub := colorText(cFgMuted, "inflight: "+fmt.Sprintf("%d", len(st.InflightSteer)))
	if st.QueuedPaused {
		steerSub = boldText(cWarning, "PAUSED") + colorText(cFgMuted, fmt.Sprintf(" · inf:%d", len(st.InflightSteer)))
	}
	steerBox := strings.Split(renderStatusBox(cPrimary, leftW, steerTitle, steerSub), "\n")

	wDoneTitle := boldText(cInfo, "Worker Done ") + colorText(cFgSubtle, formatCap(len(st.WorkerEvents), st.WorkerMax))
	wDoneSub := colorText(cFgMuted, fmt.Sprintf("run:%d · inf:%d", len(st.RunningWorkers), len(st.InflightWorker)))
	wDoneBox := strings.Split(renderStatusBox(cInfo, leftW, wDoneTitle, wDoneSub), "\n")

	turnCol := cFgMuted
	turnTitle := colorText(cFgSubtle, "Active Turn")
	turnSub := colorText(cFgMuted, "idle")
	switch {
	case st.Running:
		turnCol = phaseColor(st.ActivePhase)
		turnTitle = boldText(turnCol, "Active Turn")
		subText := "running " + shortSessionLabel(st.ActiveReqID)
		if st.ActivePhase != "" && st.ActivePhase != api.TurnPhaseIdle {
			subText = formatTurnPhaseLabel(st.ActivePhase, st.ActiveTools)
			if elapsed := strings.TrimSpace(st.ActiveElapsed); elapsed != "" {
				subText += " " + elapsed
			}
		}
		turnSub = colorText(cFgBase, ansi.Truncate(subText, max(1, centerW-4), "…"))
	case st.SessionOp:
		turnCol = cWarning
		turnTitle = boldText(cWarning, "Active Turn")
		turnSub = colorText(cWarning, "session op")
	}
	turnBox := strings.Split(renderStatusBox(turnCol, centerW, turnTitle, turnSub), "\n")

	schedTitle := boldText(cFgSubtle, "Scheduled ") + colorText(cFgMuted, formatCap(len(st.Deferred), st.DeferredMax))
	schedSub := colorText(cFgMostSubtle, "FIFO · turn-end")
	schedBox := strings.Split(renderStatusBox(cFgMostSubtle, rightW, schedTitle, schedSub), "\n")

	blankCenter := strings.Repeat(" ", centerW)
	blankRight := strings.Repeat(" ", rightW)
	blankArrow := strings.Repeat(" ", arrowW)

	// Top row: User Steer
	var rows []string
	rows = append(rows,
		steerBox[0]+blankArrow+blankCenter+blankArrow+blankRight,
		steerBox[1]+colorText(cFgMostSubtle, " ─┐  ")+blankCenter+blankArrow+blankRight,
		steerBox[2]+colorText(cFgMostSubtle, "  │  ")+turnBox[0]+blankArrow+schedBox[0],
		steerBox[3]+colorText(cFgMostSubtle, "  ├─►")+turnBox[1]+colorText(cFgMostSubtle, " ──► ")+schedBox[1],
		strings.Repeat(" ", leftW)+colorText(cFgMostSubtle, "  │  ")+turnBox[2]+blankArrow+schedBox[2],
		wDoneBox[0]+colorText(cFgMostSubtle, "  │  ")+turnBox[3]+blankArrow+schedBox[3],
		wDoneBox[1]+colorText(cFgMostSubtle, " ─┘  ")+blankCenter+blankArrow+blankRight,
		wDoneBox[2]+blankArrow+blankCenter+blankArrow+blankRight,
		wDoneBox[3]+blankArrow+blankCenter+blankArrow+blankRight,
	)
	legend := colorText(cFgMostSubtle, "flow: (Steer + WorkerDone) mid/end ─► Turn ─► Scheduled (ESC skips steer/worker)")
	if ansi.StringWidth(ansi.Strip(legend)) > textW {
		legend = colorText(cFgMostSubtle, ansi.Truncate(ansi.Strip(legend), textW, "…"))
	}
	rows = append(rows, legend)
	return strings.Join(rows, "\n")
}

func renderStatusNarrowTree(st api.RoomBufferStatus, textW int) string {
	lines := []string{
		colorText(cPrimary, "├── User Steer  ") + colorText(cFgSubtle, formatCap(len(st.Queued), st.QueuedMax)) + pausedInfSuffix(st.QueuedPaused, len(st.InflightSteer)),
		colorText(cInfo, "├── Worker Pool ") + colorText(cFgSubtle, fmt.Sprintf("%d running", len(st.RunningWorkers))),
		colorText(cInfo, "├── Worker Done ") + colorText(cFgSubtle, formatCap(len(st.WorkerEvents), st.WorkerMax)) + colorText(cFgMuted, fmt.Sprintf(" (inf:%d)", len(st.InflightWorker))),
		colorText(cFgMuted, "└── Scheduled   ") + colorText(cFgSubtle, formatCap(len(st.Deferred), st.DeferredMax)) + colorText(cFgMostSubtle, " (FIFO)"),
		colorText(cFgMostSubtle, "flow: (Steer+WorkerDone)→Turn→Scheduled"),
	}
	for i, ln := range lines {
		if ansi.StringWidth(ln) > textW {
			lines[i] = ansi.Truncate(ansi.Strip(ln), textW, "…")
		}
	}
	return strings.Join(lines, "\n")
}

func pausedInfSuffix(paused bool, inflight int) string {
	if paused {
		return " " + boldText(cWarning, "PAUSED") + colorText(cFgMuted, fmt.Sprintf(" (inf:%d)", inflight))
	}
	return colorText(cFgMuted, fmt.Sprintf(" (inf:%d)", inflight))
}

func renderStatusDetails(st api.RoomBufferStatus, textW int) string {
	var lines []string
	addSection := func(title string, c color.Color, items []string) {
		if len(items) == 0 {
			return
		}
		lines = append(lines, boldText(c, title))
		for _, item := range items {
			body := "  · " + compactLine(item)
			lines = append(lines, colorText(cFgSubtle, ansi.Truncate(body, textW, "…")))
		}
	}

	addSection("User Steer Queue", cPrimary, st.Queued)
	if len(st.InflightSteer) > 0 {
		addSection("User Steer (in-flight)", cPrimary, st.InflightSteer)
	}
	if len(st.RunningWorkers) > 0 {
		items := make([]string, len(st.RunningWorkers))
		for i, w := range st.RunningWorkers {
			items[i] = formatRunningWorkerLine(w)
		}
		addSection("Running Workers", cInfo, items)
	}
	if len(st.WorkerEvents) > 0 {
		items := make([]string, len(st.WorkerEvents))
		for i, ev := range st.WorkerEvents {
			items[i] = formatWorkerEventLine(ev)
		}
		addSection("Worker Done Buffer", cInfo, items)
	}
	if len(st.InflightWorker) > 0 {
		items := make([]string, len(st.InflightWorker))
		for i, ev := range st.InflightWorker {
			items[i] = formatWorkerEventLine(ev)
		}
		addSection("Worker Done (in-flight)", cInfo, items)
	}
	addSection("Scheduled Queue (FIFO)", cFgMuted, st.Deferred)

	if len(lines) == 0 {
		return colorText(cFgMostSubtle, "all buffers empty")
	}
	return strings.Join(lines, "\n")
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
