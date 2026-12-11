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

type Engine struct {
	config              configStore
	Agentname           string
	CWD                 string
	ExeDir              string // 资产根目录（可执行文件所在目录）
	ConfigFolderPath    string
	HyperBotConfigPath  string
	SkillFolderPath     string
	SkillRepo           *skill.FSRepository
	AgentRunner_p       *Agentrunner
	SessionService_p    session.Service
	FrameworkLogFile_p  *os.File // 持有日志文件句柄以防被 GC 回收
	SqliteMemoryService memory.Service
	ob                  observability.ObserverService
	Systemprompt        string
	WorkerPrompt        string
	mcpToolsets         []tool.ToolSet // 按轮增量更新的 MCP 工具集
	builtinTools        []tool.Tool
	builtinToolsets     []tool.ToolSet
	workerToolsets      []tool.ToolSet // Worker 独立 localexec 实例，命令作业表与主 agent 隔离

	// taskrun 后台任务组件：worker 由 refresh 原子发布，避免并发 spawn 重复初始化
	tasks  *taskrun.Manager
	worker atomic.Pointer[llmagent.LLMAgent]

	// retry 由每轮 SubmitInput 重置，受 e.mu 保护
	retry retryController

	// bootState 与 firstStartupFields 须通过 setBootState 在同一临界区内成对读写
	bootState          string
	firstStartupFields map[string]string

	mu           sync.Mutex // 保护可观察状态与 turn 状态机字段
	shutdownOnce sync.Once
	turnWG       sync.WaitGroup // 跟踪在途 turn goroutine，供 Shutdown 等待其退出
	shuttingDown bool           // 受 mu 保护；置位后拒绝新 turn 并保证 Wait 不再遇到 Add
	records      []string
	version      uint64
	runState     RunState
	notice       notice
	startup      StartupInfo
	startupOK    bool
	skills       []SkillItem

	// todo 快照缓存：以 records version 为键失效；dismissed 记录"全部完成后
	// 用户已提交新输入"时的清单快照，用于隐藏已完成的旧清单。
	todoCacheVersion  uint64
	todoCacheJSON     string
	todoDismissed     string
	todoDismissWanted bool

	curRequestID string             // 当前 turn 的请求 ID，用于取消与 steer 定位
	runCancel    context.CancelFunc // 当前 turn 的上下文取消函数，受 mu 保护

	// 自带互斥锁以避免在工具并发回调中与 e.mu 产生锁竞争
	view viewSteer
}

type Agentrunner struct {
	Runner    runner.ManagedRunner // 需支持按 requestID 取消与状态查询
	SessionId string
}

// newRunner 创建包含主 agent 与 Worker 的 Runner 及后台任务服务。
func (e *Engine) newRunner() error {
	Runner := runner.NewRunnerWithAgentFactory(
		(*e).Agentname,
		(*e).Agentname,
		func(ctx context.Context, ro ag.RunOptions) (ag.Agent, error) {
			if err := (*e).refresh(); err != nil {
				return nil, err
			}
			return e.initMainAgent()
		},
		// 复用 refresh 发布的 Worker 实例，避免并发 spawn 重复刷新配置
		runner.WithAgentFactory(workerAgentName, func(ctx context.Context, ro ag.RunOptions) (ag.Agent, error) {
			worker := (*e).worker.Load()
			if worker == nil {
				return nil, errors.New("worker is not initialized")
			}
			return worker, nil
		}),
		runner.WithSessionService((*e).SessionService_p),
		runner.WithMemoryService((*e).SqliteMemoryService),
	)
	mr, ok := Runner.(runner.ManagedRunner)
	if !ok {
		return errors.New("runner does not implement ManagedRunner (framework contract regression)")
	}
	(*e).AgentRunner_p = &Agentrunner{
		Runner: mr,
	}

	// 必须在 runner 初始化之后创建，Manager 内部持有该 runner
	tasks, err := taskrun.New(Runner, workerAgentName, (*e).SessionService_p)
	if err != nil {
		return fmt.Errorf("failed to initialize task run manager: %w", err)
	}
	(*e).tasks = tasks
	return nil
}

