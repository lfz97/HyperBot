package logx

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	DaemonLogFile  = "daemon.log"
	AdapterLogFile = "adapter.log"
	TUILogFile     = "tui.log"
	AgentsDirName  = "agents"

	ComponentDaemon    = "daemon"
	ComponentGateway   = "gateway"
	ComponentAdapter   = "adapter"
	ComponentAgent     = "agent"
	ComponentTUI       = "tui"
	ComponentFramework = "framework"
	ComponentMCP       = "mcp"
)

// Mode 区分常驻 Daemon 与纯客户端 TUI 进程的日志输出拓扑。
type Mode string

const (
	ModeDaemon Mode = "daemon"
	ModeTUI    Mode = "tui"
)

// Options 配置日志管理器的目录、模式、级别与轮转策略。
type Options struct {
	LogsDir string
	Mode    Mode
	Level   string // debug / info / warn / error；空值默认 debug
	Rotate  RotateConfig
}

type agentLogEntry struct {
	writer    *RotatingWriter
	direct    *zap.SugaredLogger
	framework *zap.SugaredLogger
}

// Manager 统一管理单个进程内所有轮转日志文件及按模块/Agent 分流的 Logger。
// Daemon 模式下拆分 daemon.log、adapter.log 与 agents/<id>.log；
// TUI 模式下全部统一写入 tui.log，杜绝跨进程并发抢写同一日志文件。
type Manager struct {
	mode        Mode
	logsDir     string
	primaryPath string
	level       zapcore.Level
	rotate      RotateConfig

	primaryWriter *RotatingWriter
	primarySink   zapcore.WriteSyncer
	openErr       error

	daemon    *zap.SugaredLogger
	gateway   *zap.SugaredLogger
	tui       *zap.SugaredLogger
	framework *zap.SugaredLogger
	mcp       *zap.SugaredLogger

	mu            sync.RWMutex
	closed        bool
	adapterWriter *RotatingWriter
	adapterLogger *zap.SugaredLogger
	agents        map[string]*agentLogEntry
}

var (
	nopSugar       = zap.NewNop().Sugar()
	defaultManager atomic.Pointer[Manager]
)

// ParseLevel 解析日志级别字符串，无法识别或为空时回退 DebugLevel。
func ParseLevel(raw string) zapcore.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug", "":
		return zapcore.DebugLevel
	case "info":
		return zapcore.InfoLevel
	case "warn", "warning":
		return zapcore.WarnLevel
	case "error":
		return zapcore.ErrorLevel
	default:
		return zapcore.DebugLevel
	}
}

// NewManager 创建进程级日志管理器；主日志文件打开失败时降级到 io.Discard 并通过 OpenErr() 暴露错误。
func NewManager(opts Options) *Manager {
	mode := opts.Mode
	if mode != ModeTUI {
		mode = ModeDaemon
	}
	logsDir := strings.TrimSpace(opts.LogsDir)
	primaryName := DaemonLogFile
	if mode == ModeTUI {
		primaryName = TUILogFile
	}
	primaryPath := ""
	if logsDir != "" {
		primaryPath = filepath.Join(logsDir, primaryName)
	}

	level := ParseLevel(opts.Level)
	m := &Manager{
		mode:        mode,
		logsDir:     logsDir,
		primaryPath: primaryPath,
		level:       level,
		rotate:      opts.Rotate,
		primarySink: zapcore.AddSync(io.Discard),
		agents:      make(map[string]*agentLogEntry),
	}

	if primaryPath != "" {
		rw, err := NewRotatingWriter(primaryPath, opts.Rotate)
		if err == nil {
			m.primaryWriter = rw
			m.primarySink = rw
		} else {
			m.openErr = err
		}
	}

	m.daemon = newSugar(m.primarySink, level, ComponentDaemon, 0, "component", ComponentDaemon)
	m.gateway = newSugar(m.primarySink, level, ComponentGateway, 0, "component", ComponentGateway)
	m.tui = newSugar(m.primarySink, level, ComponentTUI, 0, "component", ComponentTUI)
	m.framework = newSugar(m.primarySink, level, ComponentFramework, 1, "component", ComponentFramework)
	m.mcp = newSugar(m.primarySink, level, ComponentMCP, 1, "component", ComponentMCP)
	return m
}

func newEncoderConfig() zapcore.EncoderConfig {
	return zapcore.EncoderConfig{
		TimeKey:        "ts",
		LevelKey:       "lvl",
		NameKey:        "name",
		CallerKey:      "caller",
		MessageKey:     "message",
		StacktraceKey:  "stacktrace",
		LineEnding:     zapcore.DefaultLineEnding,
		EncodeLevel:    zapcore.CapitalLevelEncoder,
		EncodeTime:     zapcore.RFC3339TimeEncoder,
		EncodeDuration: zapcore.SecondsDurationEncoder,
		EncodeCaller:   zapcore.ShortCallerEncoder,
	}
}

