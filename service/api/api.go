package api

import (
	"context"
	"strings"
	"time"
)

const (
	RecDelta   = "delta"
	RecMessage = "message"
	RecUser    = "user"
	RecSystem  = "system"
	RecWarn    = "warn"
	RecError   = "error"
	RecSummary = "summary"
	RecSlash   = "slash"
)

// SendMessageToolName 是网关提供给主 Agent 的渠道无关通用消息发送工具名。
const SendMessageToolName = "send_message"

const (
	EventRecord        = "record"
	EventDiscardDeltas = "discard_deltas"
	EventTodo          = "todo"
	EventNotice        = "notice"
	EventSteerConsumed = "steer_consumed"
	EventOutbound      = "outbound"
	EventTurnFinish    = "turn_finish"
	EventRoomState     = "room_state"
	EventCatalog       = "catalog"
	EventResync        = "resync"
)

const (
	NoticeNone            = "none"
	NoticeSuccess         = "success"
	NoticeWarning         = "warning"
	NoticeNewConversation = "new_conversation"
	NoticeCancelled       = "cancelled"
	NoticeCleared         = "cleared"
)

const (
	TodoPending    = "pending"
	TodoInProgress = "in_progress"
	TodoCompleted  = "completed"
)

// 共享结构化通知原因代码，供 boot / gateway / tui 统一引用。
const (
	NoticeCodeBusyNew    = "busy_new"
	NoticeCodeBusyGoal   = "busy_goal"
	NoticeCodeBusyClear  = "busy_clear"
	NoticeCodeBusyResume = "busy_resume"
	NoticeCodeBusyReload = "busy_reload"
	NoticeCodeBusyModel  = "busy_model"
	NoticeCodeBusyAgent  = "busy_agent"

	NoticeCodeModelSwitched     = "model_switched"
	NoticeCodeModelAdded        = "model_added"
	NoticeCodeModelUpdated      = "model_updated"
	NoticeCodeModelDeleted      = "model_deleted"
	NoticeCodeModelUnknown      = "model_unknown"
	NoticeCodeModelSwitchFailed = "model_switch_failed"
	NoticeCodeNoModelConfigured = "no_model_configured"

	NoticeCodeIMBound        = "im_bound"
	NoticeCodeIMUnbound      = "im_unbound"
	NoticeCodeIMAdded        = "im_added"
	NoticeCodeIMUpdated      = "im_updated"
	NoticeCodeIMDeleted      = "im_deleted"
	NoticeCodeIMRouteSaved   = "im_route_saved"
	NoticeCodeIMRouteDeleted = "im_route_deleted"
	NoticeCodeIMUnknown      = "im_unknown"
	NoticeCodeIMSaveFailed   = "im_save_failed"

	NoticeCodeQueueFull = "queue_full"

	NoticeCodeAgentUnknown      = "agent_unknown"
	NoticeCodeAgentSwitched     = "agent_switched"
	NoticeCodeAgentCreated      = "agent_created"
	NoticeCodeAgentCreateFailed = "agent_create_failed"
	NoticeCodeAgentDeleted      = "agent_deleted"
	NoticeCodeAgentReloaded     = "agent_reloaded"
	NoticeCodeAgentIgnored      = "agent_ignored"
	NoticeCodeAgentStartFailed  = "agent_start_failed"

	NoticeCodeConfigReloaded     = "config_reloaded"
	NoticeCodeConfigReloadFailed = "config_reload_failed"
	NoticeCodeReloadUsage        = "reload_usage"

	NoticeCodeGoalUsage      = "goal_usage"
	NoticeCodeGoalStarted    = "goal_started"
	NoticeCodeGoalFailed     = "goal_failed"
	NoticeCodeEngineNotReady = "engine_not_ready"

	NoticeCodeResumeEmpty    = "resume_empty"
	NoticeCodeResumeEmptyAll = "resume_empty_all"
	NoticeCodeResumeFailed   = "resume_failed"
	NoticeCodeResumed        = "resumed"

	NoticeCodeObsUnsupported = "obs_unsupported"
	NoticeCodeObsStartFailed = "obs_start_failed"
	NoticeCodeObsEnabled     = "obs_enabled"

	NoticeCodeSessionDBDirFailed   = "session_db_dir_failed"
	NoticeCodeSessionServiceFailed = "session_service_failed"

	NoticeCodeBootConfigFolderCreated = "boot_config_folder_created"
	NoticeCodeBootLogUnwritable       = "boot_log_unwritable"

	NoticeCodeCopied = "copied"
)

