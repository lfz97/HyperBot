package localexec

import (
	"context"
	"trpc.group/trpc-go/trpc-agent-go/tool"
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
	l.mgr.mu.Lock()
	defer l.mgr.mu.Unlock()
	l.mgr.jobs = map[string]*Job{}
	return nil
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
