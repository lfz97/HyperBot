package layout

import (
	"path/filepath"
	"strings"
)

// 单根目录（默认 ~/.hyperbot/）共享目录与文件名契约，作为全仓磁盘布局的唯一事实来源。
// 本包保持零内部依赖，供 engine、logx、adapter、gateway、tui 与 boot 统一引用。
const (
	// 环境变量
	EnvHomeDir = "HYPERBOT_HOME"

	// 目录名
	HomeFolder             = ".hyperbot"
	GatewayFolder          = "gateway"
	AgentsFolder           = "agents"
	SkillsFolder           = "skills" // 仅用于 Agent 私有 skills/
	AdaptersFolder         = "adapters"
	HTTPAdapterFolder      = "http"
	IMAdapterFolder        = "im"
	SchedulerAdapterFolder = "scheduler"
	RunFolder              = "run"
	StateFolder            = "state" // 过渡目录，待 Phase 2 (im.db) 移除
	CacheFolder            = "cache"
	ToolOutputsFolder      = "tool-outputs"
	LogsFolder             = "logs"
	IMInboxFolder          = "im-inbox"
	LogAgentsDir           = "agents"

	// 根目录配置文件（过渡期保留，待 Phase 2/3 移除）
	GatewayConfigFile  = "gateway.json"
	MCPConfigFile      = "mcp.json"
	AdaptersConfigFile = "adapters.json"

	// 各模块私有存储与运行态文件
	GatewayDBFile   = "gateway.db"
	HTTPConfigFile  = "config.json"
	IMDBFile        = "im.db"
	SchedulerDBFile = "scheduler.db"
	DaemonStateFile = "daemon.json"
	TUIConfigFile   = "tui.json"
	IMBindingsFile  = "im-reply-bindings.json" // 过渡文件，待 Phase 2 (im.db) 移除

	// logs/ 日志文件
	DaemonLogFile  = "daemon.log"
	AdapterLogFile = "adapter.log"
	TUILogFile     = "tui.log"

	// agents/<id>/ 清单、人设与 SQLite 数据库文件（完整列出伴生文件，不做后缀拼接）
	AgentConfigFile  = "agent.json"
	SoulFile         = "SOUL.md"
	AgentsRulesFile  = "AGENTS.md"
	UserProfileFile  = "USER.md"
	WorkerRulesFile  = "WORKER.md"
	SessionDBFile    = "session.db"
	SessionDBWALFile = "session.db-wal"
	SessionDBSHMFile = "session.db-shm"
	MemoryDBFile     = "memory.db"
	MemoryDBWALFile  = "memory.db-wal"
	MemoryDBSHMFile  = "memory.db-shm"
)

// Home 封装 HyperBot 根目录（如 ~/.hyperbot）及其全部子目录/文件路径解析器。
// 零值或空目录输入时，所有 getter 安全返回空串或 nil，绝不退化为相对文件名。
type Home struct {
	dir string
}

// NewHome 以给定根目录构造 Home 解析器；空白字符串返回零值 Home。
func NewHome(homeDir string) Home {
	trimmed := strings.TrimSpace(homeDir)
	if trimmed == "" {
		return Home{}
	}
	return Home{dir: filepath.Clean(trimmed)}
}

// DefaultHome 基于操作系统用户主目录构造默认 <userHome>/.hyperbot 解析器；空白输入返回零值 Home。
func DefaultHome(userHomeDir string) Home {
	trimmed := strings.TrimSpace(userHomeDir)
	if trimmed == "" {
		return Home{}
	}
	return NewHome(filepath.Join(trimmed, HomeFolder))
}

// Dir 返回规范化后的根目录路径；未设置时返回空串。
func (h Home) Dir() string { return h.dir }

// Join 在根目录基础上拼接子路径；根目录为空时返回空串。
func (h Home) Join(elem ...string) string {
	return joinUnder(h.dir, elem...)
}

func (h Home) GatewayConfig() string  { return h.Join(GatewayConfigFile) }
func (h Home) MCPConfig() string      { return h.Join(MCPConfigFile) }
func (h Home) AdaptersConfig() string { return h.Join(AdaptersConfigFile) }

func (h Home) GatewayDir() string { return h.Join(GatewayFolder) }
func (h Home) GatewayDB() string  { return h.Join(GatewayFolder, GatewayDBFile) }

func (h Home) AdaptersDir() string         { return h.Join(AdaptersFolder) }
func (h Home) HTTPAdapterDir() string      { return h.Join(AdaptersFolder, HTTPAdapterFolder) }
func (h Home) HTTPConfig() string          { return h.Join(AdaptersFolder, HTTPAdapterFolder, HTTPConfigFile) }
func (h Home) IMAdapterDir() string        { return h.Join(AdaptersFolder, IMAdapterFolder) }
func (h Home) IMDB() string                { return h.Join(AdaptersFolder, IMAdapterFolder, IMDBFile) }
func (h Home) SchedulerAdapterDir() string { return h.Join(AdaptersFolder, SchedulerAdapterFolder) }
func (h Home) SchedulerDB() string {
	return h.Join(AdaptersFolder, SchedulerAdapterFolder, SchedulerDBFile)
}

func (h Home) RunDir() string      { return h.Join(RunFolder) }
func (h Home) DaemonState() string { return h.Join(RunFolder, DaemonStateFile) }
func (h Home) TUIConfig() string   { return h.Join(RunFolder, TUIConfigFile) }