// 共享结构化通知参数键，供 gateway / adapter / tui 统一引用。
const (
	NoticeParamAgentID   = "agent_id"
	NoticeParamSessionID = "session_id"
)

// 共享模型配置表单字段键，供 gateway/ConfigStore 与 tui/modelPage 对齐。
const (
	ModelFieldPreset          = "preset"
	ModelFieldModel           = "model"
	ModelFieldBaseURL         = "baseurl"
	ModelFieldAPIKey          = "apikey"
	ModelFieldAPIType         = "apitype"
	ModelFieldContextWindow   = "contextwindow"
	ModelFieldReasoningEffort = "reasoning_effort"
	ModelFieldVision          = "vision"
	ModelFieldAuthHeader      = "auth_header"
)

// IM 平台标识与共享表单字段键，供 gateway/ConfigStore 与 tui/imPage 对齐。
const (
	IMPlatformQQ       = "qq"
	IMPlatformTelegram = "telegram"
	IMPlatformDingTalk = "dingtalk"
)

const (
	IMFieldName         = "name"
	IMFieldType         = "type"
	IMFieldEnabled      = "enabled"
	IMFieldAppID        = "app_id"
	IMFieldAppSecret    = "app_secret"
	IMFieldBotToken     = "bot_token"
	IMFieldProxy        = "proxy"
	IMFieldClientID     = "client_id"
	IMFieldClientSecret = "client_secret"
	IMFieldRobotCode    = "robot_code"
	IMFieldAllowUsers   = "allow_users"
)

// SessionKey 唯一标识客户端与网关之间共享的会话寻址三元组。
type SessionKey struct {
	AgentID   string `json:"agentId"`
	UserID    string `json:"userId"`
	SessionID string `json:"sessionId"`
}

// Valid 判断会话三元组是否已具备渲染与调度所需的主键。
func (k SessionKey) Valid() bool {
	return k.AgentID != "" && k.SessionID != ""
}

// Normalize 去除寻址三元组各字段的首尾空白字符。
func (k SessionKey) Normalize() SessionKey {
	k.AgentID = strings.TrimSpace(k.AgentID)
	k.UserID = strings.TrimSpace(k.UserID)
	k.SessionID = strings.TrimSpace(k.SessionID)
	return k
}

// RunState 描述暴露给 UI 的运行状态快照。
type RunState struct {
	Running bool `json:"running"`
}

// Notice 表示网关向客户端发布的运行期或本地交互通知。
type Notice struct {
	Kind   string            `json:"kind"`
	Code   string            `json:"code,omitempty"`
	Params map[string]string `json:"params,omitempty"`
	SetAt  time.Time         `json:"setAt"`
}

// StartupInfo 描述启动横幅展示的环境与会话摘要。
type StartupInfo struct {
	Model         string `json:"model"`
	ContextWindow int    `json:"contextWindow"`
	Endpoint      string `json:"endpoint"`
	CWD           string `json:"cwd"`
	Tools         int    `json:"tools"`
	Skills        int    `json:"skills"`
	MCP           int    `json:"mcp"`
	Agent         string `json:"agent"`
	Session       string `json:"session"`
}

// ResumeItem 描述会话恢复列表中的单个历史或运行中会话条目。
type ResumeItem struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	UpdatedAt string `json:"updatedAt"`
	Current   bool   `json:"current"`
	Running   bool   `json:"running,omitempty"`
	Workspace string `json:"workspace"`
}

