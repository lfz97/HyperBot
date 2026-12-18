package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"HyperBot/service/engine"
	"trpc.group/trpc-go/trpc-agent-go/model"
)

const (
	BootBooting      = "booting"
	BootConfigNeeded = "config"
	BootReady        = "ready"
)

// 网关层交互事件与本地会话通知常量（不属于执行内核领域）。
const (
	RecSlash              = "slash"
	NoticeNewConversation = "new_conversation"
	NoticeCancelled       = "cancelled"
	NoticeClear           = "cleared"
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
	Agent         string `json:"agent"`
	Session       string `json:"session"`
}

// ResumeItem 描述会话恢复列表中的单个会话条目。
type ResumeItem struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
	Current   bool   `json:"current"`
	Workspace string `json:"workspace"`
}

// AgentSummary 描述客户端切换 Agent 所需的最小摘要。
type AgentSummary struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Model   string `json:"model"`
	Running bool   `json:"running,omitempty"`
}

// BootstrapState 描述网关启动态与可选 Agent 列表。
type BootstrapState struct {
	State  string         `json:"state"`
	Agents []AgentSummary `json:"agents"`
}

// ModelPresetItem 描述 /model 选择浮层中的单个模型预设摘要（脱敏，不含密钥与鉴权 URL）。
type ModelPresetItem struct {
	Preset        string `json:"preset"`
	Model         string `json:"model"`
	APIType       string `json:"apitype"`
	ContextWindow int    `json:"contextWindow"`
	Vision        bool   `json:"vision"`
	Current       bool   `json:"current,omitempty"`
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

// BootstrapJSON 返回启动态与 Agent 列表，供客户端初始化视图路由。
func (g *Gateway) BootstrapJSON() string {
	g.mu.Lock()
	state := g.bootState
	cfg := g.catalog.Clone()
	infos := make(map[string]engine.RuntimeInfo, len(g.agents))
	for id, slot := range g.agents {
		if slot != nil && slot.eng != nil {
			infos[id] = slot.info
		}
	}
	runningAgents := make(map[string]bool)
	for key, room := range g.rooms {
		if room == nil || key.AgentID == "" {
			continue
		}
		room.mu.Lock()
		active := room.activeReqID != ""
		room.mu.Unlock()
		if active {
			runningAgents[key.AgentID] = true
		}
	}
	g.mu.Unlock()
	if cfg == nil && g.store != nil {
		cfg = g.store.Snapshot()
	}

	var ids []string
	if cfg != nil {
		ids = sortedAgentIDs(cfg.Agents)
	}
	bs := BootstrapState{
		State:  state,
		Agents: make([]AgentSummary, 0, len(ids)),
	}
	for _, id := range ids {
		summary := AgentSummary{
			ID:      id,
			Name:    id,
			Running: runningAgents[id],
		}
		if info, ok := infos[id]; ok {
			summary.Model = info.Model
		}
		if cfg != nil {
			if ag, ok := cfg.Agents[id]; ok {
				summary.Name = cfg.AgentDisplayName(id)
				if summary.Model == "" {
					if preset, ok := cfg.Models[ag.Model]; ok && preset.Model != "" {
						summary.Model = preset.Model
					} else {
						summary.Model = ag.Model
					}
				}
			}
		}
		bs.Agents = append(bs.Agents, summary)
	}
	b, err := json.Marshal(bs)
	if err != nil {
		return `{"state":"` + state + `"}`
	}
	return string(b)
}

// Version 返回目标会话日志的单调递增版本号（未建房间返回 0，不受其它后台会话自增干扰）。
func (g *Gateway) Version(agentID, userID, sessionID string) uint64 {
	room := g.room(keyOf(agentID, userID, sessionID))
	if room == nil {
		return 0
	}
	return room.versionSnapshot()
}

// Records 返回目标会话全部 JSON 格式消息日志的拷贝。
func (g *Gateway) Records(agentID, userID, sessionID string) []string {
	room := g.room(keyOf(agentID, userID, sessionID))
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

// RunStateJSON 返回目标会话运行状态与终态错误的 JSON 快照。
func (g *Gateway) RunStateJSON(agentID, userID, sessionID string) string {
	room := g.room(keyOf(agentID, userID, sessionID))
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

// NoticeJSON 返回目标会话通知槽位的 JSON 快照。
// 进程级通知（启动/配置/未知 Agent）与房间通知取更新的一条，保证无会话归属的反馈也能上屏。
func (g *Gateway) NoticeJSON(agentID, userID, sessionID string) string {
	room := g.room(keyOf(agentID, userID, sessionID))
	var n engine.Notice
	if room != nil {
		n = room.noticeSnapshot()
	}
	g.mu.Lock()
	global := g.globalNotice
	g.mu.Unlock()
	if global.SetAt.After(n.SetAt) {
		n = global
	}
	b, err := json.Marshal(n)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// ConfigJSON 返回当前启动态及指定 Agent（模板或已生效）的模型配置字段。
func (g *Gateway) ConfigJSON(agentID string) string {
	g.mu.Lock()
	state := g.bootState
	g.mu.Unlock()

	var fields map[string]string
	if g.store != nil && (state == BootConfigNeeded || state == BootReady) {
		fields = g.store.ModelFields(strings.TrimSpace(agentID))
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

// ModelsJSON 返回 gateway.json 中全部脱敏模型预设列表，并标注指定 Agent 当前绑定的预设。
func (g *Gateway) ModelsJSON(agentID string) string {
	g.mu.Lock()
	cfg := g.catalog.Clone()
	g.mu.Unlock()
	if cfg == nil && g.store != nil {
		cfg = g.store.Snapshot()
	}
	if cfg == nil || len(cfg.Models) == 0 {
		return "[]"
	}

	var currentPreset string
	targetID := strings.TrimSpace(agentID)
	if targetID != "" {
		if ag, ok := cfg.Agents[targetID]; ok {
			currentPreset = strings.TrimSpace(ag.Model)
			if currentPreset == "" {
				currentPreset = DefaultModelPreset
			}
		}
	}

	names := make([]string, 0, len(cfg.Models))
	for name := range cfg.Models {
		names = append(names, name)
	}
	sort.Strings(names)

	items := make([]ModelPresetItem, 0, len(names))
	for _, name := range names {
		m := cfg.Models[name]
		items = append(items, ModelPresetItem{
			Preset:        name,
			Model:         m.Model,
			APIType:       m.APIType,
			ContextWindow: m.ContextWindow,
			Vision:        m.Vision,
			Current:       name == currentPreset,
		})
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// ModelPresetJSON 返回指定命名模型预设的 7 项表单字段（供 /model 内按 e 编辑使用）。
func (g *Gateway) ModelPresetJSON(preset string) string {
	preset = strings.TrimSpace(preset)
	var fields map[string]string
	if g.store != nil && preset != "" {
		if f, ok := g.store.ModelPresetFields(preset); ok {
			fields = f
		}
	}
	b, err := json.Marshal(struct {
		Preset string            `json:"preset"`
		Fields map[string]string `json:"fields,omitempty"`
	}{preset, fields})
	if err != nil {
		return "{}"
	}
	return string(b)
}

// StartupInfoJSON 返回指定 Agent 与会话的启动横幅数据 JSON 与就绪标记；
// 若目标 Agent 已配置但尚未启动，在后台异步拉起单飞惰性启动并暂返回 ("", false)。
func (g *Gateway) StartupInfoJSON(agentID, sessionID string) (string, bool) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return "", false
	}
	g.mu.Lock()
	if !g.startupOK || g.closing || g.catalog == nil {
		g.mu.Unlock()
		return "", false
	}
	slot := g.agents[agentID]
	if slot == nil || slot.eng == nil {
		if g.hasConfiguredAgentLocked(agentID) && (slot == nil || (slot.startFailed == "" && slot.starting == nil)) {
			_, _, _ = g.startAgentFlightLocked(agentID, true)
		}
		g.mu.Unlock()
		return "", false
	}
	info := slot.info
	g.mu.Unlock()

	wireInfo := formatStartupInfo(info, agentID, sessionID)
	b, err := json.Marshal(wireInfo)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// TodoJSON 返回目标会话的待办清单 JSON 快照。
func (g *Gateway) TodoJSON(agentID, userID, sessionID string) string {
	room := g.room(keyOf(agentID, userID, sessionID))
	if room == nil {
		return "[]"
	}
	return room.todoJSON()
}

// QueuedJSON 返回目标会话待发送排队输入列表的 JSON 快照。
func (g *Gateway) QueuedJSON(agentID, userID, sessionID string) string {
	room := g.room(keyOf(agentID, userID, sessionID))
	if room == nil {
		return "[]"
	}
	return room.queuedJSON()
}

// SkillItemsJSON 返回指定 Agent 技能帮助项列表的 JSON 字符串。
func (g *Gateway) SkillItemsJSON(agentID string) string {
	eng := g.engineFor(g.normalizeKey(SessionKey{AgentID: agentID}).AgentID)
	if eng == nil {
		return "[]"
	}
	skills := eng.SkillItems()
	if skills == nil {
		return "[]"
	}
	b, err := json.Marshal(skills)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// ListResumeItems 返回指定 Agent 与用户下可恢复会话列表的 JSON 字符串。
// allWorkspaces 为 false 时按当前工作目录过滤；为 true 时返回该 Agent+User 的全部交互历史。
func (g *Gateway) ListResumeItems(agentID, userID, currentSessionID string, allWorkspaces bool) string {
	key := g.normalizeKey(keyOf(agentID, userID, currentSessionID))
	workspaceFilter := ""
	if !allWorkspaces {
		workspaceFilter = g.currentWorkDir(key.AgentID)
	}
	metas, err := g.ListSessionsFor(context.Background(), key.AgentID, key.UserID, workspaceFilter)
	if err != nil {
		if !errors.Is(err, engine.ErrEngineNotReady) {
			g.noticeForKey(key, engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   "resume_failed",
				Params: map[string]string{"err": err.Error()},
			})
		}
		return "[]"
	}

	items := make([]ResumeItem, 0, len(metas))
	for _, m := range metas {
		items = append(items, ResumeItem{
			ID:        m.ID,
			Title:     formatResumeTitle(m.FirstText),
			UpdatedAt: m.UpdatedAt.Local().Format("01-02 15:04"),
			Current:   m.ID == key.SessionID,
			Workspace: m.Workspace,
		})
	}
	if len(items) == 0 {
		code := "resume_empty"
		if allWorkspaces {
			code = "resume_empty_all"
		}
		g.noticeForKey(key, engine.Notice{Kind: engine.NoticeWarning, Code: code})
		return "[]"
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// workspaceMatches 精确匹配归一化后的工作目录；空标签视为兼容旧会话（Worker 子会话已在 Engine.ListSessions 过滤）。
func workspaceMatches(sessionWorkspace, currentWorkspace string) bool {
	sessionWorkspace = strings.TrimSpace(sessionWorkspace)
	if sessionWorkspace == "" {
		return true
	}
	currentWorkspace = strings.TrimSpace(currentWorkspace)
	if currentWorkspace == "" {
		return true
	}
	return filepath.Clean(sessionWorkspace) == filepath.Clean(currentWorkspace)
}

func formatStartupInfo(info engine.RuntimeInfo, agentID, sessionID string) StartupInfo {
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
		Agent:         agentID,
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