// refresh 刷新配置、MCP 工具集与技能仓库，并原子更新 Worker 实例。
func (e *Engine) refresh() error {
	e.loadConfig()
	e.refreshMCPFromConfig()
	e.loadSkills()
	worker, err := e.initWorker()
	if err != nil {
		return err
	}
	(*e).worker.Store(worker)
	return nil
}

// loadConfig 热重载配置文件，解析或校验失败时保留旧配置并发送警告通知。
func (e *Engine) loadConfig() {
	c, err := config.LoadConfig((*e).HyperBotConfigPath)
	if err == nil {
		err = c.Validate()
	}
	if err != nil {
		(*e).setNotice(NoticeWarning, "config_reload_failed", map[string]string{"err": err.Error()})
		return
	}
	e.config.replace(c)
}

func (e *Engine) loadMCPFromConfig() []tool.ToolSet {
	cfg := e.config.snapshot()
	latestmcps := []tool.ToolSet{}
	idx := 0
	if len(cfg.HttpMcp) != 0 {
		for _, mcpConfig := range cfg.HttpMcp {
			if mcpConfig.Enabled == true {
				if mcpConfig.Name == "" { // 缺省名称按序号补全，避免工具前缀冲突
					mcpConfig.Name = fmt.Sprintf("mcp_%d", idx)
				}
				mcpToolSet := toolsets.HttpMCP(mcpConfig)
				latestmcps = append(latestmcps, mcpToolSet)
				idx++
			}

		}
	}
	if len(cfg.StdinMcp) != 0 {
		for _, stdinMcpConfig := range cfg.StdinMcp {
			if stdinMcpConfig.Enabled == true {
				if stdinMcpConfig.Name == "" {
					stdinMcpConfig.Name = fmt.Sprintf("mcp_%d", idx)
				}
				stdinMcpToolSet := toolsets.StdinMCP(stdinMcpConfig)
				latestmcps = append(latestmcps, stdinMcpToolSet)
				idx++
			}
		}
	}
	return latestmcps
}

// diffMCPtoolsets 按名称增量同步 MCP 工具集，同名复用，移除或改名时关闭旧实例。
func (e *Engine) diffMCPtoolsets(latestmcps []tool.ToolSet) {

	common := []tool.ToolSet{}
	new := []tool.ToolSet{}
	for _, latestItem := range latestmcps {
		for _, runningItem := range (*e).mcpToolsets {
			if runningItem.Name() == latestItem.Name() {
				common = append(common, runningItem)
			}
		}
	}

	// 无交集时必须显式关闭旧实例，否则下方循环无法匹配到差异项导致泄漏
	if len(common) == 0 {
		for _, ts := range (*e).mcpToolsets {
			ts.Close()
		}
		(*e).mcpToolsets = latestmcps

	} else {
		for _, running := range (*e).mcpToolsets {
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
					new = append(new, latest)
				}
			}
		}
		new = append(new, common...)
		(*e).mcpToolsets = new
	}

}

func (e *Engine) refreshMCPFromConfig() {
	// loadMCPFromConfig 构造的实例为惰性未连接状态，未入选的新实例无需 Close
	e.diffMCPtoolsets(e.loadMCPFromConfig())
}

// loadSkills 重新加载技能目录并更新技能列表。
func (e *Engine) loadSkills() {
	(*e).SkillRepo, _ = skill.NewFSRepository((*e).SkillFolderPath)
	e.publishSkillItems()
}

// publishSkillItems 提取技能摘要并发布到 UI 可观察状态。
func (e *Engine) publishSkillItems() {
	if (*e).SkillRepo == nil {
		return
	}
	summaries := (*e).SkillRepo.Summaries()
	itms := []SkillItem{}
	for _, s := range summaries {
		des := strings.ReplaceAll(s.Description, "\n", " ")
		itms = append(itms, SkillItem{
			Cmd:  s.Name,
			Desc: des,
		})
	}
	(*e).setSkillItems(itms)
}