// AgentSummary 描述客户端切换 Agent 所需的最小摘要。
type AgentSummary struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Model   string `json:"model"`
	Running bool   `json:"running,omitempty"`
}

// BootstrapState 描述网关就绪态、是否已配置可用模型与可选 Agent 列表。
type BootstrapState struct {
	Ready     bool           `json:"ready"`
	HasModels bool           `json:"hasModels"`
	Agents    []AgentSummary `json:"agents"`
}

// ModelPreset 描述 /model 选择浮层中的单个脱敏模型预设摘要。
type ModelPreset struct {
	Preset        string `json:"preset"`
	Model         string `json:"model"`
	APIType       string `json:"apiType"`
	ContextWindow int    `json:"contextWindow"`
	Vision        bool   `json:"vision"`
	Current       bool   `json:"current,omitempty"`
}

// IMFieldSpec 描述单个 IM 渠道配置表单字段的声明式元数据，供 TUI / CLI 向导按平台动态渲染。
type IMFieldSpec struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Placeholder string   `json:"placeholder,omitempty"`
	Prompt      string   `json:"prompt,omitempty"`
	Choices     []string `json:"choices,omitempty"`
	Default     string   `json:"default,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Secret      bool     `json:"secret,omitempty"`
	AppendPaste bool     `json:"appendPaste,omitempty"`
}

// IMTypeSpec 描述网关支持的单个 IM 渠道类型元数据。
type IMTypeSpec struct {
	Type               string        `json:"type"`
	DisplayName        string        `json:"displayName"`
	SenderIDLabel      string        `json:"senderIdLabel,omitempty"`
	SupportedChatTypes []string      `json:"supportedChatTypes,omitempty"`
	Fields             []IMFieldSpec `json:"fields,omitempty"`
}

// IMChannelSummary 描述 /im 选择浮层中的单个脱敏命名 IM 渠道摘要（不含密钥）。
type IMChannelSummary struct {
	Name            string `json:"name"`
	Type            string `json:"type"`
	Enabled         bool   `json:"enabled"`
	Account         string `json:"account,omitempty"`
	AllowUsersCount int    `json:"allowUsersCount,omitempty"`
	AllowAll        bool   `json:"allowAll,omitempty"`
	BoundAgent      string `json:"boundAgent,omitempty"`
	RouteCount      int    `json:"routeCount,omitempty"`
	Current         bool   `json:"current,omitempty"`
}

// IMRoute 描述单条入站路由规则（优先级：精确 peer > chat_type > channel 默认）。
type IMRoute struct {
	Channel  string `json:"channel"`
	ChatType string `json:"chatType,omitempty"`
	PeerID   string `json:"peerId,omitempty"`
	AgentID  string `json:"agentId"`
}

// SkillItem 表示斜杠命令或技能帮助列表中的单个条目。
type SkillItem struct {
	Cmd  string `json:"cmd"`
	Desc string `json:"desc"`
}

// TodoItem 表示待办清单中的单个任务项。
type TodoItem struct {
	Content    string `json:"content"`
	ActiveForm string `json:"activeForm"`
	Status     string `json:"status"`
}

// ToolFunction 描述工具调用的函数名与 JSON 字符串参数。
type ToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
}

// ToolCallSpec 描述模型消息中的单条工具调用声明。
type ToolCallSpec struct {
	ID       string       `json:"id,omitempty"`
	Function ToolFunction `json:"function,omitempty"`
}

// Message 描述会话记录中的单条对话或工具消息。
type Message struct {
	Role             string         `json:"role"`
	Content          string         `json:"content,omitempty"`
	ToolID           string         `json:"tool_id,omitempty"`
	ToolCalls        []ToolCallSpec `json:"tool_calls,omitempty"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
}