func newSugar(sink zapcore.WriteSyncer, level zapcore.Level, name string, callerSkip int, kv ...any) *zap.SugaredLogger {
	core := zapcore.NewCore(
		zapcore.NewConsoleEncoder(newEncoderConfig()),
		sink,
		level,
	)
	opts := []zap.Option{zap.AddCaller()}
	if callerSkip > 0 {
		opts = append(opts, zap.AddCallerSkip(callerSkip))
	}
	base := zap.New(core, opts...)
	if name != "" {
		base = base.Named(name)
	}
	s := base.Sugar()
	if len(kv) > 0 {
		s = s.With(kv...)
	}
	return s
}

// OpenErr 返回主日志文件打开失败时的原始错误（nil 表示打开成功或未配置路径）。
func (m *Manager) OpenErr() error {
	if m == nil {
		return nil
	}
	return m.openErr
}

// LogsDir 返回日志根目录路径。
func (m *Manager) LogsDir() string {
	if m == nil {
		return ""
	}
	return m.logsDir
}

// PrimaryPath 返回主日志文件路径（daemon.log 或 tui.log）。
func (m *Manager) PrimaryPath() string {
	if m == nil {
		return ""
	}
	return m.primaryPath
}

// AdapterPath 返回适配器日志文件路径（仅 Daemon 模式有效）。
func (m *Manager) AdapterPath() string {
	if m == nil || m.logsDir == "" || m.mode != ModeDaemon {
		return ""
	}
	return filepath.Join(m.logsDir, AdapterLogFile)
}

// AgentPath 返回指定 Agent 的独立日志文件路径（仅 Daemon 模式有效）。
func (m *Manager) AgentPath(agentID string) string {
	if m == nil || m.logsDir == "" || m.mode != ModeDaemon {
		return ""
	}
	return filepath.Join(m.logsDir, AgentsDirName, SanitizeAgentLogName(agentID)+".log")
}

// Daemon 返回 Daemon HTTP/SSE 控制面 logger。
func (m *Manager) Daemon() *zap.SugaredLogger {
	if m == nil {
		return nopSugar
	}
	if m.mode == ModeTUI {
		return m.tui
	}
	return m.daemon
}

// Gateway 返回 Gateway 调度内核 logger。
func (m *Manager) Gateway() *zap.SugaredLogger {
	if m == nil {
		return nopSugar
	}
	if m.mode == ModeTUI {
		return m.tui
	}
	return m.gateway
}

// TUI 返回 TUI 客户端 logger。
func (m *Manager) TUI() *zap.SugaredLogger {
	if m == nil {
		return nopSugar
	}
	return m.tui
}

// Framework 返回供 trpc-agent-go 全局 logger（无 ctx）使用的 logger（带 CallerSkip=1）。
func (m *Manager) Framework() *zap.SugaredLogger {
	if m == nil {
		return nopSugar
	}
	return m.framework
}

// MCP 返回供 trpc-mcp-go 全局 logger 使用的 logger（带 CallerSkip=1）。
func (m *Manager) MCP() *zap.SugaredLogger {
	if m == nil {
		return nopSugar
	}
	return m.mcp
}

// Adapter 返回外围适配器 logger（Daemon 模式下按需惰性打开 logs/adapter.log）。
func (m *Manager) Adapter() *zap.SugaredLogger {
	if m == nil {
		return nopSugar
	}
	if m.mode == ModeTUI {
		return m.tui
	}

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nopSugar
	}
	if m.adapterLogger != nil {
		l := m.adapterLogger
		m.mu.RUnlock()
		return l
	}
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nopSugar
	}
	if m.adapterLogger != nil {
		return m.adapterLogger
	}
	sink := m.primarySink
	if m.logsDir != "" && m.openErr == nil {
		if rw, err := NewRotatingWriter(filepath.Join(m.logsDir, AdapterLogFile), m.rotate); err == nil {
			m.adapterWriter = rw
			sink = rw
		} else {
			m.daemon.Warnf("open adapter log failed, fallback to daemon log: %v", err)
		}
	}
	m.adapterLogger = newSugar(sink, m.level, ComponentAdapter, 0, "component", ComponentAdapter)
	return m.adapterLogger
}

// Agent 返回指定 Agent 的直接调用 logger（按需惰性打开 logs/agents/<agent-id>.log）。
func (m *Manager) Agent(agentID string) *zap.SugaredLogger {
	entry := m.agentEntry(agentID)
	if entry == nil {
		return nopSugar
	}
	return entry.direct
}

