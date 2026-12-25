package localexec

import (
	"context"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// 工具名遵循 command_* snake_case 规范；因工具集名为空，注册名直接暴露给模型。
const (
	CommandRunToolName       = "command_run"
	CommandStatusToolName    = "command_status"
	CommandOutputToolName    = "command_output"
	CommandInterveneToolName = "command_intervene"
	CommandKillToolName      = "command_kill"
)

// LocalExecToolSet 封装本地命令执行工具集（空名称使工具以裸名注册，不与带前缀的 MCP 冲突）。
type LocalExecToolSet struct {
	name  string
	mgr   *Manager
	tools []tool.Tool
}

func (l *LocalExecToolSet) Tools(context.Context) []tool.Tool {
	return append([]tool.Tool(nil), l.tools...)
}

func (l *LocalExecToolSet) Close() error {
	return l.mgr.Close()
}

func (l *LocalExecToolSet) Name() string {
	return l.name
}

func LocalExec() tool.ToolSet {
	return LocalExecWithOptions("", "")
}

// LocalExecWithOptions 创建绑定了命令工作目录 workDir 与超限输出目录 outputDir 的本地命令工具集。
func LocalExecWithOptions(workDir, outputDir string) tool.ToolSet {
	mgr := &Manager{
		jobs:      map[string]*Job{},
		workDir:   workDir,
		outputDir: outputDir,
	}
	return &LocalExecToolSet{
		name:  "",
		mgr:   mgr,
		tools: getTools(mgr),
	}
}
