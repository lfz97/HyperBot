package localexec

import (
	"context"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// 工具名遵循 command_* snake_case 规范；因工具集名为空，注册名直接暴露给模型。
const (
	commandRunToolName       = "command_run"
	commandStatusToolName    = "command_status"
	commandOutputToolName    = "command_output"
	commandInterveneToolName = "command_intervene"
	commandKillToolName      = "command_kill"
)

// LocalExecToolSet 封装本地命令执行工具集（空名称使工具以裸名注册，不与带前缀的 MCP 冲突）。
type LocalExecToolSet struct {
	name string
	mgr  *Manager
}

func (l *LocalExecToolSet) Tools(context.Context) []tool.Tool {
	return getTools(l.mgr)
}

func (l *LocalExecToolSet) Close() error {
	return l.mgr.Close()
}

func (l *LocalExecToolSet) Name() string {
	return l.name
}

func LocalExec() tool.ToolSet {
	return &LocalExecToolSet{
		name: "",
		mgr:  &Manager{jobs: map[string]*Job{}},
	}
}
