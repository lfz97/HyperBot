package toolsets

import (
	"context"
	"errors"
	"sync"

	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/toolsets/localexec"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

var (
	// ErrPoolClosed 表示 ToolPool 已停机关闭，不再接受借用请求。
	ErrPoolClosed = errors.New("tool pool is closed")
	// ErrStaleGeneration 表示异步启动携带的目录代次已落后于该 Agent 最近一次重载/释放代次。
	ErrStaleGeneration = errors.New("stale tool pool generation")
)

// AgentTools 封装单个 Agent 从 ToolPool 借用的只读工具集句柄（Close 均为 no-op，所有权归 ToolPool）。
type AgentTools struct {
	Managed         bool
	MainLocalExec   tool.ToolSet
	WorkerLocalExec tool.ToolSet
	MCPs            []tool.ToolSet
}

// borrowedToolSet 包裹池内真实 ToolSet，确保 Engine.Shutdown() 调用 Close() 不会误关池中活连接。
type borrowedToolSet struct {
	inner tool.ToolSet
}

func (b *borrowedToolSet) Name() string                      { return b.inner.Name() }
func (b *borrowedToolSet) Tools(ctx context.Context) []tool.Tool { return b.inner.Tools(ctx) }
func (b *borrowedToolSet) Close() error                      { return nil }
func (b *borrowedToolSet) Unwrap() tool.ToolSet              { return b.inner }

func (b *borrowedToolSet) Description() string {
	if d, ok := b.inner.(interface{ Description() string }); ok {
		return d.Description()
	}
	return ""
}

func wrapBorrowed(ts tool.ToolSet) tool.ToolSet {
	if ts == nil {
		return nil
	}
	return &borrowedToolSet{inner: ts}
}

// PoolOptions 允许单测注入自定义 localexec 与 MCP 构造器，以精确观测实例复用与关闭时机。
type PoolOptions struct {
	NewLocalExec func(workDir, outputDir string) tool.ToolSet
	NewHttpMCP   func(config.HttpMCP) tool.ToolSet
	NewStdinMCP  func(config.StdinMCP) tool.ToolSet
}

type mcpPoolEntry struct {
	fingerprint string
	ts          tool.ToolSet
}

type agentPoolEntry struct {
	workspace       string
	outputDir       string
	mainLocalExec   tool.ToolSet
	workerLocalExec tool.ToolSet
	mcps            map[string]mcpPoolEntry
}

// ToolPool 在进程内常驻托管全部 Agent 的有状态工具集（主/Worker localexec 作业表与 MCP 连接），
// 使短寿 Engine 壳子可随时重建而不打断后台命令或未变更的 MCP 会话。
type ToolPool struct {
	mu           sync.Mutex
	closed       bool
	agents       map[string]*agentPoolEntry
	minGen       map[string]uint64
	newLocalExec func(workDir, outputDir string) tool.ToolSet
	newHttpMCP   func(config.HttpMCP) tool.ToolSet
	newStdinMCP  func(config.StdinMCP) tool.ToolSet
}

// NewPool 构造使用真实 localexec 与 MCP 构造器的默认工具池。
func NewPool() *ToolPool {
	return NewPoolWithOptions(PoolOptions{})
}

// NewPoolWithOptions 构造可自定义底层工厂的工具池。
func NewPoolWithOptions(opts PoolOptions) *ToolPool {
	if opts.NewLocalExec == nil {
		opts.NewLocalExec = localexec.LocalExecWithOptions
	}
	if opts.NewHttpMCP == nil {
		opts.NewHttpMCP = HttpMCP
	}
	if opts.NewStdinMCP == nil {
		opts.NewStdinMCP = StdinMCP
	}
	return &ToolPool{
		agents:       make(map[string]*agentPoolEntry),
		minGen:       make(map[string]uint64),
		newLocalExec: opts.NewLocalExec,
		newHttpMCP:   opts.NewHttpMCP,
		newStdinMCP:  opts.NewStdinMCP,
	}
}

func closeToolSets(list []tool.ToolSet) {
	for _, ts := range list {
		if ts != nil {
			_ = ts.Close()
		}
	}
}

func collectEntryToolSets(entry *agentPoolEntry) []tool.ToolSet {
	if entry == nil {
		return nil
	}
	out := make([]tool.ToolSet, 0, 2+len(entry.mcps))
	if entry.mainLocalExec != nil {
		out = append(out, entry.mainLocalExec)
	}
	if entry.workerLocalExec != nil {
		out = append(out, entry.workerLocalExec)
	}
	for _, me := range entry.mcps {
		if me.ts != nil {
			out = append(out, me.ts)
		}
	}
	return out
}

// Acquire 按 agentID 与目标配置指纹复用或创建有状态工具集，并在锁外关闭被替换或移除的旧实例。
func (p *ToolPool) Acquire(
	gen uint64,
	agentID, workspace, outputDir string,
	httpMCPs []config.HttpMCP,
	stdinMCPs []config.StdinMCP,
) (AgentTools, error) {
	desired := resolveEnabledMCPs(httpMCPs, stdinMCPs, p.newHttpMCP, p.newStdinMCP)

	var toClose []tool.ToolSet
	var leased AgentTools

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return AgentTools{}, ErrPoolClosed
	}
	if gen < p.minGen[agentID] {
		p.mu.Unlock()
		return AgentTools{}, ErrStaleGeneration
	}

	entry := p.agents[agentID]
	if entry == nil {
		entry = &agentPoolEntry{mcps: make(map[string]mcpPoolEntry, len(desired))}
		p.agents[agentID] = entry
	}
	if entry.mcps == nil {
		entry.mcps = make(map[string]mcpPoolEntry, len(desired))
	}

	if entry.mainLocalExec == nil || entry.workerLocalExec == nil || entry.workspace != workspace || entry.outputDir != outputDir {
		if entry.mainLocalExec != nil {
			toClose = append(toClose, entry.mainLocalExec)
		}
		if entry.workerLocalExec != nil {
			toClose = append(toClose, entry.workerLocalExec)
		}
		entry.mainLocalExec = p.newLocalExec(workspace, outputDir)
		entry.workerLocalExec = p.newLocalExec(workspace, outputDir)
		entry.workspace = workspace
		entry.outputDir = outputDir
	}

	oldMCPs := entry.mcps
	nextMCPs := make(map[string]mcpPoolEntry, len(desired))
	borrowedMCPs := make([]tool.ToolSet, 0, len(desired))
	for _, d := range desired {
		if prev, dup := nextMCPs[d.name]; dup && prev.ts != nil {
			toClose = append(toClose, prev.ts)
		}
		if old, ok := oldMCPs[d.name]; ok && old.fingerprint == d.fingerprint && old.ts != nil {
			nextMCPs[d.name] = old
			delete(oldMCPs, d.name)
			borrowedMCPs = append(borrowedMCPs, wrapBorrowed(old.ts))
			continue
		}
		ts := d.build()
		nextMCPs[d.name] = mcpPoolEntry{fingerprint: d.fingerprint, ts: ts}
		borrowedMCPs = append(borrowedMCPs, wrapBorrowed(ts))
	}
	for _, stale := range oldMCPs {
		if stale.ts != nil {
			toClose = append(toClose, stale.ts)
		}
	}
	entry.mcps = nextMCPs

	leased = AgentTools{
		Managed:         true,
		MainLocalExec:   wrapBorrowed(entry.mainLocalExec),
		WorkerLocalExec: wrapBorrowed(entry.workerLocalExec),
		MCPs:            borrowedMCPs,
	}
	p.mu.Unlock()

	closeToolSets(toClose)
	return leased, nil
}

