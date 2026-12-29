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

// Manager 封装后台 taskrun 运行时服务、终态追踪装饰器、工具包装层与状态栏格式化。
type Manager struct {
	service    *inprocess.Service
	controller taskrun.Controller // 原始未装饰 Controller（供 flight.go / ActiveRuns 只读巡检）
	tracker    *runTracker
	tools      []tool.Tool
}

// New 创建并启动进程内 taskrun 服务，同时装配带包装的 taskrun 工具集。
// 必须在 runner 初始化之后调用（inprocess.Service 持有该 runner）。
func New(r runner.Runner, defaultAgentName string, sess session.Service, opts ...Option) (*Manager, error) {
	return NewWithContext(context.Background(), r, defaultAgentName, sess, opts...)
}

// NewWithContext 允许传入常驻基础上下文（例如携带 agentID 用于按 Agent 日志路由，但不应绑定单轮 turn 取消）。
func NewWithContext(baseCtx context.Context, r runner.Runner, defaultAgentName string, sess session.Service, opts ...Option) (*Manager, error) {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	var cfg managerOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	tracker := newRunTracker(cfg.callbacks)
	service, err := inprocess.NewService(r, inprocess.WithObserver(tracker))
	if err != nil {
		return nil, fmt.Errorf("failed to initialize task run service: %w", err)
	}
	// 使用常驻上下文而非单轮 turn ctx，避免单轮 turn 结束时误杀仍在后台运行的 Worker
	service.Start(baseCtx)

	mgr, err := newWithControllerAndTracker(service, tracker, defaultAgentName, sess)
	if err != nil {
		tracker.beginClose()
		_ = service.Close()
		return nil, err
	}
	mgr.service = service
	return mgr, nil
}

// NewWithController 基于外部 Controller 构造 Manager，供单元测试与拓扑断言复用。
func NewWithController(ctrl taskrun.Controller, defaultAgentName string, sess session.Service, opts ...Option) (*Manager, error) {
	var cfg managerOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	tracker := newRunTracker(cfg.callbacks)
	return newWithControllerAndTracker(ctrl, tracker, defaultAgentName, sess)
}

func newWithControllerAndTracker(ctrl taskrun.Controller, tracker *runTracker, defaultAgentName string, sess session.Service) (*Manager, error) {
	trackedCtrl := newTrackingController(ctrl, tracker)
	var opts []taskruntask.Option
	if defaultAgentName != "" {
		opts = append(opts, taskruntask.WithDefaultAgentName(defaultAgentName))
	}
	if sess != nil {
		opts = append(opts, taskruntask.WithSessionService(sess))
	}
	raw := taskruntask.NewTools(trackedCtrl, opts...)
	wrapped, err := WrapTools(raw.All(), trackedCtrl, sess)
	if err != nil {
		return nil, fmt.Errorf("failed to wrap task run tools: %w", err)
	}
	return &Manager{
		controller: ctrl,
		tracker:    tracker,
		tools:      wrapped,
	}, nil
}

// Observer 返回关联的终态观察者，供外部 fake Controller 单测驱动终态通知。
func (m *Manager) Observer() taskrun.Observer {
	if m == nil {
		return nil
	}
	return m.tracker
}

// Close 先置位 closing 抑制停机/重载瞬间 exiting Worker 的完成唤醒，再停止服务并等待退出。
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.tracker.beginClose()
	if m.service == nil {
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