// Record 描述时间线上的单条展示记录。
type Record struct {
	Type string   `json:"type"`
	Msg  *Message `json:"msg,omitempty"`
	Text string   `json:"text,omitempty"`
	Cmd  string   `json:"cmd,omitempty"`
}

// AppendRecord 追加单条时间线记录，并在定稿 RecMessage 到达时压平末尾同角色的流式 RecDelta 碎片，
// 避免长对话或常驻 Daemon 中 RecDelta 无限堆积。若模型仅在流式 delta 中提供 ReasoningContent 而定稿为空，
// 压平前会自动合并补全到定稿消息（不原地修改调用方传入的指针）。
func AppendRecord(records []Record, rec Record) ([]Record, Record) {
	if rec.Type != RecMessage || rec.Msg == nil {
		return append(records, rec), rec
	}

	isTool := rec.Msg.Role == "tool"
	cut := len(records)
	for cut > 0 && records[cut-1].Type == RecDelta {
		deltaMsg := records[cut-1].Msg
		deltaIsTool := deltaMsg != nil && deltaMsg.Role == "tool"
		if deltaIsTool != isTool {
			break
		}
		cut--
	}

	if cut < len(records) {
		if !isTool && rec.Msg.ReasoningContent == "" {
			var reasoning strings.Builder
			for i := cut; i < len(records); i++ {
				if records[i].Msg != nil && records[i].Msg.ReasoningContent != "" {
					reasoning.WriteString(records[i].Msg.ReasoningContent)
				}
			}
			if reasoning.Len() > 0 {
				cloned := *rec.Msg
				cloned.ReasoningContent = reasoning.String()
				rec.Msg = &cloned
			}
		}
		clear(records[cut:])
		records = records[:cut]
	}

	return append(records, rec), rec
}

// DiscardTrailingDeltas 裁去时间线末尾全部未定稿的 RecDelta 碎片，返回更新后的切片与是否发生裁剪。
func DiscardTrailingDeltas(records []Record) ([]Record, bool) {
	trimmed := len(records)
	for trimmed > 0 && records[trimmed-1].Type == RecDelta {
		trimmed--
	}
	if trimmed == len(records) {
		return records, false
	}
	clear(records[trimmed:])
	return records[:trimmed], true
}

// OutboundMessage 描述 Agent 通过通用 send_message 工具发出的渠道无关出站载荷。
type OutboundMessage struct {
	Text      string `json:"text,omitempty"`
	FilePath  string `json:"filePath,omitempty"`
	MediaType string `json:"mediaType,omitempty"`
}

// OutboundResult 描述出站适配器处理 EventOutbound 后的回执。
type OutboundResult struct {
	Handled   bool   `json:"handled"`
	ChannelID string `json:"channelId,omitempty"`
	MessageID string `json:"messageId,omitempty"`
}

// OutboundHandler 定义渠道无关的出站投递能力契约（由 IM 等外部投递适配器实现并向 Gateway 注册）。
// CanDeliver 必须为纯内存、轻量、无 I/O 且不回调 Gateway 的只读判定，供推理前动态过滤 send_message 工具；
// Deliver 将 EventOutbound 投递至外部目标，未命中归属会话时返回 OutboundResult{Handled: false}, nil。
type OutboundHandler interface {
	CanDeliver(key SessionKey) bool
	Deliver(ctx context.Context, ev GatewayEvent) (OutboundResult, error)
}

// OutboundHandlerFunc 用函数字段构造 OutboundHandler，便于轻量适配器与单测使用。
type OutboundHandlerFunc struct {
	CanDeliverFunc func(key SessionKey) bool
	DeliverFunc    func(ctx context.Context, ev GatewayEvent) (OutboundResult, error)
}

func (f OutboundHandlerFunc) CanDeliver(key SessionKey) bool {
	if f.CanDeliverFunc == nil {
		return false
	}
	return f.CanDeliverFunc(key)
}

