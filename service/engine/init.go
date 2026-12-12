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

// Engine 编排运行时、轮次与 UI 状态；turnManager 只登记轮次，不反向持有运行时与视图。
type Engine struct {
	runtime *runtimeState
	turns   *turnManager
	view    *viewState

	// prepare 在每轮 run 前刷新运行时资产，默认指向 runtime.refresh；测试可置空。
	prepare func(context.Context) error

	shutdownOnce sync.Once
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
	view               *viewState
	viewSteer          viewSteer
}

// Agentrunner 持有 Runner 与会话 ID。SessionID 会被 pull 链、turn goroutine
// 与 TUI 异步命令并发访问，必须通过方法读写而不是直接改字段。
type Agentrunner struct {
	Runner runner.ManagedRunner // 需支持按 requestID 取消与状态查询

	mu        sync.RWMutex
	sessionID string
}

// SessionID 返回当前会话 ID。
func (r *Agentrunner) SessionID() string {
	if r == nil {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.sessionID
}

// SetSessionID 更新当前会话 ID。
func (r *Agentrunner) SetSessionID(id string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.sessionID = id
	r.mu.Unlock()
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
// 步骤之间检查 ctx，取消后尽快让出，避免 Shutdown 与运行时装配并发。
func (r *runtimeState) refresh(ctx context.Context) error {
	r.loadConfig()
	if err := ctx.Err(); err != nil {
		return err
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
		r.view.setNotice(NoticeWarning, "config_reload_failed", map[string]string{"err": err.Error()})
		return
	}
	r.config.replace(c)
}

func (r *runtimeState) loadMCPFromConfig() []tool.ToolSet {
	cfg := r.config.snapshot()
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

// diffMCPtoolsets 按名称增量同步 MCP 工具集，同名复用，移除或改名时关闭旧实例。
func (r *runtimeState) diffMCPtoolsets(latestmcps []tool.ToolSet) {
	common := []tool.ToolSet{}
	added := []tool.ToolSet{}
	for _, latestItem := range latestmcps {
		for _, runningItem := range r.mcpToolsets {
			if runningItem.Name() == latestItem.Name() {
				common = append(common, runningItem)
			}
		}
	}

	// 无交集时必须显式关闭旧实例，否则下方循环无法匹配到差异项导致泄漏
	if len(common) == 0 {
		for _, ts := range r.mcpToolsets {
			ts.Close()
		}
		r.mcpToolsets = latestmcps
		return
	}

	for _, running := range r.mcpToolsets {
		for i := 0; i < len(common); i++ {
			if common[i].Name() == running.Name() {
				break
			}
			if i == len(common)-1 {
				running.Close()
			}
		}
	}
	for _, latest := range latestmcps {
		for i := 0; i < len(common); i++ {
			if common[i].Name() == latest.Name() {
				break
			}
			if i == len(common)-1 {
				added = append(added, latest)
			}
		}
	}
	r.mcpToolsets = append(added, common...)
}

func (r *runtimeState) refreshMCPFromConfig() {
	// loadMCPFromConfig 构造的实例为惰性未连接状态，未入选的新实例无需 Close
	r.diffMCPtoolsets(r.loadMCPFromConfig())
}

// loadSkills 重新加载技能目录并更新技能列表。
func (r *runtimeState) loadSkills() {
	r.skillRepo, _ = skill.NewFSRepository(r.skillFolderPath)
	r.publishSkillItems()
}

// publishSkillItems 提取技能摘要并发布到 UI 可观察状态。
func (r *runtimeState) publishSkillItems() {
	if r.skillRepo == nil {
		return
	}
	summaries := r.skillRepo.Summaries()
	items := []SkillItem{}
	for _, s := range summaries {
		items = append(items, SkillItem{
			Cmd:  s.Name,
			Desc: strings.ReplaceAll(s.Description, "\n", " "),
		})
	}
	r.view.setSkillItems(items)
}
