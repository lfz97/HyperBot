package engine

import (
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/tools/toolsets"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"HyperBot/service/engine/taskrun"
	ag "trpc.group/trpc-go/trpc-agent-go/agent"
	"trpc.group/trpc-go/trpc-agent-go/agent/llmagent"
	"trpc.group/trpc-go/trpc-agent-go/memory"
	"trpc.group/trpc-go/trpc-agent-go/runner"
	"trpc.group/trpc-go/trpc-agent-go/session"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type configStore struct {
	mu      sync.RWMutex
	current *config.Config
}

func (s *configStore) replace(c *config.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = c
}

// snapshot 返回当前配置；replace 发布后的配置不得原地修改。
func (s *configStore) snapshot() *config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current
}

// Engine 编排纯 Agent 运行时、多会话并发执行登记与回调出口；零配置 I/O、零 UI 投影状态。
type Engine struct {
	runtime *runtimeState
	runs    *runRegistry
	ready   atomic.Bool

	// prepare 在每轮 run 前刷新技能与 Worker，默认指向 runtime.refreshSkills；测试可置空。
	prepare func(context.Context) error

	shutdownOnce sync.Once
}

// SetSink 注册接收记录、快照与运行期通知的上层回调（nil 表示摘除）。
func (e *Engine) SetSink(s EngineSink) {
	e.runtime.sink.set(s)
}

// SkillItems 返回当前已加载技能命令的拷贝。
func (e *Engine) SkillItems() []SkillItem {
	e.runtime.skillsMu.RLock()
	defer e.runtime.skillsMu.RUnlock()
	if e.runtime.skillItems == nil {
		return nil
	}
	return append([]SkillItem(nil), e.runtime.skillItems...)
}

// StartupInfo 返回当前运行时能力摘要的原始数据。
func (e *Engine) StartupInfo() RuntimeInfo {
	return e.runtime.runtimeInfo()
}

// runtimeState 拥有配置快照、Agent、工具、存储及其生命周期。
type runtimeState struct {
	config              configStore
	agentID             string
	agentName           string
	includeBuiltinGuide bool
	workspace           string
	dataDir             string
	skillDirs           []string
	outputDir           string
	agentPrompt         string
	hostTools           []tool.Tool

	skillRepo       skill.Repository
	builtinSkills   skill.Repository
	agentRunner     *Agentrunner
	sessionService  session.Service
	memoryService   memory.Service
	systemPrompt    string
	workerPrompt    string
	mcpToolsets     []tool.ToolSet // 按配置变更增量更新的 MCP 工具集
	builtinTools    []tool.Tool
	builtinToolsets []tool.ToolSet
	workerToolsets  []tool.ToolSet // Worker 独立 localexec 实例，命令作业表与主 agent 隔离
	tasks           *taskrun.Manager
	worker          atomic.Pointer[llmagent.LLMAgent]
	sink            *sinkHolder
	viewSteer       viewSteer
	skillsMu        sync.RWMutex
	skillItems      []SkillItem
	refreshMu       sync.Mutex
	assetsMu        sync.RWMutex
}

func (r *runtimeState) mcpToolsetsSnapshot() []tool.ToolSet {
	r.assetsMu.RLock()
	defer r.assetsMu.RUnlock()
	if len(r.mcpToolsets) == 0 {
		return nil
	}
	return append([]tool.ToolSet(nil), r.mcpToolsets...)
}

func (r *runtimeState) skillRepoSnapshot() skill.Repository {
	r.assetsMu.RLock()
	defer r.assetsMu.RUnlock()
	return r.skillRepo
}

func (r *runtimeState) promptsSnapshot() (string, string) {
	r.assetsMu.RLock()
	defer r.assetsMu.RUnlock()
	return r.systemPrompt, r.workerPrompt
}

// displayName 返回展示名（仅用于提示词自称与描述），与存储主键 agentID 解耦。
func (r *runtimeState) displayName() string {
	r.assetsMu.RLock()
	defer r.assetsMu.RUnlock()
	return r.agentName
}

func (r *runtimeState) setDisplayName(name string) {
	r.assetsMu.Lock()
	r.agentName = name
	r.assetsMu.Unlock()
}

// mainSkillRepoSnapshot 叠加用户技能与内置运维技能；内置 hyperbot-guide 仅在 IncludeBuiltinGuide 开启时暴露。
func (r *runtimeState) mainSkillRepoSnapshot() skill.Repository {
	r.assetsMu.RLock()
	userRepo := r.skillRepo
	builtin := r.builtinSkills
	r.assetsMu.RUnlock()
	var repos []skill.Repository
	if userRepo != nil {
		repos = append(repos, userRepo)
	}
	if builtin != nil && r.includeBuiltinGuide {
		repos = append(repos, builtin)
	}
	return newCompositeSkillRepo(repos...)
}

// Agentrunner 持有底层 ManagedRunner 实例（不再持有全局单一 sessionID）。
type Agentrunner struct {
	Runner runner.ManagedRunner // 需支持按 requestID 取消与状态查询
}

