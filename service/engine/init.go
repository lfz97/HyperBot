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

	"HyperBot/service/engine/observability"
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

// Engine 编排纯 Agent 运行时、多会话并发执行登记与回调出口；零 UI 投影状态。
type Engine struct {
	runtime  *runtimeState
	runs     *runRegistry
	prepared atomic.Bool
	ready    atomic.Bool

	// prepare 在每轮 run 前刷新运行时资产，默认指向 runtime.refresh；测试可置空。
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

// runtimeState 拥有配置、Agent、工具、存储及其生命周期。
type runtimeState struct {
	config             configStore
	agentName          string
	cwd                string
	exeDir             string // 资产根目录（可执行文件所在目录）
	configFolderPath   string
	hyperBotConfigPath string
	skillFolderPath    string
	skillRepo          *skill.FSRepository
	builtinSkills      skill.Repository
	agentRunner        *Agentrunner
	sessionService     session.Service
	frameworkLogFile   *os.File
	memoryService      memory.Service
	observer           observability.ObserverService
	systemPrompt       string
	workerPrompt       string
	mcpToolsets        []tool.ToolSet // 按轮增量更新的 MCP 工具集
	builtinTools       []tool.Tool
	builtinToolsets    []tool.ToolSet
	workerToolsets     []tool.ToolSet // Worker 独立 localexec 实例，命令作业表与主 agent 隔离
	tasks              *taskrun.Manager
	worker             atomic.Pointer[llmagent.LLMAgent]
	sink               *sinkHolder
	viewSteer          viewSteer
	skillsMu           sync.RWMutex
	skillItems         []SkillItem
	refreshMu          sync.Mutex
	assetsMu           sync.RWMutex
}

func (r *runtimeState) mcpToolsetsSnapshot() []tool.ToolSet {
	r.assetsMu.RLock()
	defer r.assetsMu.RUnlock()
	if len(r.mcpToolsets) == 0 {
		return nil
	}
	return append([]tool.ToolSet(nil), r.mcpToolsets...)
}

func (r *runtimeState) skillRepoSnapshot() *skill.FSRepository {
	r.assetsMu.RLock()
	defer r.assetsMu.RUnlock()
	return r.skillRepo
}

func (r *runtimeState) mainSkillRepoSnapshot() skill.Repository {
	r.assetsMu.RLock()
	userRepo := r.skillRepo
	builtin := r.builtinSkills
	r.assetsMu.RUnlock()
	var repos []skill.Repository
	if userRepo != nil {
		repos = append(repos, userRepo)
	}
	if builtin != nil {
		repos = append(repos, builtin)
	}
	return newCompositeSkillRepo(repos...)
}

// Agentrunner 持有底层 ManagedRunner 实例（不再持有全局单一 sessionID）。
type Agentrunner struct {
	Runner runner.ManagedRunner // 需支持按 requestID 取消与状态查询
}

// newRunner 创建包含主 agent 与 Worker 的 Runner 及后台任务服务。
// 配置刷新由 Engine 在每轮 Runner.Run 前显式执行，工厂只负责装配 Agent。
func (r *runtimeState) newRunner() error {
	Runner := runner.NewRunnerWithAgentFactory(
		r.agentName,
		r.agentName,
		func(ctx context.Context, ro ag.RunOptions) (ag.Agent, error) {
			return r.initMainAgent()
		},
		// 复用 refresh 发布的 Worker 实例，避免并发 spawn 重复刷新配置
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

// refresh 刷新配置、MCP 工具集与技能仓库，并原子更新 Worker 实例。
// 持 refreshMu 串行化多会话并发刷新，并在步骤间检查 ctx，避免与 Shutdown 并发。
func (r *runtimeState) refresh(ctx context.Context) error {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()

	r.loadConfig()
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.config.snapshot() == nil {
		return ErrEngineNotReady
	}
	r.refreshMCPFromConfig()
	if err := ctx.Err(); err != nil {
		return err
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

// loadConfig 热重载配置文件，解析或校验失败时保留旧配置并发送警告通知。
func (r *runtimeState) loadConfig() {
	c, err := config.LoadConfig(r.hyperBotConfigPath)
	if err == nil {
		err = c.Validate()
	}
	if err != nil {
		r.sink.emitNotice("", Notice{
			Kind:   NoticeWarning,
			Code:   "config_reload_failed",
			Params: map[string]string{"err": err.Error()},
		})
		return
	}
	r.config.replace(c)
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

// loadSkills 重新加载技能目录并更新技能列表。
func (r *runtimeState) loadSkills() {
	repo, _ := skill.NewFSRepository(r.skillFolderPath)
	r.assetsMu.Lock()
	r.skillRepo = repo
	r.assetsMu.Unlock()
	r.publishSkillItems(repo)
}

// publishSkillItems 提取技能摘要并存入运行时缓存。
func (r *runtimeState) publishSkillItems(repo *skill.FSRepository) {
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