func (f OutboundHandlerFunc) Deliver(ctx context.Context, ev GatewayEvent) (OutboundResult, error) {
	if f.DeliverFunc == nil {
		return OutboundResult{}, nil
	}
	return f.DeliverFunc(ctx, ev)
}

// TurnFinish 描述单轮对话结束时的事件载荷。
type TurnFinish struct {
	Cancelled bool   `json:"cancelled,omitempty"`
	ErrText   string `json:"errText,omitempty"`
}

// RoomState 描述会话房间在事件流中广播的运行状态与排队快照。
type RoomState struct {
	Running  bool     `json:"running"`
	Queued   []string `json:"queued,omitempty"`
	Deferred int      `json:"deferred,omitempty"`
	Reset    bool     `json:"reset,omitempty"`
}

// SessionSnapshot 描述客户端首次水合或重连同步单个会话房间所需的完整只读快照。
type SessionSnapshot struct {
	Seq          uint64     `json:"seq"`
	Records      []Record   `json:"records,omitempty"`
	RunState     RunState   `json:"runState"`
	Notice       Notice     `json:"notice"`
	GlobalNotice Notice     `json:"globalNotice"`
	Todos        []TodoItem `json:"todos,omitempty"`
	Queued       []string   `json:"queued,omitempty"`
	Deferred     int        `json:"deferred,omitempty"`
}

// GatewayEvent 描述网关向所有订阅者（TUI SSE / IM Adapter 等）广播的标准事件。
type GatewayEvent struct {
	Seq        uint64           `json:"seq"`
	Type       string           `json:"type"`
	SessionKey SessionKey       `json:"sessionKey,omitempty"`
	RequestID  string           `json:"requestId,omitempty"`
	Record     *Record          `json:"record,omitempty"`
	Todos      []TodoItem       `json:"todos,omitempty"`
	Notice     *Notice          `json:"notice,omitempty"`
	Outbound   *OutboundMessage `json:"outbound,omitempty"`
	TurnFinish *TurnFinish      `json:"turnFinish,omitempty"`
	RoomState  *RoomState       `json:"roomState,omitempty"`
}

// RoomWorkerEvent 描述待注入主会话的异步 Worker 终态事件摘要。
type RoomWorkerEvent struct {
	RunID     string `json:"runId"`
	AgentName string `json:"agentName,omitempty"`
	Status    string `json:"status"`
	Elapsed   string `json:"elapsed,omitempty"`
	Error     string `json:"error,omitempty"`
}

// TurnSource* 标识当前主 Agent 执行轮次的触发来源。
const (
	TurnSourceUser     = "user"
	TurnSourceWorker   = "worker"
	TurnSourceSchedule = "schedule"
	TurnSourceMixed    = "mixed"
)

// TurnPhase* 标识当前会话房间的主 Agent 运行阶段。
const (
	TurnPhaseIdle         = "idle"
	TurnPhaseSessionOp    = "session_op"
	TurnPhaseWaitingModel = "waiting_model"
	TurnPhaseThinking     = "thinking"
	TurnPhaseResponding   = "responding"
	TurnPhaseToolRunning  = "tool_running"
	TurnPhaseRetrying     = "retrying"
	TurnPhaseCancelling   = "cancelling"
)

// RoomRunningWorker 描述当前仍在后台执行的 Worker 任务摘要。
type RoomRunningWorker struct {
	RunID     string `json:"runId"`
	AgentName string `json:"agentName,omitempty"`
	Status    string `json:"status"`
	Elapsed   string `json:"elapsed,omitempty"`
	Task      string `json:"task,omitempty"`
}

// RoomTodoProgress 描述当前会话待办清单的紧凑进度摘要。
type RoomTodoProgress struct {
	Total      int    `json:"total"`
	Completed  int    `json:"completed"`
	InProgress string `json:"inProgress,omitempty"`
}

