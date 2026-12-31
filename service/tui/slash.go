package tui

import (
	"strings"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
)

// slashResult 表示斜杠命令的执行结果与后续输入处理方式。
type slashResult struct {
	cmd       tea.Cmd
	handled   bool
	prompt    string
	keepInput bool
}

// slashCmd 定义内置斜杠命令及其参数模式与执行回调。
type slashCmd struct {
	cmd       string
	desc      string
	takesArgs bool
	run       func(t *TUI, args string) slashResult
}

// slashRegistry 注册全部内置斜杠命令，顺序即补全浮层展示顺序。
var slashRegistry = []slashCmd{
	{"/new", "start a new conversation (clears screen)", false, func(t *TUI, _ string) slashResult {
		// 引擎侧原子完成清屏、/new 记录与会话重置，避免记录和通知被后续清屏覆盖
		if t.newConversation() {
			t.resetExpand()
		}
		return slashResult{handled: true}
	}},
	{"/clear", "clear the screen", false, func(t *TUI, _ string) slashResult {
		if t.client.ClearRecords(t.currentTarget()) { // running 时历史未清，不可重置展开态
			t.resetExpand()
		}
		return slashResult{handled: true}
	}},
	{"/resume", "resume a session (/resume all for every workspace)", true, func(t *TUI, args string) slashResult {
		return slashResult{handled: true, cmd: t.loadResumeItemsCmd(strings.EqualFold(args, "all"), false)}
	}},
	{"/agent", "switch, add, or delete an agent (/agent [name|id])", true, func(t *TUI, args string) slashResult {
		if args == "" {
			t.openAgentPicker()
			return slashResult{handled: true}
		}
		t.switchAgent(args)
		return slashResult{handled: true}
	}},
	{"/goal", "start a goal (usage: /goal <objective>)", true, func(t *TUI, args string) slashResult {
		if err := t.client.StartGoal(t.currentTarget(), args); err != nil {
			// 已识别命令须返回 handled=true 并保留输入，防止命令原文被当成普通对话提交。
			return slashResult{handled: true, keepInput: true}
		}
		// StartGoal 须早于 SubmitInput 调用，以便与普通输入共用 busy 守卫。
		return slashResult{handled: true, prompt: args}
	}},
	{"/model", "switch, edit, add, or delete a model (/model [preset])", true, func(t *TUI, args string) slashResult {
		if t.running {
			t.setLocalNotice(api.NoticeWarning, api.NoticeCodeBusyModel, nil)
			return slashResult{handled: true}
		}
		if args == "" {
			t.openModelPicker()
			return slashResult{handled: true}
		}
		return slashResult{handled: true, cmd: t.switchModelCmd(t.currentTarget().AgentID, args)}
	}},
	{"/im", "manage IM channels and routes (/im [name])", true, func(t *TUI, args string) slashResult {
		if args == "" {
			t.openIMPicker()
			return slashResult{handled: true}
		}
		return slashResult{handled: true, cmd: t.bindIMChannelCmd(t.currentTarget().AgentID, args)}
	}},
	{"/reload", "reload current agent (/reload all for every agent)", true, func(t *TUI, args string) slashResult {
		var agentID string
		switch {
		case args == "":
			agentID = t.currentTarget().AgentID
		case strings.EqualFold(args, "all"):
			agentID = ""
		default:
			t.setLocalNotice(api.NoticeWarning, api.NoticeCodeReloadUsage, nil)
			return slashResult{handled: true, keepInput: true}
		}
		if t.running {
			t.setLocalNotice(api.NoticeWarning, api.NoticeCodeBusyReload, nil)
			return slashResult{handled: true}
		}
		return slashResult{handled: true, cmd: t.reloadCmd(agentID)}
	}},
	{"/status", "show current session & worker status", false, func(t *TUI, _ string) slashResult {
		t.statusModal.busy = true
		return slashResult{handled: true, cmd: t.loadRoomStatusCmd(t.currentTarget(), false)}
	}},
	{"/exit", "exit HyperBot", false, func(t *TUI, _ string) slashResult {
		return slashResult{cmd: tea.Quit, handled: true}
	}},
}

// dispatchSlash 匹配并执行内置斜杠命令，已识别命令无论成败均返回 handled=true。
func (t *TUI) dispatchSlash(input string) slashResult {
	for _, sc := range slashRegistry {
		if input == sc.cmd {
			return sc.run(t, "")
		}
		if !sc.takesArgs || !strings.HasPrefix(input, sc.cmd) {
			continue
		}
		rest := input[len(sc.cmd):]
		if rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
			continue
		}
		return sc.run(t, strings.TrimSpace(rest))
	}
	return slashResult{}
}

// builtinSlashItems 将内置命令注册表转换为浮层条目切片。
func builtinSlashItems() []api.SkillItem {
	items := make([]api.SkillItem, 0, len(slashRegistry))
	for _, sc := range slashRegistry {
		items = append(items, api.SkillItem{Cmd: sc.cmd, Desc: sc.desc})
	}
	return items
}

// fetchSlashItems 返回内置命令与引擎技能目录合并后的完整候选列表。
func (t *TUI) fetchSlashItems() []api.SkillItem {
	return append(builtinSlashItems(), t.fetchSkillItems(t.currentTarget().AgentID)...)
}