// AgentForFramework 返回供 trpc-agent-go/log.*Context 钩子调用的 Agent logger（带 CallerSkip=1）。
func (m *Manager) AgentForFramework(agentID string) *zap.SugaredLogger {
	entry := m.agentEntry(agentID)
	if entry == nil {
		return nopSugar
	}
	return entry.framework
}

func (m *Manager) agentEntry(agentID string) *agentLogEntry {
	if m == nil {
		return nil
	}
	if m.mode == ModeTUI {
		return &agentLogEntry{direct: m.tui, framework: m.framework}
	}
	rawID := strings.TrimSpace(agentID)
	if rawID == "" {
		return &agentLogEntry{direct: m.gateway, framework: m.framework}
	}
	safeName := SanitizeAgentLogName(rawID)

	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return nil
	}
	if entry := m.agents[safeName]; entry != nil {
		m.mu.RUnlock()
		return entry
	}
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	if entry := m.agents[safeName]; entry != nil {
		return entry
	}

	sink := m.primarySink
	var rw *RotatingWriter
	if m.logsDir != "" && m.openErr == nil {
		path := filepath.Join(m.logsDir, AgentsDirName, safeName+".log")
		var err error
		rw, err = NewRotatingWriter(path, m.rotate)
		if err == nil {
			sink = rw
		} else {
			m.daemon.Warnf("open agent log (%s) failed, fallback to daemon log: %v", rawID, err)
		}
	}
	entry := &agentLogEntry{
		writer:    rw,
		direct:    newSugar(sink, m.level, ComponentAgent, 0, "component", ComponentAgent, "agent", rawID),
		framework: newSugar(sink, m.level, ComponentAgent, 1, "component", ComponentAgent, "agent", rawID),
	}
	m.agents[safeName] = entry
	return entry
}

// StdLogWriter 返回供标准库 log.SetOutput 使用的主日志写入目标。
func (m *Manager) StdLogWriter() io.Writer {
	if m == nil {
		return io.Discard
	}
	return m.primarySink
}

// RecoveryWriter 返回供 Gin panic recovery 写入 daemon 日志的 io.Writer。
func (m *Manager) RecoveryWriter() io.Writer {
	if m == nil {
		return io.Discard
	}
	return &lineLogWriter{logFn: func(line string) {
		m.Daemon().Error(line)
	}}
}

// Close 幂等刷盘并关闭该管理器打开的全部轮转日志文件。
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	adapterW := m.adapterWriter
	m.adapterWriter = nil
	m.adapterLogger = nil
	agentEntries := m.agents
	m.agents = nil
	m.mu.Unlock()

	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, entry := range agentEntries {
		if entry != nil && entry.writer != nil {
			recordErr(entry.writer.Close())
		}
	}
	if adapterW != nil {
		recordErr(adapterW.Close())
	}
	if m.primaryWriter != nil {
		recordErr(m.primaryWriter.Close())
	}
	return firstErr
}

// SetDefault 安装进程默认日志管理器并返回先前实例（传 nil 恢复静默 Nop）。
func SetDefault(m *Manager) *Manager {
	return defaultManager.Swap(m)
}

// Default 返回当前进程安装的日志管理器（未安装时返回 nil）。
func Default() *Manager {
	return defaultManager.Load()
}

// Daemon 返回默认管理器的 Daemon logger（未初始化时静默 Nop）。
func Daemon() *zap.SugaredLogger {
	return Default().Daemon()
}

// Gateway 返回默认管理器的 Gateway logger（未初始化时静默 Nop）。
func Gateway() *zap.SugaredLogger {
	return Default().Gateway()
}

// Adapter 返回默认管理器的 Adapter logger（未初始化时静默 Nop）。
func Adapter() *zap.SugaredLogger {
	return Default().Adapter()
}

// TUI 返回默认管理器的 TUI logger（未初始化时静默 Nop）。
func TUI() *zap.SugaredLogger {
	return Default().TUI()
}

// Agent 返回默认管理器的指定 Agent logger（未初始化时静默 Nop）。
func Agent(agentID string) *zap.SugaredLogger {
	return Default().Agent(agentID)
}

// RecoveryWriter 返回动态绑定到当前默认管理器的 Gin recovery io.Writer（未初始化时丢弃，不污染 stderr）。
func RecoveryWriter() io.Writer {
	return dynamicRecoveryWriter{}
}

type dynamicRecoveryWriter struct{}

func (dynamicRecoveryWriter) Write(p []byte) (int, error) {
	m := Default()
	if m == nil {
		return len(p), nil
	}
	return m.RecoveryWriter().Write(p)
}

type lineLogWriter struct {
	logFn func(string)
}

func (w *lineLogWriter) Write(p []byte) (int, error) {
	trimmed := strings.TrimSpace(string(bytes.TrimRight(p, "\r\n")))
	if trimmed != "" && w.logFn != nil {
		w.logFn(trimmed)
	}
	return len(p), nil
}