// SyncExisting 仅对已存在池条目的 Agent 做增量清理（不预创建新实例）：
// 推进该 Agent 的 minGen，立即关闭工作目录变化或被删除/禁用/改参的旧实例，未变实例继续存活。
func (p *ToolPool) SyncExisting(
	gen uint64,
	agentID, workspace, outputDir string,
	httpMCPs []config.HttpMCP,
	stdinMCPs []config.StdinMCP,
) {
	desired := resolveEnabledMCPs(httpMCPs, stdinMCPs, p.newHttpMCP, p.newStdinMCP)
	desiredFP := make(map[string]string, len(desired))
	for _, d := range desired {
		desiredFP[d.name] = d.fingerprint
	}

	var toClose []tool.ToolSet

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	if gen > p.minGen[agentID] {
		p.minGen[agentID] = gen
	}
	entry := p.agents[agentID]
	if entry == nil {
		p.mu.Unlock()
		return
	}

	if entry.workspace != workspace || entry.outputDir != outputDir {
		if entry.mainLocalExec != nil {
			toClose = append(toClose, entry.mainLocalExec)
			entry.mainLocalExec = nil
		}
		if entry.workerLocalExec != nil {
			toClose = append(toClose, entry.workerLocalExec)
			entry.workerLocalExec = nil
		}
		entry.workspace = ""
		entry.outputDir = ""
	}

	kept := make(map[string]mcpPoolEntry, len(entry.mcps))
	for name, old := range entry.mcps {
		if fp, ok := desiredFP[name]; ok && fp == old.fingerprint {
			kept[name] = old
			continue
		}
		if old.ts != nil {
			toClose = append(toClose, old.ts)
		}
	}
	entry.mcps = kept
	p.mu.Unlock()

	closeToolSets(toClose)
}

// ReleaseAgent 推进该 Agent 的 minGen 并立即释放其名下全部池化资源。
func (p *ToolPool) ReleaseAgent(gen uint64, agentID string) {
	var toClose []tool.ToolSet

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	if gen > p.minGen[agentID] {
		p.minGen[agentID] = gen
	}
	if entry := p.agents[agentID]; entry != nil {
		toClose = collectEntryToolSets(entry)
		delete(p.agents, agentID)
	}
	p.mu.Unlock()

	closeToolSets(toClose)
}

// PruneRemovedAgents 释放池内所有不再满足 keep(agentID) 的残留 Agent 条目并推进对应 minGen。
func (p *ToolPool) PruneRemovedAgents(gen uint64, keep func(agentID string) bool) {
	var toClose []tool.ToolSet

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	for id, entry := range p.agents {
		if keep != nil && keep(id) {
			continue
		}
		if gen > p.minGen[id] {
			p.minGen[id] = gen
		}
		toClose = append(toClose, collectEntryToolSets(entry)...)
		delete(p.agents, id)
	}
	p.mu.Unlock()

	closeToolSets(toClose)
}

// Close 幂等关闭工具池内的全部有状态工具集并拒绝后续 Acquire。
func (p *ToolPool) Close() {
	var toClose []tool.ToolSet

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	for _, entry := range p.agents {
		toClose = append(toClose, collectEntryToolSets(entry)...)
	}
	p.agents = nil
	p.mu.Unlock()

	closeToolSets(toClose)
}
