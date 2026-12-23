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

// AgentTools 封装单个 Agent 从其独立池借用的只读工具集句柄（Close 均为 no-op，所有权归 ToolPool）。
type AgentTools struct {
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
	NewMCP       func(id string, cfg config.MCPServer) tool.ToolSet
}

type mcpPoolEntry struct {
	fingerprint string
	ts          tool.ToolSet
}

// agentPool 保存单个 Agent 独占的有状态工具集（主/Worker localexec 与各 MCP 实例）。
type agentPool struct {
	workspace       string
	outputDir       string
	mainLocalExec   tool.ToolSet
	workerLocalExec tool.ToolSet
	mcps            map[string]mcpPoolEntry
}

// ToolPool 在进程内按 agentID 隔离托管各 Agent 的独立有状态工具池（主/Worker localexec 作业表与 MCP 会话），
// 使短寿 Engine 壳子可随时重建而不打断后台命令或未变更的 MCP 会话，同时避免跨 Agent 互相干扰。
type ToolPool struct {
	mu           sync.Mutex
	closed       bool
	agents       map[string]*agentPool
	minGen       map[string]uint64
	newLocalExec func(workDir, outputDir string) tool.ToolSet
	newMCP       func(id string, cfg config.MCPServer) tool.ToolSet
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
	if opts.NewMCP == nil {
		opts.NewMCP = MCP
	}
	return &ToolPool{
		agents:       make(map[string]*agentPool),
		minGen:       make(map[string]uint64),
		newLocalExec: opts.NewLocalExec,
		newMCP:       opts.NewMCP,
	}
}

func closeToolSets(list []tool.ToolSet) {
	for _, ts := range list {
		if ts != nil {
			_ = ts.Close()
		}
	}
}

func collectPoolToolSets(pool *agentPool) []tool.ToolSet {
	if pool == nil {
		return nil
	}
	out := make([]tool.ToolSet, 0, 2+len(pool.mcps))
	if pool.mainLocalExec != nil {
		out = append(out, pool.mainLocalExec)
	}
	if pool.workerLocalExec != nil {
		out = append(out, pool.workerLocalExec)
	}
	for _, me := range pool.mcps {
		if me.ts != nil {
			out = append(out, me.ts)
		}
	}
	return out
}

// Acquire 按 agentID 独占池与目标配置指纹复用或创建有状态工具集，并在锁外关闭被替换或移除的旧实例。
func (p *ToolPool) Acquire(
	gen uint64,
	agentID, workspace, outputDir string,
	mcps []NamedMCP,
) (AgentTools, error) {
	desired := resolveEnabledMCPs(mcps, p.newMCP)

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

	pool := p.agents[agentID]
	if pool == nil {
		pool = &agentPool{mcps: make(map[string]mcpPoolEntry, len(desired))}
		p.agents[agentID] = pool
	}
	if pool.mcps == nil {
		pool.mcps = make(map[string]mcpPoolEntry, len(desired))
	}

	if pool.mainLocalExec == nil || pool.workerLocalExec == nil || pool.workspace != workspace || pool.outputDir != outputDir {
		if pool.mainLocalExec != nil {
			toClose = append(toClose, pool.mainLocalExec)
		}
		if pool.workerLocalExec != nil {
			toClose = append(toClose, pool.workerLocalExec)
		}
		pool.mainLocalExec = p.newLocalExec(workspace, outputDir)
		pool.workerLocalExec = p.newLocalExec(workspace, outputDir)
		pool.workspace = workspace
		pool.outputDir = outputDir
	}

	oldMCPs := pool.mcps
	nextMCPs := make(map[string]mcpPoolEntry, len(desired))
	borrowedMCPs := make([]tool.ToolSet, 0, len(desired))
	for _, d := range desired {
		if old, ok := oldMCPs[d.id]; ok && old.fingerprint == d.fingerprint && old.ts != nil {
			nextMCPs[d.id] = old
			delete(oldMCPs, d.id)
			borrowedMCPs = append(borrowedMCPs, wrapBorrowed(old.ts))
			continue
		}
		ts := d.build()
		nextMCPs[d.id] = mcpPoolEntry{fingerprint: d.fingerprint, ts: ts}
		borrowedMCPs = append(borrowedMCPs, wrapBorrowed(ts))
	}
	for _, stale := range oldMCPs {
		if stale.ts != nil {
			toClose = append(toClose, stale.ts)
		}
	}
	pool.mcps = nextMCPs

	leased = AgentTools{
		MainLocalExec:   wrapBorrowed(pool.mainLocalExec),
		WorkerLocalExec: wrapBorrowed(pool.workerLocalExec),
		MCPs:            borrowedMCPs,
	}
	p.mu.Unlock()

	closeToolSets(toClose)
	return leased, nil
}

// SyncExisting 仅对已存在独立池的 Agent 做增量清理（不预创建新实例）：
// 推进该 Agent 的 minGen，立即关闭工作目录变化或被删除/禁用/改参的旧实例，未变实例继续存活。
func (p *ToolPool) SyncExisting(
	gen uint64,
	agentID, workspace, outputDir string,
	mcps []NamedMCP,
) {
	desired := resolveEnabledMCPs(mcps, p.newMCP)
	desiredFP := make(map[string]string, len(desired))
	for _, d := range desired {
		desiredFP[d.id] = d.fingerprint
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
	pool := p.agents[agentID]
	if pool == nil {
		p.mu.Unlock()
		return
	}

	if pool.workspace != workspace || pool.outputDir != outputDir {
		if pool.mainLocalExec != nil {
			toClose = append(toClose, pool.mainLocalExec)
			pool.mainLocalExec = nil
		}
		if pool.workerLocalExec != nil {
			toClose = append(toClose, pool.workerLocalExec)
			pool.workerLocalExec = nil
		}
		pool.workspace = ""
		pool.outputDir = ""
	}

	kept := make(map[string]mcpPoolEntry, len(pool.mcps))
	for id, old := range pool.mcps {
		if fp, ok := desiredFP[id]; ok && fp == old.fingerprint {
			kept[id] = old
			continue
		}
		if old.ts != nil {
			toClose = append(toClose, old.ts)
		}
	}
	pool.mcps = kept
	p.mu.Unlock()

	closeToolSets(toClose)
}

// ReleaseAgent 推进该 Agent 的 minGen 并立即释放其独立池中的全部资源。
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
	if pool := p.agents[agentID]; pool != nil {
		toClose = collectPoolToolSets(pool)
		delete(p.agents, agentID)
	}
	p.mu.Unlock()

	closeToolSets(toClose)
}

// PruneRemovedAgents 释放所有不再满足 keep(agentID) 的残留 Agent 独立池并推进对应 minGen。
func (p *ToolPool) PruneRemovedAgents(gen uint64, keep func(agentID string) bool) {
	var toClose []tool.ToolSet

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	for id, pool := range p.agents {
		if keep != nil && keep(id) {
			continue
		}
		if gen > p.minGen[id] {
			p.minGen[id] = gen
		}
		toClose = append(toClose, collectPoolToolSets(pool)...)
		delete(p.agents, id)
	}
	p.mu.Unlock()

	closeToolSets(toClose)
}

// Close 幂等关闭全部 Agent 独立池内的有状态工具集并拒绝后续 Acquire。
func (p *ToolPool) Close() {
	var toClose []tool.ToolSet

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	for _, pool := range p.agents {
		toClose = append(toClose, collectPoolToolSets(pool)...)
	}
	p.agents = nil
	p.mu.Unlock()

	closeToolSets(toClose)
}
