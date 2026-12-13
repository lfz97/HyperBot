package gateway

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"HyperBot/service/engine"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	BootBooting      = "booting"
	BootConfigNeeded = "config"
	BootReady        = "ready"
)

// Fatal 描述触发退出的进程终态错误。
type Fatal struct {
	Text string `json:"text"`
}

// RunState 描述暴露给 UI 的运行状态快照。
type RunState struct {
	Running bool   `json:"running"`
	Fatal   *Fatal `json:"fatal"`
}

// StartupInfo 描述启动横幅展示的环境与会话摘要（排版由 TUI 决定）。
type StartupInfo struct {
	Model         string `json:"model"`
	ContextWindow int    `json:"contextWindow"`
	Endpoint      string `json:"endpoint"`
	CWD           string `json:"cwd"`
	Tools         int    `json:"tools"`
	Skills        int    `json:"skills"`
	MCP           int    `json:"mcp"`
	Session       string `json:"session"`
}

// ResumeItem 描述会话恢复列表中的单个会话条目。
type ResumeItem struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
	Current   bool   `json:"current"`
}

// wireRecord 是 EngineView 的消息日志 JSON 协议。
type wireRecord struct {
	Type string         `json:"type"`
	Msg  *model.Message `json:"msg,omitempty"`
	Text string         `json:"text,omitempty"`
	Cmd  string         `json:"cmd,omitempty"`
}

func marshalRecord(rec engine.Record) string {
	b, err := json.Marshal(wireRecord{
		Type: rec.Type,
		Msg:  rec.Msg,
		Text: rec.Text,
		Cmd:  rec.Cmd,
	})
	if err != nil {
		return ""
	}
	return string(b)
}

// Version 返回当前活跃会话日志的单调递增版本号。
func (g *Gateway) Version() uint64 {
	room, _ := g.activeRoom()
	if room == nil {
		return g.ver.Load()
	}
	return room.versionSnapshot()
}

// Records 返回当前活跃会话全部 JSON 格式消息日志的拷贝。
func (g *Gateway) Records() []string {
	room, _ := g.activeRoom()
	if room == nil {
		return nil
	}
	recs := room.recordsSnapshot()
	out := make([]string, 0, len(recs))
	for _, rec := range recs {
		out = append(out, marshalRecord(rec))
	}
	return out
}

// RunStateJSON 返回当前活跃会话运行状态与终态错误的 JSON 快照。
func (g *Gateway) RunStateJSON() string {
	room, _ := g.activeRoom()
	running := false
	if room != nil {
		running = room.isRunning()
	}
	g.mu.Lock()
	fatal := g.fatal
	g.mu.Unlock()

	b, err := json.Marshal(RunState{Running: running, Fatal: fatal})
	if err != nil {
		return "{}"
	}
	return string(b)
}

// NoticeJSON 返回当前活跃会话通知槽位的 JSON 快照。
func (g *Gateway) NoticeJSON() string {
	room, _ := g.activeRoom()
	var n engine.Notice
	if room != nil {
		n = room.noticeSnapshot()
	} else {
		g.mu.Lock()
		n = g.globalNotice
		g.mu.Unlock()
	}
	b, err := json.Marshal(n)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// ConfigJSON 返回当前启动态及（模板或已生效）模型配置字段的 JSON 字符串。
func (g *Gateway) ConfigJSON() string {
	g.mu.Lock()
	state := g.bootState
	g.mu.Unlock()

	var fields map[string]string
	if g.eng != nil && (state == BootConfigNeeded || state == BootReady) {
		fields = g.eng.ModelFields()
	}

	b, err := json.Marshal(struct {
		State  string            `json:"state"`
		Fields map[string]string `json:"fields,omitempty"`
	}{state, fields})
	if err != nil {
		return `{"state":"` + state + `"}`
	}
	return string(b)
}

// StartupInfoJSON 返回启动横幅数据的 JSON 与就绪标记。
func (g *Gateway) StartupInfoJSON() (string, bool) {
	g.mu.Lock()
	ok := g.startupOK
	info := g.startupInfo
	sid := g.activeSID
	g.mu.Unlock()
	if !ok {
		return "", false
	}
	if sid != "" {
		info.Session = shortID(sid)
	}
	b, err := json.Marshal(info)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// TodoJSON 返回当前活跃会话的待办清单 JSON 快照。
func (g *Gateway) TodoJSON() string {
	room, _ := g.activeRoom()
	if room == nil {
		return "[]"
	}
	return room.todoJSON()
}

// SkillItemsJSON 返回技能帮助项列表的 JSON 字符串。
func (g *Gateway) SkillItemsJSON() string {
	if g.eng == nil {
		return "[]"
	}
	skills := g.eng.SkillItems()
	if skills == nil {
		return "[]"
	}
	b, err := json.Marshal(skills)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// ListResumeItems 返回当前目录可恢复会话列表的 JSON 字符串。
func (g *Gateway) ListResumeItems() string {
	if g.eng == nil {
		return "[]"
	}
	metas, err := g.eng.ListSessions(context.Background())
	if err != nil {
		if room, _ := g.activeRoom(); room != nil {
			room.appendRecord(engine.Record{
				Type: engine.RecError,
				Text: "failed to read session list: " + err.Error(),
			}, g.nextVersion())
		}
		return "[]"
	}
	if len(metas) == 0 {
		g.setActiveNotice(engine.Notice{Kind: engine.NoticeWarning, Code: "resume_empty"})
		return "[]"
	}

	activeSID := g.ActiveSessionID()
	items := make([]ResumeItem, 0, len(metas))
	for _, m := range metas {
		items = append(items, ResumeItem{
			ID:        m.ID,
			Title:     formatResumeTitle(m.FirstText),
			UpdatedAt: m.UpdatedAt.Local().Format("01-02 15:04"),
			Current:   m.ID == activeSID,
		})
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func formatStartupInfo(info engine.RuntimeInfo, sessionID string) StartupInfo {
	cwd := info.CWD
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(cwd, home) {
		cwd = "~" + cwd[len(home):]
	}
	return StartupInfo{
		Model:         info.Model,
		ContextWindow: info.ContextWindow,
		Endpoint:      info.Endpoint,
		CWD:           cwd,
		Tools:         info.Tools,
		Skills:        info.Skills,
		MCP:           info.MCP,
		Session:       shortID(sessionID),
	}
}

func formatResumeTitle(raw string) string {
	text := strings.TrimSpace(strings.ReplaceAll(raw, "\n", " "))
	if text == "" {
		return "(no text message)"
	}
	if runes := []rune(text); len(runes) > 40 {
		return string(runes[:40]) + "…"
	}
	return text
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