// RoomBufferStatus 描述单个会话房间的运行态、在途 Worker 及三类缓冲区实时快照，供 /status 状态图展示。
type RoomBufferStatus struct {
	SessionKey     SessionKey          `json:"sessionKey"`
	Running        bool                `json:"running"`
	ActiveReqID    string              `json:"activeReqId,omitempty"`
	ActiveSource   string              `json:"activeSource,omitempty"`
	ActiveTask     string              `json:"activeTask,omitempty"`
	ActiveElapsed  string              `json:"activeElapsed,omitempty"`
	ActivePhase    string              `json:"activePhase,omitempty"`
	ActiveTools    []string            `json:"activeTools,omitempty"`
	ActiveGoal     string              `json:"activeGoal,omitempty"`
	TodoProgress   *RoomTodoProgress   `json:"todoProgress,omitempty"`
	SessionOp      bool                `json:"sessionOp,omitempty"`
	Queued         []string            `json:"queued,omitempty"`
	QueuedMax      int                 `json:"queuedMax"`
	QueuedPaused   bool                `json:"queuedPaused,omitempty"`
	InflightSteer  []string            `json:"inflightSteer,omitempty"`
	RunningWorkers []RoomRunningWorker `json:"runningWorkers,omitempty"`
	WorkerEvents   []RoomWorkerEvent   `json:"workerEvents,omitempty"`
	WorkerMax      int                 `json:"workerMax"`
	InflightWorker []RoomWorkerEvent   `json:"inflightWorker,omitempty"`
	Deferred       []string            `json:"deferred,omitempty"`
	DeferredMax    int                 `json:"deferredMax"`
}

// GatewayClient 定义核心多 Agent 网关暴露给客户端的状态查询与会话/模型/Agent 操作契约。
type GatewayClient interface {
	Bootstrap() BootstrapState
	Records(key SessionKey) []Record
	RunState(key SessionKey) RunState
	Notice(key SessionKey) Notice
	StartupInfo(agentID, sessionID string) (StartupInfo, bool)
	Todo(key SessionKey) []TodoItem
	Queued(key SessionKey) []string
	DeferredCount(key SessionKey) int
	RoomStatus(key SessionKey) RoomBufferStatus
	SkillItems(agentID string) []SkillItem
	SubmitInput(key SessionKey, line string) bool
	PopLastQueued(key SessionKey) (string, bool)
	DrainQueued(key SessionKey) []string
	InterruptAndDrainQueued(key SessionKey) ([]string, bool)
	NewSession(key SessionKey) bool
	ClearRecords(key SessionKey) bool
	ListResumeItems(key SessionKey, allWorkspaces bool) []ResumeItem
	CheckoutSession(key SessionKey) error
	StartGoal(key SessionKey, objective string) error
	Models(agentID string) []ModelPreset
	ModelPresetFields(preset string) (map[string]string, bool)
	SwitchModel(agentID, preset string) error
	SaveModelPreset(agentID, preset string, fields map[string]string, isNew bool) error
	DeleteModelPreset(preset string) error
	Reload(agentID string) error
	CreateAgent(name string) (string, error)
	DeleteAgent(agentID string) error
}

// IMConfigClient 定义外围 IM 适配器存储（adapters/im/im.db）的渠道与路由查询及增删改绑契约。
type IMConfigClient interface {
	IMTypes() []IMTypeSpec
	IMChannels(agentID string) []IMChannelSummary
	IMChannelFields(name string) (map[string]string, bool)
	BindIMChannel(agentID, name string) error
	UnbindIMChannel(agentID string) error
	SaveIMChannel(agentID, name string, fields map[string]string, isNew bool) error
	DeleteIMChannel(name string) error
	IMRoutes() []IMRoute
	SaveIMRoute(route IMRoute) error
	DeleteIMRoute(channel, chatType, peerID string) error
}

// Client 定义 UI 客户端消费网关与外围适配器管理能力的完整纯 Go 契约。
type Client interface {
	GatewayClient
	IMConfigClient
}
