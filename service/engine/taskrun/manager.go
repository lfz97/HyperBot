package taskrun

import (
	"context"
	"fmt"
	"slices"

	"trpc.group/trpc-go/trpc-agent-go/agent/taskrun"
	"trpc.group/trpc-go/trpc-agent-go/agent/taskrun/inprocess"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	taskruntask "trpc.group/trpc-go/trpc-agent-go/tool/taskrun"
)

// Manager 封装后台 taskrun 运行时服务、工具包装层、状态栏格式化与守卫钩子。
type Manager struct {
	service    *inprocess.Service
	controller taskrun.Controller
	tools      []tool.Tool
}

// New 创建并启动进程内 taskrun 服务，同时装配带包装的 taskrun 工具集。
// 必须在 runner 初始化之后调用（inprocess.Service 持有该 runner）。
func New(r runner.Runner, defaultAgentName string, sess session.Service) (*Manager, error) {
	return NewWithContext(context.Background(), r, defaultAgentName, sess)
}

// NewWithContext 允许传入常驻基础上下文（例如携带 agentID 用于按 Agent 日志路由，但不应绑定单轮 turn 取消）。
func NewWithContext(baseCtx context.Context, r runner.Runner, defaultAgentName string, sess session.Service) (*Manager, error) {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	service, err := inprocess.NewService(r)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize task run service: %w", err)
	}
	// 使用常驻上下文而非单轮 turn ctx，避免单轮 turn 结束时误杀仍在后台运行的 Worker
	service.Start(baseCtx)

	mgr, err := NewWithController(service, defaultAgentName, sess)
	if err != nil {
		_ = service.Close()
		return nil, err
	}
	mgr.service = service
	return mgr, nil
}

// NewWithController 基于外部 Controller 构造 Manager，供单元测试与拓扑断言复用。
func NewWithController(ctrl taskrun.Controller, defaultAgentName string, sess session.Service) (*Manager, error) {
	var opts []taskruntask.Option
	if defaultAgentName != "" {
		opts = append(opts, taskruntask.WithDefaultAgentName(defaultAgentName))
	}
	if sess != nil {
		opts = append(opts, taskruntask.WithSessionService(sess))
	}
	raw := taskruntask.NewTools(ctrl, opts...)
	wrapped, err := WrapTools(raw.All(), ctrl, sess)
	if err != nil {
		return nil, fmt.Errorf("failed to wrap task run tools: %w", err)
	}
	return &Manager{
		controller: ctrl,
		tools:      wrapped,
	}, nil
}

// Close 停止进程内后台任务服务并等待在跑 Worker 收尾。
func (m *Manager) Close() error {
	if m == nil || m.service == nil {
		return nil
	}
	return m.service.Close()
}

// Tools 返回包装后的 taskrun 工具切片副本，防止调用方 append 改写内部切片。
func (m *Manager) Tools() []tool.Tool {
	if m == nil || len(m.tools) == 0 {
		return nil
	}
	return slices.Clone(m.tools)
}