func (h Home) StateDir() string   { return h.Join(StateFolder) }
func (h Home) IMBindings() string { return h.Join(StateFolder, IMBindingsFile) }

func (h Home) CacheDir() string       { return h.Join(CacheFolder) }
func (h Home) ToolOutputsDir() string { return h.Join(CacheFolder, ToolOutputsFolder) }
func (h Home) IMInboxDir() string     { return h.Join(CacheFolder, IMInboxFolder) }

func (h Home) LogsDir() string { return h.Join(LogsFolder) }
func (h Home) Logs() Logs      { return NewLogsDir(h.LogsDir()) }

func (h Home) AgentsDir() string { return h.Join(AgentsFolder) }

// Agent 返回 agents/<agentID> 的路径解析器；根目录或 agentID 为空时返回零值 Agent。
func (h Home) Agent(agentID string) Agent {
	id := strings.TrimSpace(agentID)
	if h.dir == "" || id == "" {
		return Agent{}
	}
	return NewAgentDir(h.Join(AgentsFolder, id))
}

// Agent 封装单个 Agent 私有数据目录（agents/<id>）的路径解析器。
// 零值或空目录输入时，所有 getter 安全返回空串或 nil。
type Agent struct {
	dir string
}

// NewAgentDir 以给定 Agent 数据目录构造 Agent 解析器；空白字符串返回零值 Agent。
func NewAgentDir(dataDir string) Agent {
	trimmed := strings.TrimSpace(dataDir)
	if trimmed == "" {
		return Agent{}
	}
	return Agent{dir: filepath.Clean(trimmed)}
}

// Dir 返回规范化后的 Agent 数据目录路径；未设置时返回空串。
func (a Agent) Dir() string { return a.dir }

// Join 在 Agent 数据目录基础上拼接子路径；目录为空时返回空串。
func (a Agent) Join(elem ...string) string {
	return joinUnder(a.dir, elem...)
}

func (a Agent) Config() string      { return a.Join(AgentConfigFile) }
func (a Agent) SkillsDir() string   { return a.Join(SkillsFolder) }
func (a Agent) Soul() string        { return a.Join(SoulFile) }
func (a Agent) AgentsRules() string { return a.Join(AgentsRulesFile) }
func (a Agent) UserProfile() string { return a.Join(UserProfileFile) }
func (a Agent) WorkerRules() string { return a.Join(WorkerRulesFile) }

func (a Agent) SessionDB() string    { return a.Join(SessionDBFile) }
func (a Agent) SessionDBWAL() string { return a.Join(SessionDBWALFile) }
func (a Agent) SessionDBSHM() string { return a.Join(SessionDBSHMFile) }

// SessionDBFiles 返回 session.db 及其 WAL/SHM 伴生文件的完整路径列表；目录为空时返回 nil。
func (a Agent) SessionDBFiles() []string {
	if a.dir == "" {
		return nil
	}
	return []string{a.SessionDB(), a.SessionDBWAL(), a.SessionDBSHM()}
}

func (a Agent) MemoryDB() string    { return a.Join(MemoryDBFile) }
func (a Agent) MemoryDBWAL() string { return a.Join(MemoryDBWALFile) }
func (a Agent) MemoryDBSHM() string { return a.Join(MemoryDBSHMFile) }

// MemoryDBFiles 返回 memory.db 及其 WAL/SHM 伴生文件的完整路径列表；目录为空时返回 nil。
func (a Agent) MemoryDBFiles() []string {
	if a.dir == "" {
		return nil
	}
	return []string{a.MemoryDB(), a.MemoryDBWAL(), a.MemoryDBSHM()}
}

// Logs 封装 logs/ 目录及其各日志文件路径解析器。
// 零值或空目录输入时，所有 getter 安全返回空串。
type Logs struct {
	dir string
}

// NewLogsDir 以给定日志根目录构造 Logs 解析器；空白字符串返回零值 Logs。
func NewLogsDir(logsDir string) Logs {
	trimmed := strings.TrimSpace(logsDir)
	if trimmed == "" {
		return Logs{}
	}
	return Logs{dir: filepath.Clean(trimmed)}
}

// Dir 返回规范化后的日志根目录路径；未设置时返回空串。
func (l Logs) Dir() string { return l.dir }

func (l Logs) Daemon() string    { return joinUnder(l.dir, DaemonLogFile) }
func (l Logs) Adapter() string   { return joinUnder(l.dir, AdapterLogFile) }
func (l Logs) TUI() string       { return joinUnder(l.dir, TUILogFile) }
func (l Logs) AgentsDir() string { return joinUnder(l.dir, LogAgentsDir) }

// Agent 返回指定日志名对应的 agents/<name>.log 路径；目录或 name 为空时返回空串。
// 调用方负责对 agentID 做日志文件名清洗后再传入。
func (l Logs) Agent(name string) string {
	trimmed := strings.TrimSpace(name)
	if l.dir == "" || trimmed == "" {
		return ""
	}
	return joinUnder(l.dir, LogAgentsDir, trimmed+".log")
}

func joinUnder(root string, elem ...string) string {
	if root == "" {
		return ""
	}
	parts := make([]string, 0, len(elem)+1)
	parts = append(parts, root)
	parts = append(parts, elem...)
	return filepath.Join(parts...)
}