// newRunner 创建包含主 agent 与 Worker 的 Runner 及后台任务服务。
// 技能与 Worker 刷新由 Engine 在每轮 Runner.Run 前显式执行，工厂只负责装配 Agent。
func (r *runtimeState) newRunner() error {
	Runner := runner.NewRunnerWithAgentFactory(
		r.agentID,
		r.agentID,
		func(ctx context.Context, ro ag.RunOptions) (ag.Agent, error) {
			return r.initMainAgent()
		},
		// 复用已发布的 Worker 实例，避免并发 spawn 重复装配
		runner.WithAgentFactory(workerAgentName, func(ctx context.Context, ro ag.RunOptions) (ag.Agent, error) {
			worker := r.worker.Load()
			if worker == nil {
				return nil, errors.New("worker is not initialized")
			}
			return worker, nil
		}),
		runner.WithSessionService(r.sessionService),
		runner.WithMemoryService(r.memoryService),
	)
	mr, ok := Runner.(runner.ManagedRunner)
	if !ok {
		return errors.New("runner does not implement ManagedRunner (framework contract regression)")
	}
	r.agentRunner = &Agentrunner{Runner: mr}

	// 必须在 runner 初始化之后创建，Manager 内部持有该 runner
	tasks, err := taskrun.New(Runner, workerAgentName, r.sessionService)
	if err != nil {
		return fmt.Errorf("failed to initialize task run manager: %w", err)
	}
	r.tasks = tasks
	return nil
}

// refreshSkills 在每轮 run 前重新扫描技能目录并原子更新 Worker 实例，不读写配置文件也不触碰 MCP。
func (r *runtimeState) refreshSkills(ctx context.Context) error {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if r.config.snapshot() == nil {
		return ErrEngineNotReady
	}
	r.loadSkills()
	if err := ctx.Err(); err != nil {
		return err
	}
	worker, err := r.initWorker()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.worker.Store(worker)
	return nil
}

func (r *runtimeState) loadMCPFromConfig() []tool.ToolSet {
	cfg := r.config.snapshot()
	if cfg == nil {
		return nil
	}
	latestmcps := []tool.ToolSet{}
	idx := 0
	if len(cfg.HttpMcp) != 0 {
		for _, mcpConfig := range cfg.HttpMcp {
			if mcpConfig.Enabled {
				if mcpConfig.Name == "" { // 缺省名称按序号补全，避免工具前缀冲突
					mcpConfig.Name = fmt.Sprintf("mcp_%d", idx)
				}
				latestmcps = append(latestmcps, toolsets.HttpMCP(mcpConfig))
				idx++
			}
		}
	}
	if len(cfg.StdinMcp) != 0 {
		for _, stdinMcpConfig := range cfg.StdinMcp {
			if stdinMcpConfig.Enabled {
				if stdinMcpConfig.Name == "" {
					stdinMcpConfig.Name = fmt.Sprintf("mcp_%d", idx)
				}
				latestmcps = append(latestmcps, toolsets.StdinMCP(stdinMcpConfig))
				idx++
			}
		}
	}
	return latestmcps
}

type fingerprintedToolSet interface {
	ConfigFingerprint() string
}

func sameMCPConfig(running, latest tool.ToolSet) bool {
	if running.Name() != latest.Name() {
		return false
	}
	rf, rok := running.(fingerprintedToolSet)
	lf, lok := latest.(fingerprintedToolSet)
	if rok != lok {
		return false
	}
	if rok {
		return rf.ConfigFingerprint() == lf.ConfigFingerprint()
	}
	return true
}

// diffMCPtoolsets 按名称与配置指纹增量同步 MCP 工具集：配置未变时复用旧实例，
// 新增、移除、改名或同名称下配置变更时重建，并在锁外关闭旧实例。
func (r *runtimeState) diffMCPtoolsets(latestmcps []tool.ToolSet) {
	r.assetsMu.Lock()
	runningList := r.mcpToolsets
	used := make([]bool, len(runningList))
	next := make([]tool.ToolSet, 0, len(latestmcps))

	for _, latest := range latestmcps {
		reused := false
		for i, running := range runningList {
			if used[i] {
				continue
			}
			if sameMCPConfig(running, latest) {
				used[i] = true
				next = append(next, running)
				reused = true
				break
			}
		}
		if !reused {
			next = append(next, latest)
		}
	}

	var toClose []tool.ToolSet
	for i, running := range runningList {
		if !used[i] {
			toClose = append(toClose, running)
		}
	}
	r.mcpToolsets = next
	r.assetsMu.Unlock()

	for _, ts := range toClose {
		ts.Close()
	}
}

func (r *runtimeState) refreshMCPFromConfig() {
	// loadMCPFromConfig 构造的实例为惰性未连接状态，未入选的新实例无需 Close
	r.diffMCPtoolsets(r.loadMCPFromConfig())
}

// loadSkills 按优先级顺序叠加多个技能目录（先出现者覆盖同名），并更新技能列表。
func (r *runtimeState) loadSkills() {
	var repos []skill.Repository
	for _, dir := range r.skillDirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		// 不存在的目录直接跳过，避免把无效路径带进 Roots() 的技能路径提示
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			continue
		}
		if repo, err := skill.NewFSRepository(dir); err == nil && repo != nil {
			repos = append(repos, repo)
		}
	}
	repo := newCompositeSkillRepo(repos...)
	r.assetsMu.Lock()
	r.skillRepo = repo
	r.assetsMu.Unlock()
	r.publishSkillItems(repo)
}

// publishSkillItems 提取技能摘要并存入运行时缓存。
func (r *runtimeState) publishSkillItems(repo skill.Repository) {
	if repo == nil {
		r.skillsMu.Lock()
		r.skillItems = nil
		r.skillsMu.Unlock()
		return
	}
	summaries := repo.Summaries()
	items := make([]SkillItem, 0, len(summaries))
	for _, s := range summaries {
		items = append(items, SkillItem{
			Cmd:  s.Name,
			Desc: strings.ReplaceAll(s.Description, "\n", " "),
		})
	}
	r.skillsMu.Lock()
	r.skillItems = items
	r.skillsMu.Unlock()
}
