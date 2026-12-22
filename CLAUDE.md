# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Build Commands

```bash
# Run directly（入口在 cmd/，根目录没有 main.go）
go run ./cmd

# Build script（在根目录运行，输出到 release/HyperBot 或 release/HyperBot.exe）
./build.sh            # Linux
.\build.ps1           # Windows (PowerShell)

# Build manually
# 注意：go build ./cmd 会因输出名与 cmd/ 目录冲突失败，必须用 -o
go build -ldflags "-s -w" -buildvcs=false -o HyperBot ./cmd
```

**CGO required** — `service/engine/memory/sqlite` depends on `mattn/go-sqlite3`. Cross-compilation needs C cross-compilers per target; for now, build natively on each platform.

```bash
# Tidy dependencies after adding/removing imports
go mod tidy
```

## Architecture Overview

HyperBot is a TUI AI agent chatbot built on [trpc-agent-go](https://github.com/trpc-group/trpc-agent-go), supporting OpenAI-compatible APIs and Anthropic Claude models with MCP tool protocol integration.

### Layer Structure

```
cmd/main.go → boot.BootInit() / boot.BootServe() / boot.Boot() → service/adapter + service/daemon + service/gateway + service/engine + service/tui (+ service/api, service/logx, service/contract)
    ├── boot/                (进程级启动编排: env.go ResolveHomeDir (~/.hyperbot + HYPERBOT_HOME 覆盖) 与 PrepareProcessEnvForMode(Daemon/TUI 隔离目录与轮转日志路由) + StartObservability; init.go `HyperBot init`/`onboard` 交互式 CLI 初始化向导（模型预设 + 自动 main Agent + 可选 IM 渠道 + serve.json）; serve.go 启动常驻 Daemon (ConfigStore + Gateway + daemon.Server HTTP/SSE + state/daemon.json + 可选 IM Adapter via adapter_port.go); boot.go 严格纯客户端模式探活 state/daemon.json 并用 daemon.RemoteClient、tui.json (userid/last_agent) 与独立 logs/tui.log 启动 TUI)
    │
    ├── service/api/         (跨界共享契约层: api.go 定义零外部依赖的类型化 DTO、api.Client 接口、BootstrapState{Ready, HasModels, Agents}、GatewayEvent/SessionSnapshot/OutboundMessage 与 Rec*/Event*/Notice* 常量)
    │
    ├── service/logx/        (零业务依赖的轮转日志与路由层: rotate.go 并发安全/Windows 兼容按大小轮转 RotatingWriter (10MB×5); context.go WithAgentID/AgentIDFromContext/SanitizeAgentLogName; manager.go 按进程模式与模块拆分 logs/daemon.log、logs/adapter.log、logs/agents/<id>.log、logs/tui.log)
    │
    ├── service/contract/    (跨层契约测试: arch_test.go 锁定全层单向 DAG 导入边界含 service/logx 与 Engine/API NoticeCode 对齐; mappers_test.go 校验 TUI toolmappers 与真实工具 schema)
    │
    ├── service/engine/      (纯配置注入的多实例执行内核: 零配置文件 I/O、零配置校验、零 UI 依赖，经 4 方法 EngineSink 回调向消费方发射带 EventScope 的事件与快照；存储主键用稳定 AgentID，AgentName 仅展示)
    │   ├── engineCore.go    (Engine/runtimeState 定义与门面、New/WithHostTools/Start/UpdateModel/StartGoal/Shutdown、prepareSessionCall、runtimeInfo；基础设施在 Start 一次性装配)
    │   ├── assemble.go      (initWithConfig 装配: SQLite session/memory、builtinToolsets/workerToolsets、newRunner 双具名 agent 工厂、loadMCPFromConfig 与 loadSkills)
    │   ├── members.go       (主 agent 与 Worker 的共享装配路径: agentRole/buildAgent/initMainAgentWith/initWorkerWith/newTokenCounter；hostTools 只挂主 agent)
    │   ├── engineRun.go     (Engine 多用户/多会话单轮驱动: RunTurn(ctx, TurnRequest)/Cancel(requestID)/agentRunOnce 事件流消费、steer 确认与 activeRun 可中断退避重试)
    │   ├── steer.go         (steerPullPlugin: 通过 plugin.Registry.AfterToolMessages 在工具批次边界拉取合并排队用户输入并调 runner.EnqueueUserMessage)
    │   ├── view.go          (view_image steer 队列投递计数、trimViewImages 请求裁剪、ViewMarkerPrefix/IsViewMarker 与 viewSteerAfterTool)
    │   ├── sink.go          (EngineSink 4 方法接口 + 可选 SteerSink 扩展接口 + EventScope{UserID, SessionID, RequestID} + 原子 sinkHolder + Record/Notice/RuntimeInfo/TurnRequest/TurnOutcome/SessionMeta(含 Workspace)/SessionSnapshot + ErrEngineNotReady/ErrSessionNotFound)
    │   ├── sessionmeta.go   (hyperbot:workspace 与 hyperbot:worker="1" 会话标签: wrapWorkspaceSessionService 直接嵌入 *sqlitesession.Service / *inmemory.SessionService 指针以自动透传全部扩展方法并在 CreateSession 时原子注入 workspace 供 /resume 过滤，Worker 标 worker 在 ListSessions 时剔除)
    │   ├── engineState.go   (activeRun 与 runRegistry（按 requestID 追踪并发在途轮次，不含 UI 投影态）)
    │   ├── callbacks.go     (全部框架回调与 taskrun 守卫钩子的统一注册点: mainCallbacksWith / mainModelCallbacksWith / workerCallbacksWith + todoSnapshotAfterTool + scopeFromInv/appendFlightStatus/beforeTaskRunWait/afterTaskRunGuard)
    │   ├── maxtokens.go     (TokenClampConfig / clampMaxTokens 动态 max_tokens 钳制与图片 token 估算)
    │   ├── status.go        (状态栏注入逻辑: TIMENOW/CWD(workspace)/MEMORY/[TODO] prompt 注入与双路记忆召回)
    │   ├── config/          (纯运行时注入 DTO: config.go 含 Config+Clone 与 Observability, model.go, mcp.go，不含文件读写/校验)
    │   ├── memory/          (sqlite.go SQLite 记忆服务工厂)
    │   ├── models/          (openai.go/anthropic.go/factory.go 统一模型适配工厂，DeepSeek 变体自动检测，通用 auth_header 注入与环境变量隔离)
    │   ├── observability/   (observability.go ObserverService 接口 + langfuse.go Langfuse trace 启停/收尾)
    │   ├── prompt/          (runtime_protocol.md + environment.md + workerprompt.md embedFS；人设由 Gateway 注入并前置)
    │   ├── skills.go        (纯内存 NewEmbedSkillRepo + compositeSkillRepo；具体内置技能由上层经 WithBuiltinSkills 注入)
    │   ├── session/         (service.go 共享摘要参数构造 SQLite/Memory 会话服务; summarizer.go; prompt/ 摘要模板)
    │   └── tools/
    │       ├── modeltext/   (modeltext.go 内联输出 64KB 预算、OverheadReserve、TrimPartialRune/TrimPartialRuneNonEmpty 与 ShrinkToBudget)
    │       ├── functions/   (package functions: file.go CRUD, read.go 行/字节分页, grep.go 正则窗口匹配, filesystem.go, view.go, imagecompress.go, workdir.go, todo.go)
    │       └── toolsets/    (mcp.go SSE/streamable_http/stdin MCP; localexec/ 绑定 workDir/outputDir 的命令执行 5 工具，deliver*/落盘 GC 在 tooloutput.go)
    │
    ├── service/gateway/     (纯 I/O 多 Agent 会话调度内核: 依赖 service/api 与 service/engine，零 IM/渠道/Daemon/TUI 依赖)
    │   ├── engine.go        (消费方定义的 Engine 最小接口、EngineOptions{HostTools, BuiltinSkills, ToolFilter} 与 EngineFactory；默认工厂透传三者)
    │   ├── agents.go        (目录式 Agent 包约定扫描 scanAgentsDir、hasAnyAgentManifest、ID/清单规范化与校验、忽略告警组装 agentIgnoredNotice 与 writePersonaSeed)
    │   ├── config.go        (GatewayConfig 宿主配置（模型预设 pool/observability，无 default_agent）、DefaultGatewayConfig/EmptyGatewayConfig、HasValidModels/firstValidModelPreset 与 Validate/ResolveAgentConfig)
    │   ├── store.go         (ConfigStore：Bootstrap 空白就绪加载 + 无任何 agent.json 时自动落盘默认 main Agent / 显式 Reload / UpsertModelPreset / SaveIMChannel / CreateAgent / PatchAgent / saveModelPreset)
    │   ├── modelfields.go   (config.Model 与 map[string]string 表单字段编解码 ModelPresetFields)
    │   ├── persona.go       (SOUL.md/AGENTS.md/USER.md/WORKER.md 分层拼装 + 未初始化 Agent 引导信号 + 16000/32000 rune 预算 + 全主 Agent 宿主语境 hostContext（含私有技能默认约束）)
    │   ├── skills.go + builtinskills/ (embed hostBuiltinSkills，对所有主 Agent 注入精简版 hyperbot-guide)
    │   ├── hosttools.go     (hostToolset 封装 5 个宿主工具: gateway_list_agents/gateway_add_agent/mcp_*; 绝不改写 gateway.json)
    │   ├── eventbus.go      (统一网关事件总线: 序列号递增的 EventRecord/EventTodo/EventNotice/EventRoomState/EventTurnFinish/EventCatalog/EventResync 广播，按 userID 入队前过滤与缓冲溢出显式 EventResync，及渠道无关 OutboundHandler{CanDeliver, Deliver} 路由)
    │   ├── outbound.go      (渠道无关通用消息工具 send_message：按会话 CanDeliver 经 ToolFilter 动态显隐，通过 eventBus 广播 EventOutbound 交由外围适配器认领)
    │   ├── room.go          (sessionRoom 按 api.SessionKey{AgentID, UserID, SessionID} 隔离的内存热缓存房间：records 定稿压平 RecDelta、notice(noticeSlot)、todo 快照、lastActive 与互斥)
    │   ├── hub.go           (eventHub：按 agentID 适配 EngineSink 并按 api.SessionKey 路由事件到房间与 eventBus)
    │   ├── gateway.go       (Gateway 生命周期管理 Init/Close、ensureAgent 惰性启动、空闲 sessionRoom 定时回收、SubscribeEvents/SubscribeStream/RegisterOutboundHandler/CanDeliver 与 SessionSnapshot)
    │   ├── reload.go        (Reload 与 loadAgents 目录登记及直连驱逐回收)
    │   ├── models.go        (SwitchModel/SaveModelPreset/CreateAgent 与模型预设更新逻辑)
    │   ├── session.go       (无焦点态会话分发：Submit/InterruptAndDrainQueued/NewSession/ClearRecords/CheckoutSession(运行中房间只读附着)/ListSessionsFor/StartGoal)
    │   ├── client.go        (实现 api.Client 的类型化读模型投影、ListResumeItems 融合活跃运行中房间与 api.SessionKey 规范化)
    │   └── *_test.go        (目录约定/配置/人设/宿主工具/eventbus/outbound/多 Agent/并发/集成单测)
    │
    ├── service/adapter/     (外围平权适配器契约与实现层: 零 gateway/engine/daemon/tui 依赖)
    │   ├── adapter.go       (Adapter/Port/RunAll 统一抽象：只通过 api.SessionKey 与 GatewayEvent/OutboundHandler 交互)
    │   └── im/              (IM Bridge 适配器: manager.go 实现 OutboundHandler{CanDeliver, Deliver} 并订阅事件流; bindings.go 持久化 reply_bindings.json（刻意不存 ReplyToMsgID）; refs.go 附件流式下载与引用缓存)
    │
    ├── service/daemon/      (本机 HTTP REST + SSE 控制面与纯客户端代理层: 零 gateway/engine/adapter/tui 依赖)
    │   ├── state.go         (serve.json 固定监听地址/令牌 0600 持久化与 ${ENV} 解析、daemon.json 运行态读写与 PID+token 校验清理、LocalConnectAddr 通配监听转回环、NewDirectHTTPClient 禁用代理直连与 ProbeHealth)
    │   ├── server.go        (基于 Gin 的 Bearer 鉴权 HTTP REST + `/v1/events?userId=` 4096 缓冲与防反代缓冲 SSE 推送服务)
    │   └── client.go        (RemoteClient 实现 api.Client：本地房间镜像缓存（定稿压平 RecDelta）+ 后台按 userID 过滤 SSE、45s 心跳看门狗与断线/EventResync 重水合)
    │
    ├── service/tui/         (bubbletea v2 界面，零 trpc-agent-go 依赖，通过 service/api.Client 与 service/gateway 交互；自己持有 (agentID,userID,sessionID) 三元组)
    │   ├── config.go        (tui.json 客户端配置读写 LoadOrCreateConfig / SaveConfig：持久化客户端 userid 与 last_agent)
    │   ├── tui.go           (主 model：TUI 结构体（含 modals 优先级切片）+ Option/WithUserID/WithLastAgent/WithOnAgentChange + NewTui/Init/Update/View/Run)
    │   ├── target.go        (sessionTarget 三元组: atomic.Pointer 快照供 pull 链读、事件循环写；selectInitialAgentFrom (last_agent -> main -> first) 与按 agentID 记会话游标)
    │   ├── model.go         (TUI 内部 Elm 消息类型: frameMsg/modelSavedMsg/agentCreatedMsg/reloadDoneMsg/pullSkipMsg 等；跨界 DTO 位于 service/api)
    │   ├── engine.go        (通知仲裁与异步 Cmd 工厂：localNotice 仲裁、fetchSkillItems、newConversation、syncBootstrapMeta 与异步 *Cmd 封装)
    │   ├── pull.go          (拉取订阅：pullInterval/composeInterval、pullState（含本帧目标快照）、pullCmd/pullOnce，无模型弹一次 `/model` 表单，有 Agent 按 last_agent→main→first 直进对话)
    │   ├── frame.go         (帧落地：applyFrame/openInitialModelSetup/applyViewText/componentWidth)
    │   ├── handler.go       (keyMsgHandler 经 activeModal 分发、mainKeyHandler enter 提交（无模型时保草稿重开 `/model`）/esc 中断、updateMainInput)
    │   ├── component.go     (NewPrettyTextArea/NewPrettyViewport、recalcComponentSize、draw 拼版与基于 t.modals 的浮层 Compositor)
    │   ├── modal.go         (modalOverlay 接口、activeModal、modalTextBounds、scrollList、renderSelectableRow、busyModalKey 及共享表单输入/居中/粘贴辅助)
    │   ├── render.go        (composeView 记录重放状态机、boundaryViews 边界记录分发表 + slashView/warnView/errView/summaryView、toolBuf、userBlock/renderBody/renderThinking)
    │   ├── notice.go        (renderNotice/noticeText 与底部常驻操作提示 composeHintForWidth)
    │   ├── markdown.go      (glamourRenderers 宽度缓存、renderMarkdownMain 与 crush 风格 markdownStyle)
    │   ├── toolmappers.go + toolview.go + toolview_code.go + toolview_diff.go (工具参数摘要与展开视图分发表、代码高亮与 unified diff 渲染)
    │   ├── slash.go         (内置斜杠命令注册表 slashRegistry + dispatchSlash：/new /clear /resume [all] /agent [id] /goal /model [preset] /reload [all] /exit)
    │   ├── slashpopup.go    (斜杠命令补全浮层：候选过滤/选择/渲染，实现 modalOverlay 并嵌入 scrollList)
    │   ├── resumelist.go    (/resume 会话恢复列表浮层: 支持 Tab 在 [this workspace] 与 [all workspaces] 间切换，实现 modalOverlay 并嵌入 scrollList)
    │   ├── agentcreate.go   (运行期 Agent 命名创建浮层：由 `/agent` 末尾 `+ Add agent` 打开，Esc 返回选择器，实现 modalOverlay)
    │   ├── agentlist.go     (运行期 `/agent` 列对齐选择与末尾 `+ Add agent` 浮层：实现 modalOverlay 并嵌入 scrollList，保留 visibleAtomic 供 pull 无锁轮询)
    │   ├── modellist.go     (/model 模型选择器浮层：84×16 列对齐展示 Preset/Model/API Type/Context/vision，实现 modalOverlay 并嵌入 scrollList)
    │   ├── configpage.go    (模型配置表单页：84×26 分组布局，全部可 Esc 取消；首次无模型引导与 `/model` 新增 8 项 / 编辑 7 项浮层共用，实现 modalOverlay)
    │   ├── collapse.go      (思考/工具块折叠、块行号索引、点击命中与 hasVisibleModal)
    │   ├── todo.go          (TodoBar 渲染：只渲染 api.Client.Todo() 返回的快照，进度头/删除线/图标；不解析 records)
    │   ├── styles.go        (Charmtone/Chroma 共享 Hex 调色板、tabSpaces 与消息样式：userBar/msgIndent/thinkingQuote/errorTag/toolHeader/wrapStatusText/wrapUserText+colorLines)
    │   ├── banner.go        (启动横幅：双栏/紧凑拼版、lipgloss/ansi 宽度度量)
    │   ├── bottom.go        (底部单行栏与 hintSpinnerW：左 spinner + 右对齐 notice · 当前 Agent 绿色高亮名，notice 的唯一持有者)
    │   ├── spinner.go       (圆点滑窗 spinner: 8 实心点沿 12 格轨道循环 + 输入框边框紫渐变色相往返)
    │   └── *_test.go        (渲染/按键/pull/collapse/todo/toolview 等单测，fakeView/fakeEngine 桩)
    │
    └── utils/               (pretty 包已删除——文本样式全部收进 service/tui/styles.go)
```

### Key Design Patterns

**UI Layout**（bubbletea v2 + lipgloss，无 tview）：整屏 = `viewport`(消息区，占剩余高度) + TodoBar(0 到 N 行动态渲染文本，无清单时不占行) + `textarea`(圆角边框色 62、动态高度 1→5 + `MaxContentHeight=100000`) + `bottom`(单行：左 spinner + 右对齐 notice · 当前 Agent 绿色高亮名，notice 由 bottom 唯一持有)，两侧各 2 列 padding；帮助浮层用 lipgloss `Compositor` 居中叠加(z=1)。**消息渲染对齐 crush**（charmtone 调色板）：用户消息 = primary(#6B50FF) 左竖线 + 纯文本原样(#DDD8FF)；助手块统一左缩进 2、无前缀符号；**思考块与工具块默认折叠**（`collapse.go`）——思考块 = `▸ Thinking · N chars`，工具行 = `▸ 工具名 参数摘要`（▸ 点击提示、工具名 info 蓝 / 参数 muted；不做 ✓/✗ 状态判定——框架无结构化错误位，文本启发式只会误报），点击头部展开全文（▾），块 ID 由记录序号稳定生成；展开态思考正文 = 弱化左竖线引用盒；错误 = ` ERROR ` 红底徽章 + 弱化正文；不设最大列宽封顶（除两侧各 2 列 padding 外全宽铺开，对齐 pi / OpenCode stretch 布局）；块间空行分隔。渲染线程模型：**pull 链（tea.Tick 订阅）**——`pullCmd` 到点后在 cmd 的 goroutine 上拉引擎状态、做重活（全量重组 + glamour），产出 **frameMsg**（Elm 消息通道，不用 program.Send），`applyFrame` 处理完返回下一个 `pullCmd` 续链（与 spinner 的 Tick 续链同构）。帧**不做去重**：重复帧的脏活框架做（renderer flush 的 viewEquals 整帧短路 + cell 级双缓冲 diff）；`applyFrame` 的逐字段比较是真正的防线——view/todo/notice 未变时不触碰 viewport、不做布局重算。事件循环只收轻量帧与终端事件——按键永不被渲染阻塞；v2 里 Update 与 View 在 eventLoop 上串行执行，model 字段单写者即安全。按键：enter 提交（`SubmitInput` 失败保留输入）、shift+enter/alt+enter/ctrl+j 换行（textarea 的 InsertNewline 必须显式改绑，默认绑裸 enter）、esc 关浮层→运行中中断、输入 `/` 打开命令补全浮层（由输入文本过滤）、ctrl+c 退出。启动错误直接返回 `main()` 打印到 stderr 后 `os.Exit(1)`；`/model` 表单保存失败直接在表单折行展示、可修正重试；`/exit` 返回 `tea.Quit` 并经 `boot.Boot()` `defer` 停机。

高度分配（`recalcComponentSize`）：可用上限 `maxHeight` = 总高 - `ta.View()` 高(含边框,动态 1→5 行) - bottom 1 行 - todo 行数(`lipgloss.Height`)，最小 1；`viewport` 实际高 = `min(maxHeight, max(1, t.vp.TotalLineCount()+1))`——未满一屏时输入框紧跟内容往下长（消掉首屏中间大空白），满屏后自动锁定在 `maxHeight` 吸底滚动；无清单时 todo 不占行（`draw` 里空串不进 JoinVertical）。

**Startup Flow**: 严格 C/S 双进程模式（单二进制按参数分工），默认根目录 `~/.hyperbot/`（支持 `HYPERBOT_HOME` 覆盖，日志级别支持 `HYPERBOT_LOG_LEVEL` 覆盖）：
- **`HyperBot init`（别名 `onboard`）→ `boot.BootInit()`**：交互式 CLI 初始化向导（面向首次安装与无头服务器）。校验已有 `gateway.json`（损坏直接拒绝绝不覆盖）→ 交互填写模型预设并调用 `ConfigStore.UpsertModelPreset`（原子落盘 `gateway.json` 并在无任何 `agent.json` 时自动生成 `agents/main/agent.json`）→ 可选交互配置 QQ/Telegram IM 渠道并绑定 `main` Agent → 预生成 `0600` `serve.json`。
- **`HyperBot serve [--addr <host:port>] [--token <token>]` → `boot.BootServe()`**：启动唯一常驻 Daemon。依次初始化 `PrepareProcessEnvForMode(logx.ModeDaemon)`（创建 `skills/`、`state/`、`cache/`、`logs/` 并重定向框架/MCP/stdlog 日志，且通过 `trpc-agent-go/log.*Context` 钩子按 `agentID` 自动分流至 `logs/agents/<id>.log`）→ 检查是否已有健康 `state/daemon.json` 防重复启动 → 读取或首次自动生成 `0600` 持久化 `<HYPERBOT_HOME>/serve.json`（默认固定 `127.0.0.1:18789` 与随机 64 位 token，支持 `${ENV}` 引用与 CLI `--addr`/`--token` 临时覆盖）→ `ConfigStore` + `Gateway`（直接以 `Ready=true` 启动；缺失 `gateway.json` 时以空模型池 `HasModels=false` 就绪；存在可用模型且 `agents/` 下无任何 `agent.json` 时自动落盘默认 `agents/main/agent.json`，同时绝不覆盖已损坏的用户 `agent.json`）→ 存在启用并绑定的渠道时挂载 `im.Manager` Adapter（经 `gatewayAdapterPort` 适配 `adapter.Port`，回复路由持久化到 `state/im-reply-bindings.json`，附件缓存到 `cache/im-inbox/`，日志写入 `logs/adapter.log`）→ 启动 `daemon.Server`（本机 HTTP REST + `/v1/events` SSE + Bearer Token + Gin 访问/panic recovery 接入 `logs/daemon.log`）并将本机可拨号地址（`0.0.0.0`/`::` 自动转为 `127.0.0.1`/`::1`，服务本身照常按原地址对外监听）`0600` 原子写入 `<HYPERBOT_HOME>/state/daemon.json` → `adapter.RunAll(...)` 常驻运行；收到中断信号按 LIFO 顺序依次按 `PID+Token` 清理 `state/daemon.json`、`gw.Close()`、`ob.Stop()`、`env.Close()`。
- **`HyperBot`（无参数）→ `boot.Boot()`**：严格纯 TUI 客户端。先解析 `ResolveHomeDir()` 探测 `<HYPERBOT_HOME>/state/daemon.json` 并 `/v1/healthz` 探活（未启动或不可达直接报错提示先运行 `HyperBot serve`，绝不隐式回退内嵌网关）→ `PrepareProcessEnvForMode(logx.ModeTUI)` 仅打开独立 `logs/tui.log`（绝不与 Daemon 抢写同一日志文件）并加载 `<HYPERBOT_HOME>/tui.json`（`userid` + `last_agent`）→ 创建 `daemon.RemoteClient` 启动后台 SSE 镜像同步 → 运行 `tui.NewTui(remote, tui.WithUserID(tuiCfg.UserID), tui.WithLastAgent(tuiCfg.LastAgent), tui.WithOnAgentChange(...)).Run()`；无模型时弹出一次可 `Esc` 取消的 `/model` 表单，有可用 Agent 时按 `last_agent → main → first` 直接进入对话（无 0-Agent 命名弹窗和启动期多 Agent 选择器）；支持多终端同时附着、随时关闭重连。
- 模型配置与热更新（统一由 `/model` 处理，无独立 `/v1/config` 端点）：
  - 切换预设（`SwitchModel`）：检查当前 Agent 空闲，原子写回 `agents/<id>/agent.json`，再经 `applyModelUpdateLocked` 对已启动的 `Engine` 调 `UpdateModel` 原地热换（不重建 Runner、不杀 MCP 子进程、不丢 `localexec` 作业）；
  - 新增/编辑预设（`SaveModelPreset`）：首次保存有效模型且无任何 `agent.json` 时自动落盘默认 `agents/main/agent.json` 并由 TUI 立即切入对话；运行期新增校验预设别名不重名并写入 `gateway.json` 且自动切换当前 Agent，编辑时校验引用该预设的全部 Agent 空闲、更新 `gateway.json`（保留 `auth_header` 等扩展字段）并对全部受影响已启动 Agent 原地热换；TUI 在 `/model` 运行中提前拦截为 `busy_model`，成功后递增 `bannerGen` 刷新横幅

**Agent Creation Flow**: `Engine.Start(ctx, cfg)` 的 `initWithConfig()` 一次性建立全部常驻基础设施（SQLite 会话/记忆库、工作区文件工具与独立 `localexec`、技能仓库、MCP toolset、以及经 `NewRunnerWithAgentFactory` 构造的 `Runner` + `taskrun.Manager`），最后调用 `applyModel(cfg.Model)` 构造主 `mainAgent` / `worker` 两个 `*llmagent.LLMAgent` 并写入原子指针。运行期 `/model` 切换或编辑预设时调用 `Engine.UpdateModel(m)` 复用同一个 `applyModel(m)` 在进程内纯内存热换 `LLMAgent` 与 `r.config.Model`（不重建 `Runner`、不杀已连上的 MCP 子进程、不断 SQLite / `localexec` / `taskrun`）；而涉及磁盘重扫或外部资源回收的变更（人设、技能、`mcp_*` 写盘后的 MCP、Agent 目录增删）统一由 Gateway 显式 `/reload` / `/reload all` 校验空闲后直接驱逐关闭旧 `Engine`，下次使用时重新惰性 `Start`。

**Agent Status Bar**: （**这里的 "Status Bar" 指注入 LLM prompt 的 `[STATUS]` 文本行，与 TUI 界面无关；TUI 顶部曾有的装饰性状态栏已移除，两者不要混淆。**）`service/engine/status.go`（注入逻辑）+ `service/engine/callbacks.go`（注册点 `(*runtimeState).mainCallbacksWith` / `workerCallbacksWith`）— appends a system status line (TIMENOW/CWD/MEMORY，CWD 取该 Engine 注入的 `Workspace`、空值回退 `os.Getwd()`) to the **tail** of every LLM request via `llmagent.WithModelCallbacks`, assembled in `members.go` (`buildAgent`), which is why it covers both APITypes. Constraints: ① append at tail, never prepend — the status changes every call, a head position breaks automatic prefix caching (measured: 95-99% hit at tail vs 0 at head); ② requires `openai.WithOptimizeForCache(false)` in `service/engine/models/openai.go` — otherwise the framework reorders trailing system messages to the front, defeating the cache; ③ `{{DATE}}`/`{{CWD}}` were removed from `runtime_protocol.md`/提示词模板 since the status bar overlaps them. The status never enters session/history, so summaries and compaction are unaffected. **Todo injection**: the same callback also appends `functions.TodoStatusBar(ctx)` — it fetches the invocation via `agent.InvocationFromContext(ctx)` (BeforeModel ctx carries it, `llmflow.go` `withInvocationContextIfMissing`), reads the checklist with the framework's public `todo.GetTodos(inv.Session, inv.Branch)` (same key `temp:todos[:branch]` as todo_write), and renders a vertical summary with every element on its own line: a `[TODO]` header line, one `◐ in-progress` line, one `☐ pending` line per item, and a trailing `(N more · N done)` count line; pending capped at 8 items. **UI TodoBar reads the gateway snapshot**: `Gateway.Todo(key)` 只读目标 `sessionRoom` 里的内存快照，不访问会话库。快照由 `callbacks.go` 的 `todoSnapshotAfterTool` 在 `todo_write` 成功后通过 `EngineSink.OnTodoSnapshot` 推送给 Gateway——它经 `agent.InvocationFromContext(ctx)` 取 invocation，再按 `inv.Branch`（根 invocation 为 agentID）调用 `todo.GetTodos(inv.Session, inv.Branch)` 读同一份 `temp:todos[:branch]` 状态。若在 TUI 侧用空 branch 或每帧查 SQLite 就会读不到（旧实现 TodoBar 恒空的根因，pull 链 ~30ms 一帧还会被流式 delta 不断失效缓存）。全部完成后先显示完成态，用户提交下一条输入时由 Gateway 的 `sessionRoom.requestTodoDismissLocked` 记录快照隐藏，下一次 `OnTodoSnapshot` 重新可见；隐藏只影响展示，session 不被修改。`service/tui/todo.go` only renders that snapshot (left-bordered `Tasks` header + `✓`/`◉`/`○` lines) — TUI no longer re-parses `records`. Empty when no checklist → nothing appended to the prompt. Checklist changes only affect the tail message, so prefix caching stays intact; takes effect on the very next LLM hop after todo_write runs, and survives compaction (which only trims history, not session state). **Memory injection (`[MEMORY]`)**: `status.go` 每次 BeforeModel 独立执行双路召回，不保存轮内状态：`[USER]` 使用当前轮完整用户输入，`[REASONING]` 收集当前轮所有 assistant 的 `ReasoningContent`，恢复时间序后取尾部最多五个完整句子（UAX #29 分句）；无 reasoning 时不查第二路，也不用 content 兜底，采样不跨当前 user 边界。两路各取前 5 条（阈值 0.03），按 ID 去重且用户路优先，总注入最多 10 条。每条以候选语气展示，百分比在各自渠道内归一化、跨渠道不比较；单条正文完整注入，不做长度截断。成功零命中显示 `0 hits`，检索失败静默降级并记录日志；日志包含两路 query、注入 ID 和原始分，块头不带机制版本。查询、分句、去重和渲染均有单测（`status_test.go`）。

**Adding Function Tools**: create function → wrap with `function.NewFunctionTool()` → register in `Get*Tools()` (e.g. `GetFileSystemTools`) → assembled in `members.go` (`initMainAgentWith`/`initWorkerWith` 的 `buildAgent`). Missing registration means the tool silently won't appear.

**Framework Built-in Tool (todo_write)**: 框架自带工具（`tool/todo`），封装在 `service/engine/tools/functions/todo.go`：任务清单写进 session state（`temp:todos[:branch]`，按 invocation branch 分键隔离），每次调用整份替换；由 `members.go` 的 `initMainAgentWith` 并入主 agent 的 `extraTools`（**不进 `builtinTools`**——Worker 不持有计划权，见 taskrun 拓扑）；使用说明由 `{{TODO_PROMPT}}` 占位符注入 `prompt/runtime_protocol.md`，内容取 `todo.DefaultToolPrompt`（随框架版本走，不硬编码）。渲染字段在 `service/tui/toolmappers.go` 注册，只显示 `message`（避免整份清单 JSON 刷屏）。**注意**：框架还有个 `await_user_reply`（`tool/awaitreply`）追问路由工具，**本项目未启用**——主 agent 与 Worker 分属不同 session，"子 agent 追问后直达"需要先把 Worker 事件回传主会话，届时再考虑。

**Turn Flow（提交即异步）**: `Gateway.SubmitInput(key, line)` → `Submit(key, line)`（`service/gateway/session.go`）是用户输入的唯一入口。**Gateway 无焦点态**：三元组由 TUI 持有并显式传入，网关只查 `agents map[string]*agentSlot` 与 `rooms map[SessionKey]*sessionRoom` 两张表：
- 空输入、停机中（`closing`）、运行中或会话变更（`sessionOp`）持有期间返回 false（TUI 保留输入框内容）；空闲时在目标 `sessionRoom` 锁内同步创建并保存 `turnCtx`/`turnCancel` 与 `activeReqID` → 写 `RecUser` 记录并触发 `requestTodoDismissLocked` → `go` 协程直接 `ensureAgent` 并调用 `eng.RunTurn(turnCtx, TurnRequest{UserID, SessionID, RequestID, Prompt})`（不再在 Submit 时自动扫盘或指纹重载）。不同 Agent、不同用户、不同会话之间支持完全并发运行
- `Gateway.Close()` 先置 `closing`、对所有 Engine `SetSink(nil)`、取消所有在途 turn 并 `Wait()`，随后逐个 `Shutdown()`
- `Engine.RunTurn()`（`engineRun.go`，`*Engine` 方法）按 `requestID` 登记在 `runRegistry`，直接循环 `agentRunOnce`（不再每轮 prepare 重建资产），失败按 `engineRun.go` 的可中断退避重试（3 次预算 + 3s 退避）重试，预算耗尽写一条 `RecError` 后结束本轮，全部事件与记录经 `EngineSink`（带 `EventScope{UserID, SessionID, RequestID}`）回调投递给 Gateway
- `runRegistry.finish(ar)` 在 `RunTurn` `defer` 中摘除本轮登记，`Submit` 协程与 `endSessionOp` 收尾清理状态
- `ESC` → TUI 调 `Gateway.Interrupt(key)` → `InterruptKey(key)` 取消该 room 的 `activeCancel` 并调当前活跃 `eng.Cancel(reqID)`；`runRegistry.cancel` 置位 `cancelRequested` 并取消内核侧 ctx，再调 `Runner.Cancel(ar.reqID)`；取消通知由 Gateway 或内核兜底消费（事件流可能被取消截断）
- `/exit` 由 TUI 返回 `tea.Quit`，随后 `boot.Boot()` 经 `defer` 依次执行 `gw.Close()`、`ob.Stop()` 与 `env.Close()`；`/new` 由 TUI 生成新会话 ID 后走 `Gateway.NewSession(key)`（建新 `sessionRoom` → 写 `/new` 记录 → 发通知），本地换键即完成切换

**Note**: `/flush` and automatic per-turn/file-stamp hot reloading no longer exist — `Engine` keeps all heavy infrastructure (SQLite, MCP toolsets, `localexec`, `Runner`, skills, prompts) immutable after `Start(ctx, cfg)` while allowing in-memory model-only hot-swaps via `Engine.UpdateModel` (replacing `mainAgent`/`worker` `*llmagent.LLMAgent` pointers and `config.Model` without restarting MCP or Runner). Structural/disk changes (MCP via `mcp_*` or `agent.json`, skills, personas, agents) take effect through explicit `/reload` / `/reload all` once idle.

**Streaming Events**: `Engine.agentRunOnce()` calls `runner.Run()` and consumes an event stream. Messages render with:
- Reasoning content: yellow dim text（强制显示：引擎全量输出，不再有展示开关）
- Tool calls/results: collapsed by default via `toolBlock` — `▸ 工具名 参数摘要` 头部行（▸ 点击提示、工具名 info 蓝 Malibu、参数 muted），点击头部展开完整 `toolView`（参数区/结果区竖线、diff、代码块）。不做 ✓/✗ 状态判定：框架把工具错误直接写成 Content、没有结构化错误位，文本枚举必然误报；结果内容展开后可见。对齐 crush 的 toolHeader 视觉；折叠态每行必须按本轮宽度截断，不能靠终端折行（点击命中依赖行号）。

**LocalExec ToolSet**: Built-in 5-tool system for command lifecycle（工具集名为空时框架不加前缀，统一使用 `command_*` 小写 `snake_case`）:
| Tool | Purpose |
|------|---------|
| `command_run` | Execute a command; blocks up to 20s — returns Status/ExitCode/Output inline if it finishes, otherwise switches to background and returns the command ID |
| `command_status` | Query status; `WaitSeconds` blocks until done or timeout (每秒轮询，完成即返回) |
| `command_output` | Get stdout or stderr of a command |
| `command_intervene` | Write to stdin or send signals |
| `command_kill` | Force terminate |

`command_run` 与 `command_output` 的输出体量不可控，超过 `inlineMaxBytes`（64KB，定义在 `localexec/tooloutput.go`）就整份落盘到 `<HYPERBOT_HOME>/cache/tool-outputs/`，只内联头部 2KB 预览，并在结果里附 `OutputFile`/`TotalBytes`/`Note`，引导 agent 用 `read_file`（靠 `NextOffset` 分页）或 `grep` 取用完整内容。落盘是「成功交付」而不是失败，所以走正常返回值、不走 error——否则调用方的 `if err != nil` 会把整个结果 map 连同文件路径一起丢掉。落盘文件名是 `<id>.<创建时间戳>.<seq>.output`（`20060102-150405` + 进程内自增序号）：时间戳供 GC 判新旧——落盘文件是 `deliverInDir` 一次性写完的快照、写完不再改动，所以创建时间就是全部信息，不必 stat mtime；seq 兜住同一秒内的多次落盘，因为同一 job 会被反复取用（run 落一次、output 查 stdout/stderr 又各落一次），只用 id 命名会让后一次悄悄覆盖前一次。GC 对解析不出时间戳的名字一律跳过，宁可漏删不可误删。内联预算与 rune 边界裁剪已收敛到 `service/engine/tools/modeltext`（`MaxInlineBytes`、`Size`、`TrimPartialRune`、`TrimPartialRuneNonEmpty`、`ShrinkToBudget`），供 `localexec` 与 `functions` 共享。

工具用法不写进 prompt（主/Worker 同源）——参数形状与跨工具引用都由 `tools.go` 的 `function.WithDescription` 和 jsonschema tag 承载（描述跟着工具走，Worker 复用时也带得上）。主/Worker 两个 prompt 的 `# Command Execution` 段均已整体删除：工具名与用法完全依赖每次请求里的工具声明，幻觉调用最多自纠一轮，正向锚点也不再保留。`# Goal Mode` 同理只留工具声明无法覆盖的一条约束（goal 活跃时不给最终答复）；`create_goal` 允许 agent 自行调用，是否创建沿用框架工具描述里的判定——框架自带的 guidance 在 `members.go` 用 `goalext.WithGuidance(false)` 关闭，因为它是动态前置 system 消息，会破坏前缀缓存，所以这段静态提示是替代品而非重复声明。

**TaskRun 后台任务（主 agent / Worker 双 agent 拓扑，仿 HackerTeam）**: cron agent 已淘汰删除（定时自主运行基本无人使用；robfig/cron 依赖一并移除，磁盘上的旧 `cronagent.json` 存档不主动清理）。替代机制是框架 `agent/taskrun` 三件套：
- **装配**（`assemble.go` `newRunner`）：主 agent（`r.mainAgent`）与 Worker（`r.worker`）在 `Start()` 阶段一次性构造并挂上各自的工具/技能/提示词/MCP，之后通过 `runner.NewRunnerWithAgentFactory` 返回预设指针（appName 与 defaultAgentName 均为 `agentID`）；随后 `inprocess.NewService(Runner)` + `service.Start(context.Background())`（**不能挂 turn 的 ctx**：turn 结束不该杀掉还在跑的 run）+ `taskrun.NewTools(service, WithDefaultAgentName("Worker"), WithSessionService(r.sessionService))`（打开 read_task_run_transcript）。
- **只读共享与隔离**：`mainAgent` 与 `worker` 就绪后完全不可变，并发 spawn 只读取不可变的 `r.worker`，不存在运行期资产替换或重建竞态。
- **角色差异**（`members.go`，agentRole/buildAgent 共享装配路径）：主/Worker 共用模型参数、builtinTools（fileops+filesystem）、压缩策略与 MCP 工具集；localexec 各持一个独立实例（`builtinToolsets` / `workerToolsets`，`buildBuiltinAssets` 各建一次），`command_*` 作业表互不可见。主 agent 专属 = 记忆工具 + todo_write + taskrun 六工具（`extraTools`）+ 宿主工具/内置技能（`mainSkillRepo` 通过 `compositeSkillRepo` 将经 `engine.WithBuiltinSkills` 注入的纯内存技能叠在用户 `skills/` 之后，同名由用户目录覆盖；Worker 仅见用户 `skills/`，TUI 横幅与 `/` 列表亦只统计用户技能），Worker 零专属。**todo_write 不在 builtinTools**（计划只由主 agent 持有）。拓扑契约由 `agent_topology_test.go` 锁定：共享执行工具、主独有状态/调度工具、Worker 无多余工具。
- **状态栏分工**（注入逻辑在 `service/engine/status.go`，注册与 taskrun 钩子统一在 `service/engine/callbacks.go`）：主 agent 用 `runtime.mainCallbacksWith()`——base/todo/记忆/在途任务全开，开启 `model.vision` 时另注册 view_image 的 AfterTool 回调；Worker 用 `runtime.workerCallbacksWith()`——只有基础状态栏。`WithModelCallbacks`/`WithToolCallbacks` 都是整体覆盖语义，两类回调必须在 `callbacks.go` 一次装齐，不在装配点零散追加。`appendFlightStatus`（`callbacks.go`）直接在 `mainModelCallbacksWith` 中通过 `runtime` 调用：按当前 invocation session 过滤 `taskService.List`，`[IN-FLIGHT]` 行注入状态栏尾部（/new 后旧 run 不再出现）。这是**pull 式通知**——无 Observer、无事件循环，每次模型调用前查一次；在途 run 由模型经 `[IN-FLIGHT]` 自行察觉并用 get/wait/cancel 处理。prompt 侧由 `# Status Block` 段落集中说明五类注入（[STATUS]/[TODO]/[MEMORY]/[IN-FLIGHT]/[GOAL]）的含义与性质（每次调用重生成、不进 session 历史），Background Task Runs / Memory / Goal Mode 各段只交叉引用不再内嵌解释——新增注入项时 Status Block 段与对应段落各加一行即可。
- **生命周期顺序**：`Shutdown()` 与 `close()` 都是先等在途 run 收尾，再关闭 `taskService`（取消并等待在跑 Worker——它们还在用 MCP/localexec），再 Runner、再工具集与 SQLite 存储。
- **Worker 提示词** `prompt/workerprompt.md`：两条角色 bullet——不能追问（brief 不完整时做能做的并在最终消息里说明缺什么）、最终 assistant 消息即 run result；环境块正文抽到 `prompt/environment.md`，两个 prompt 用 `{{ENVIRONMENT}}` 引入（宿主配置目录块已上移到 Gateway 的 `hostContext`），占位符统一由 `applyPromptPlaceholders` 替换。`runtime_protocol.md` 的 `# Background Task Runs` 节只保留 taskrun 机制说明（任务委派、run result 头部 4000 runes 截断与 transcript 回读、task 文本即完整 brief、[IN-FLIGHT] 提示）。TUI 渲染字段在 `service/tui/toolmappers.go` 注册（start/list/get/wait/cancel/transcript 六工具，裸名无前缀）。
- **run 持久化**：inprocess 默认 MemoryStore，run 记录进程内有效（重启即失，无 stale 清理需求）；Worker 的完整 transcript 落在 child session（SQLite session.db，`/resume` 可见）。
- **后续方向**：Worker 完成事件主动回推主会话是下一步；当前由 `[IN-FLIGHT]` 在每次模型调用前 pull 感知。

**MCP Integration**: Configured per agent via `.hyperbot/agents/<id>/agent.json` (`http_mcp` / `stdin_mcp`) with support for `sse`, `streamable_http`, and `stdio` transport types. 每个 `Engine` 启动时通过 `loadMCPFromConfig` 一次性构建全部启用的 MCP toolset 并在运行期保持常驻（`/model` 热换模型不销毁 MCP 连接与子进程）；通过 `mcp_upsert` / `mcp_remove` 或手动修改 `agent.json` 后，由用户执行 `/reload` / `/reload all`（空闲校验后直接关闭重建该 Agent，释放旧 MCP 连接与 `stdio` 子进程），下次使用时按新配置惰性启动。每个可配 `timeout` 字段（单位/秒，沿用 `httptimeout` 惯例，`<=0` 落默认值 `defaultMCPTimeout = 2min`，定义在 `toolsets/mcp.go`）——框架的 `createTimeoutContext` 把超时包在**每次 CallTool 上**（不是连接超时），所以这个值决定单次工具调用上限；长分析型 server（REA 类）务必调大。ESC 打断不受影响：取消在父 ctx 上传播，`context.Canceled` 与超时的 `DeadlineExceeded` 是两条路。两个已知行为：框架的 `WithSessionReconnect` 刻意排除超时（连接失败才重连），超时不会触发重连副作用；`toolsets/mcp.go` 用 `friendlyToolSet` 装饰器把超时错误改写成带时长与出路的文本（「retrying the same call will time out again: use a narrower task, or raise the 'timeout' field」+ `agent.json` / `mcp_upsert` 提示）——框架把工具错误的 `err.Error()` 原文回给模型，裸的 `context deadline exceeded` 只会引来无意义重试。装饰器转发 `ToolMetadata`（`tool.MetadataOf(inner)`，mcpTool 实现了 MetadataProvider，不转发会让框架断言拿到零值元数据），不转发 StreamableCall（mcpTool 无流式形态）。改框架错误文本不可行：无 replace 指令，trpc-agent-go 是远端 pinned 依赖，装饰器是 HyperBot 侧唯一的拦截点。

**Session Memory**: `sessionService`（`<DataDir>/session.db`）与 `memoryService`（`<DataDir>/memory.db`）在 `Engine.Start(ctx, cfg)` 的 `initWithConfig()` 里创建并绑定到稳定 `<agentID>`；`/reload` 或 MCP 变更触发的新实例在重新 `Start` 时挂回同一个 `<DataDir>` 下的持久化数据库，`/model` 热换则直接原地复用已打开的数据库连接，对话历史与长期记忆始终完整保留。

**Session Summarization**: `service/engine/session/summarizer.go`（`NewSummarizerWithThreshold`，水位 `CheckTokenThresholdPercent=0.70`）+ `service/engine/members.go`（`WithAddSessionSummary(true)`、`WithSyncSummaryIntraRun(true)`、`WithSessionSummaryInjectionMode(SessionSummaryInjectionUser)`，对主/Worker 均生效）. Key gotchas: `contextwindow` in `gateway.json` MUST match the actual API provider limit; `WithToolResultFormatter` truncates tool results before token estimation, affecting both summary input and threshold counting. See Context Management section for full details.

**Deployed Config**: Single root at `~/.hyperbot/` by default (overrideable via `HYPERBOT_HOME` env var; log level overrideable via `HYPERBOT_LOG_LEVEL`). Host settings live in `<HYPERBOT_HOME>/gateway.json`, daemon listen/token settings in `serve.json`, TUI client identity in `tui.json`, machine-managed state in `state/` (`daemon.json`, `im-reply-bindings.json`), purgeable caches in `cache/` (`tool-outputs/`, `im-inbox/`), and size-rotated logs in `logs/` (`daemon.log`, `adapter.log`, `tui.log`, `agents/<agent-id>.log`). Each Agent lives in `<HYPERBOT_HOME>/agents/<agentID>/` (`agent.json`, optional `SOUL.md`/`AGENTS.md`/`USER.md`/`WORKER.md`/private `skills/`, plus auto-created `memory.db`/`session.db`), with global user profile at `<HYPERBOT_HOME>/USER.md`. All agents share the daemon's startup working directory `cwd`. The repo's `.hyperbot/` is for development only.

## Configuration

Host settings are generated to `gateway.json` via `HyperBot init` or TUI `/model` (`model`, `baseurl`, `apikey`, `apitype`, `contextwindow`, `reasoning_effort`, `vision`), preserving `observability`, other `models`, `auth_header`, and each agent's `agent.json`. Client `userid` and `last_agent` are owned by the client (`tui.json` -> `tui.WithUserID(...)` / `tui.WithLastAgent(...)`), and Gateway/Engine require explicit non-empty `userID` on session mutations and queries. Supports:
- `models` preset pool (model name, base URL, API key, API type: `openai` or `anthropic`)
- Directory-based agent packages `<ConfigDir>/agents/<agent-id>/agent.json` (`name`, `model`, `http_mcp`, `stdin_mcp`；默认 `model` 为 `"default"`、`name` 为 `<agent-id>`，空 `{}` 亦有效) — 全部 Agent 平权，无 `default_agent` 配置。缺少 `agent.json` 的目录静默跳过，非法 ID/JSON/模型引用/MCP 的目录忽略并推 `agent_ignored` 告警。取消 `admin` 权限划分，全部主 Agent 均注入宿主工具、`hostContext` 与内置 `hyperbot-guide`
- 人设文件（Gateway 读盘拼装为 `AgentPrompt` 注入 Engine，Engine 零文件 I/O）：`<DataDir>/SOUL.md`（人设语气，缺失回退默认模板）→ `<DataDir>/AGENTS.md`（作业规范）→ `<DataDir>/USER.md` 否则 `<ConfigDir>/USER.md`（用户画像）→ 未初始化引导信号（当 `SOUL.md` 与 `AGENTS.md` 均未创建或为空时注入 `# Persona Setup (Uninitialized)`，提示引导用户描述人设/规范、写入对应文件后执行 `/reload` 生效并自动撤除）→ 宿主管理段 `hostContext`（含自编技能默认写入私有 `<DataDir>/skills/`、未经要求不动共享 `skills/` 的约束）。可选 `<DataDir>/WORKER.md` 由 `assembleWorkerPrompt` 单独经 `Config.WorkerPrompt` 注入并在 `buildWorkerPrompt()` 原样追加到内置 `workerprompt.md` 之后（不混入主 `AgentPrompt`）。单文件 16000 runes、总 `AgentPrompt` 32000 runes 上限，超出截断加 `…[truncated]`
- `auth_header` (string): custom authentication header name for OpenAI or Anthropic (e.g. `"Authorization"`, `"X-Api-Key"`, `"api-key"`). Empty uses protocol default (`Bearer <apikey>` for OpenAI, `X-Api-Key` for Anthropic); `"Authorization"` formats `Bearer <apikey>` without duplicating `Bearer `, and custom headers suppress conflicting env-var credentials
- `reasoning_effort` (string): free-form reasoning effort value passed verbatim when non-empty (omitted when empty); when `apitype == "anthropic"` and non-empty, `buildGenerationConfig` also sets `ThinkingEnabled = true` so Anthropic adaptive thinking models emit `output_config.effort`
- `contextwindow` (int): context window size in tokens, MUST be ≤ actual model limit
- `maxtokens` (int): max generation tokens per request, default 25600 (`config.Model.MaxTokens`, consumed by `clampMaxTokens` in `service/engine/maxtokens.go` via the BeforeModel callback in `callbacks.go` — 动态钳制到 `输入 + maxtokens ≤ contextwindow`，而非静态透传；safe for Claude 4.x floor 32k and DeepSeek 64k — Claude 3.5 and older cap at 8192)
- `vision` (bool): 仅多模态模型开启；为 true 时主 agent 注册 `view_image` 工具（Worker 不注册），模型可按路径读取本地图片（原始 ≤32MB，自动压缩到 base64 ≤2MB、长边 ≤2000），图片经 steer 队列作为 user 消息送回同一轮 run；默认 `false`
- `max_view_images` (int): 请求视图最多保留的图片消息数（超出时丢弃最旧的图片并替换为占位文本），同时是单轮投递上限；默认 100，`0` 表示不限制（仅 `vision` 开启时有实际意义）
- `stream` (bool): enable streaming output
- MCP services (SSE or streamable_http) — per-server `timeout` (seconds, per-call limit, default 120)
- Stdin MCP processes — same `timeout` field
- `observability` block (langfuse trace 上报，默认 `enabled: false`)：`service`(仅 "langfuse")/`host`(host:port 无 scheme)/`public`/`secret`/`insecure`/`enabled`；留空字段回落 `LANGFUSE_PUBLIC_KEY`/`LANGFUSE_SECRET_KEY`/`LANGFUSE_HOST` 环境变量；启用后对话内容会上报 Langfuse；本段改动需重启进程生效

## Dependencies

- **bubbletea/v2** v2.0.10 (`charm.land/bubbletea/v2`): TUI framework（Elm 架构：Model/Update/View，`tea.View` 携带 AltScreen/MouseMode）
- **uniseg** v0.4.7 (`github.com/rivo/uniseg`): UAX #29 文本断句——`tailSentences` 为 reasoning 查询取尾部完整句，小数/版本号的点不误判为句末
- **bubbles/v2** v2.2.1 (`charm.land/bubbles/v2`): textarea/viewport/spinner/cursor 组件
- **lipgloss/v2** v2.0.6 (`charm.land/lipgloss/v2`): 样式与拼版（JoinVertical/JoinHorizontal/Compositor 浮层）
- **glamour** v2.0.1 (`charm.land/glamour/v2`): Markdown → ANSI renderer (Dracula theme, OSC 8 hyperlinks)
- **trpc-agent-go** v1.13.0: Agent framework core（正式版 tag；session/summary 摘要机制在 v1.11 有重构，改动前对比两版行为）
- **trpc-agent-go/model/anthropic** v1.13.0: Anthropic model adapter（独立子模块，须单独升级）
- **trpc-agent-go/model/tiktoken** v1.13.0: Tiktoken-based token counter (replaces SimpleTokenCounter default)
- **trpc-mcp-go** v0.0.18: MCP tool protocol support（独立于 agent-go 版本，可单独升降）
- **openai-go** v1.12.0: OpenAI API SDK
- **anthropic-sdk-go** v1.66.0: Anthropic API SDK
- **zap** v1.28.0: Logging
- **otiai10/copy** v1.14.1: Cross-device file/directory copy for copy_path and move_path tools

## Notes

- Go 1.26.4+ required
- Tests: `service/engine/agent_topology_test.go`（双 agent 工具拓扑）+ `service/engine/status_test.go`（记忆注入纯函数：完整用户查询/reasoning 尾部五句/不跨轮/无 content 兜底/双路独立归一化/跨路去重/长正文完整注入）+ `service/engine/todo_test.go`（Todo 快照按 inv.Branch 读取与 `EngineSink.OnTodoSnapshot` 推送/失败写入不覆盖/clearOnAllDone）+ `service/engine/direct_submit_test.go`（`RunTurn`/`Cancel`/多会话并发/重试退避契约）+ `service/engine/config` & `service/engine/models`（模板与已有配置合并写盘/`auth_header` 规范化与请求头隔离单测）+ `service/engine/identity_test.go`（存储归口 DataDir/改展示名不丢历史/workspace 标签与 Worker 会话过滤 `TestWorkerSessionsExcludedFromListSessions`/私有技能覆盖全局）+ `service/gateway/{lifecycle,session,reload}_test.go`（共享桩见 `testhelpers_test.go`；Gateway 初始化与 0 急加载/首次配置重试/运行期模型热换/提交中断/多会话隔离/Todo 完成态隐藏与重现/单房间会话变更互斥与跨房间不阻塞/workspace 过滤/0 Agent 创建与单飞/CheckoutSession 水合与新建/Bootstrap/SessionSnapshot 线性化 Seq 与未开房隔离/Steer Drain&Restore 广播/结构性重入与 activeEng 退役回收/惰性单飞并发与失败隔离 `TestGatewayLazyStartSingleflightAndFailureIsolation`/冷启动与 Close 取消 `TestGatewayLazyStartCancelledDuringSlowStartAndClose`/空 UserID 拒绝 `TestGatewayRejectsEmptyUserID`）+ `service/gateway/agents_test.go`（目录约定扫描/无效目录忽略与 `agent_ignored` 告警/损坏 `agent.json` 保护/热新增仅登记目录并在首次使用惰性启动与破损保活/模型删档淘汰）+ `service/gateway/persona_test.go`（人设分层顺序与回退/全员宿主语境/rune 预算/多文件指纹含新建与删除/结构签名）+ `service/gateway/skills_test.go`（精简版 `hyperbot-guide` 内嵌加载与约束校验）+ `service/gateway/hosttools_test.go`（密钥脱敏不含 baseurl/add_agent 护栏与先校验后写盘防孤儿目录（仅登记不急启动）/MCP upsert 保留密钥与跨类型撞名/`gateway.json` 零改动/结构性重建退役回收/非结构性热应用）+ `service/api/api_test.go`（DTO JSON round-trip 与键名锁定）+ `service/contract/{arch_test.go,mappers_test.go}`（层依赖边界、Engine/API NoticeCode 对齐与 mapper ↔ 真实工具 schema 契约）+ `service/tui/`（`config_test.go` `tui.json` 生命周期与 `WithUserID`/渲染/按键/pull 含 bannerGen 与 running->idle 刷新/0-1-多 Agent 启动分支与 `agentCreate` 引导创建/slash `/agent` 与 `/resume` Tab 切换/collapse/todo/configpage 等，fakeView/fakeEngine 桩）
- Skills are loaded in Knowledge-Only mode (commands go through LocalExec) from `Config.SkillDirs` **in priority order**: the agent-private `<DataDir>/skills` first, then the shared `.hyperbot/skills`; each existing dir gets its own `skill.FSRepository` and they are merged by `compositeSkillRepo` (first occurrence wins). Built-in `hyperbot-guide` (`service/gateway/builtinskills/hyperbot-guide/SKILL.md` via `service/gateway/skills.go` + `engine.NewEmbedSkillRepo`) is injected via `engine.WithBuiltinSkills` **for all main agents** (overridable by a user skill of the same name, hidden from Worker and the TUI banner/`/` list)
- Framework and subsystem logs are size-rotated (10MB × 5 backups) under `<HYPERBOT_HOME>/logs/`: `daemon.log` (Daemon HTTP/SSE, Gateway, framework, global MCP), `adapter.log` (IM Manager + QQ/Telegram), `agents/<agent-id>.log` (per-agent Engine + `trpc-agent-go/log.*Context` routed logs), and `tui.log` (isolated TUI client process)
- **Langfuse 可观测性（`service/engine/observability/` + `boot/env.go`）** — `ObserverService` 接口 + langfuse 实现，由 `boot.StartObservability` 在进程级通过 `Options.OnObservability` 回调首次启动。三条硬约束：① **`langfuse.Start` 每进程只能调一次**——框架对已存在的 SDK provider 走 `RegisterSpanProcessor` 追加分支，二次调用所有 span 双份导出，所以刻意在 `boot.BootServe()` 级别守卫单次启动（改配置需重启）；② **`otel.SetErrorHandler` 必须设**（`langfuse.go` Start 里已设）——OTel 默认错误 handler 自建 `log.New(os.Stderr)`，进程 `stdlog.SetOutput` 重定向拦不住它，已导流进框架 `log.Default`（= `logs/daemon.log`）；③ **`Stop` 自带 5s 超时**——收尾是同步上传（OTLP client 10s 请求超时 × retry 退避），无 deadline 会挂住退出；且 ctx 必须新鲜，不能传已取消的 turn ctx。`boot.BootServe()` 的 LIFO `defer` 确保先 `gw.Close()`（停在跑 Agent/Worker），再 `ob.Stop()`（flush span），最后 `env.Close()`（关闭日志文件）。Init 三分支各推一条 notice：未知 service → warning、Start 失败 → warning（软失败只告警，观测后端不可用不阻断聊天）、成功 → success（注意 `Start` 成功 ≠ 后端可达，启动路径无网络 I/O，导出失败只进 `logs/daemon.log`）。配置非空字段转 `Option`、框架内部先读 env 再应用 opts——"配置优先、env 兜底"无需合并逻辑。
- **斜杠命令补全浮层** — 内置命令在 `service/tui/slash.go` 的 `slashRegistry` 写死（顺序即展示顺序），技能项每次打开时从网关 `SkillItems(agentID)` 拉取（只发布裸命令名，`/` 前缀由 TUI 补；`loadSkills` 随时可能重建列表）。`dispatchSlash` 匹配规则：先全等，再仅对 `takesArgs` 命令做前缀匹配且余部首字符必须是空格/Tab——所以 `/agentx`、`/resumeall`、`/goalkeeper`、`/new2` 一律不识别（`slash_test.go` 有负向断言）；注册表顺序即展示顺序，`/g`→`/goal`、`/mo`→`/model` 的首选关系被测试钉住；浮层实现在 `slashpopup.go`：输入 `/` 触发过滤、↑/↓ 选择、enter 补全、esc 关闭，居中圆角盒（色 62）。
- **embedFS case sensitivity** - `//go:embed` + `ReadFile` paths are case-sensitive on Linux. File named `runtime_protocol.md` but code reading `runtimeProtocol.md` silently returns empty string (error ignored with `_`). Always match exact file name case between `go:embed` glob patterns and `ReadFile` calls.
- **`model/anthropic` 子模块版本对齐** — 根模块与 `model/anthropic` 子模块在 go.mod 中独立锁版本，升级根模块不会带上子模块修复。DeepSeek anthropic 端点要求 object schema 的 properties 非 null；无参 MCP 工具在旧版（v1.11.2 及更早）下序列化为 `"properties":null` 导致 400。升级时必须显式同时升级两者到含修复版本（#2501，commit cdaece75；现锁 `v1.13.0` 正式版）
- **Skills identity contamination** - The deployed `skills/` folder (`<HYPERBOT_HOME>/skills/`) may contain OpenClaw skill files (self-improving-agent, find-skills, etc.) that reference "OpenClaw", "Claude Code", "clawdhub". When loaded via `llmagent.WithSkills()`, these contaminate the agent's identity. Use only HyperBot-specific skills or keep the folder empty.
- **[MEMORY] 验证口径** — 每跳日志记录两路 query、各渠道注入数量、记忆 ID 与原始分；用真实会话重放比较召回结果，不凭 agent 内省判断效果。查询采样、跨轮边界、跨渠道去重和相对分均锁进 `status_test.go`。
- **bracketed paste** - bubbletea v2 默认启用 bracketed paste，终端粘贴的整段文本（含换行）以 `tea.PasteMsg` 到达，`Update` 里转发给当前可输入控件（非输入模态弹窗打开时屏蔽）。
- **输入提交与运行态** — 没有输入 channel：TUI 的 enter 直接调 `Gateway.SubmitInput(key, line)`（转发给 `Submit(key, line)`），成功才清空输入框，失败（排队已满 3 条 `queue_full` 告警/会话变更中/空输入）保留内容。三元组由 TUI 的 `target atomic.Pointer[sessionTarget]` 持有：事件循环整体替换指针，pull goroutine 每帧原子读一次快照（整帧共用，避免逐方法读取混进两个会话的数据）；`cursor map[agentID]sessionID` 仅事件循环访问，切走再切回无缝续上。`Submit` 空闲时在目标 `sessionRoom` 锁内登记 `activeReqID` 与 `turnCtx`/`turnCancel` 后启动 `go runSessionLoop(...)`（运行态由 `room.activeReqID != ""` 表达并经 pull 帧驱动 spinner）；运行中再提交则写入 `room.queued`（每房间上限 `maxQueuedInputs = 3` 条）：① 工具循环中经 `steerPullPlugin`（`AfterToolMessages`，仅主 Agent 生效）或 `afterTaskRunGuard` 保活边界同步通过 `SteerSink.DrainSteer` 移入 `inflightSteer`、用 `"\n\n"` 合并纯用户原文调用 `runner.EnqueueUserMessage`，待框架消费发出带 `trpc_agent.steer.queued_user_message` 扩展的事件后经 `emitChoice` 写 `RecUser` 并回调 `OnSteerConsumed`（跳过 `retryRecharge`，不与 `IsViewMarker` 混淆），注入或本尝试失败时由 `RestoreSteer` 退回队头；② 无工具终态结束时由 `runSessionLoop` 在 `Gateway.mu → room.mu` 锁内原地合并 `room.queued` 无缝续跑下一轮 `RunTurn`（`TurnOutcomeFailed` 不续跑并保留队列）。撤回交互采用保守策略：空输入框按 `↑`（或有草稿时 `alt+up`）调 `PopLastQueued` 抽回队尾一条拼在草稿前；`ESC` 调 `InterruptAndDrainQueued` 原子取消在途轮次（只抽回 `room.queued`，不自动续跑）并将抽回内容拼在草稿前回填输入框（空闲态残留队列由 `DrainQueued` 回填）；`NewSession` 与 `CheckoutSession` 会清空队列。`Submit` 与 `beginSessionOp(key)` 在 `Gateway.mu` → `sessionRoom.mu` 锁序下互斥：**同一房间**运行中的 run 与会话变更（`/resume`、`/new`、`/clear`、`/goal`）不会并发改写 records，跨房间/跨 Agent 之间互不阻塞。
- **慢操作不在 UI 线程** — `/model` 切换/保存（`SwitchModel` / `SaveModelPreset`，首次无模型引导与运行期共用）、创建 Agent（`CreateAgent(name)` → `createAgentCmd`）、显式重载（`/reload` 重载当前 Agent 或 `/reload all` → `reloadCmd` → `Gateway.Reload`）、`/resume` 列表拉取与 `Tab` 范围切换（`ListResumeItems`）与会话切换（`CheckoutSession`，重放整段历史）都采用 `tea.Cmd` 异步执行：handler 返回 cmd，**三元组在构造 cmd 时值捕获**，结果以 `modelSwitchedMsg` / `modelSavedMsg` / `agentCreatedMsg` / `reloadDoneMsg` / `resumeLoadedMsg` / `sessionCheckedOutMsg`（带目标键）回到 Update 处理；模型页、创建页与 `/resume` 浮层在 busy 期间除 `ctrl+c` 外忽略按键，避免重复提交。`/agent` 切换不在慢操作链上：只是客户端换 `target`、游标与持久化 `last_agent`（新选中 Agent 若尚未启动，由随后 pull 链的 `StartupInfo` 触发异步惰性预热）。
- **模型配置失败可重试与惰性启动防抖** — `SaveModelPreset` 校验失败只把 error 返回表单（`configpage.go` 用 `wrapStatusText` 按宽度折行、悬挂缩进完整展示），用户修正后可直接再次提交。另外，惰性 `Start()` 失败时若由 `StartupInfo` 轮询触发，Gateway 通过对应 `agentSlot.startFailed` 防止 30ms 轮询死循环重入并推全局 `agent_start_failed` 告警；显式交互（`Submit`/`ListSessionsFor`/`CheckoutSession`/`StartGoal`）或配置重载会清除该失败标记以便修复后重试；若目标 Agent 所引用的模型尚未填好有效密钥，Gateway 拒绝启动并提示 `no_model_configured`。
- **Gateway 是无状态纯查表分发器，TUI 持三元组** — `service/gateway` 已删除 `activeKey`/`switching`/`beginActiveSessionOp` 与全部无参焦点方法。内部只维护目录配置 `catalog`、单表按 Agent 聚合运行槽位 `agents map[string]*agentSlot`（含 `eng`/`info`/`starting`/`startErr`/`startFailed`，经 `ensureAgent` 惰性并发复用同一次启动，`closeCtx` 与轮次 `turnCtx` 分离取消）与正交会话房间表 `rooms map[SessionKey]*sessionRoom`，锁粒度下沉到各自 `room.mu`（锁序 `reloadMu -> Gateway.mu -> room.mu -> bus.mu`，所有房间变更在持锁内经 `eventBus.Enqueue` 序列化分配单调 `Seq` 并推入事件流，解锁后再分发同步回调）。`api.Client` 每个方法按作用域带寻址键（Gateway 级 `Bootstrap()`/`CreateAgent(name)`/`Reload(agentID)`；Agent 级 `StartupInfo(agentID, sessionID)`/`SkillItems(agentID)`/`Models(agentID)`/`ModelPresetFields(preset)`/`SwitchModel(agentID, preset)`/`SaveModelPreset(...)`；Agent+User 级 `ListResumeItems(key, allWorkspaces)`；Session 级其余全部带 `api.SessionKey`），`*Gateway` 直接实现该接口。收益：① A 跑长任务时切到 B 完全不阻塞，切回来接着看实时流；② 远端 `RemoteClient` 通过 HTTP/SSE 按统一 `Seq` 镜像房间并在检测到 `Seq` 缺口时自动重水合，多端并发连同一个常驻 Gateway。**房间是 `session.db` 的内存投影而非持久化注册表**：重启后 `rooms` 为空，`CheckoutSession` 按需从磁盘 hydrate（未开房目标返回空快照，存储里没有该会话则建空房间并用 `engine.ErrSessionNotFound` 区分）；`/agent` 日常切来切去不走 `CheckoutSession`。
- **存储主键用稳定 `agentID`，展示名 `agentName` 只做展示** — `runner.NewRunnerWithAgentFactory(agentID, agentID, ...)`：第一个参数进 `session.Key.AppName`（`session.db`/`memory.db` 主键），第二个决定根 invocation 的 `Branch`（即 `temp:todos[:branch]` 状态键）。`resume.go`/`StartGoal` 的 `AppName` 与 `todo.GetTodos` 的 branch 全部用 `agentID`，`llmagent.New(agentID)` 同理；`agentName` 只进提示词 `{{NAME}}`、agent description 与 UI。因此改 `agents/<id>/agent.json` 里的 `"name"` 并 `/reload` 后不会丢历史/记忆/待办/Goal。
- **会话与记忆同归口 `<DataDir>`，不再污染业务工作目录** — `session.db` 从 `<Workspace>/.hyperbot/` 迁到 `<DataDir>/session.db`，与 `memory.db`、`agent.json`、`SOUL.md`、`AGENTS.md`、私有 `skills/` 同目录（`.hyperbot/agents/<agentID>/`）。**破坏式迁移，旧位置的历史不自动搬迁**。项目过滤与 Worker 排除由会话状态标签承担：`buildSessionService` 通过 `wrapWorkspaceSessionService` 直接嵌入 `*sqlitesession.Service` / `*inmemory.SessionService` 具体指针（自动提升并透传底层全部导出方法与可选扩展接口），仅覆盖 `CreateSession` 原子注入 `hyperbot:workspace`（替代旧 `BeforeModel` / `StartGoal` 补写路径）；对 Worker 子会话则在 `workerCallbacks` 写 `hyperbot:worker = "1"`（同值零 DB 写）；`ListSessions` 剔除 Worker 子会话，`ListSessionsFor` 用 `workspaceMatches` 按传入的 `workspaceFilter` 精确匹配（未打标签的旧会话兼容保留）。`/resume` 默认传 `allWorkspaces=false`（由 Gateway 按宿主进程 `cwd` 过滤），支持浮层内按 `Tab` 切 `[all workspaces]`。
- **所有主 Agent 对等注入宿主工具与内置技能** — 已移除 `admin` 权限区分：`engine.New(engine.WithHostTools(...), engine.WithBuiltinSkills(...))` 由 Gateway 的 `EngineFactory` 对全部主 Agent 统一注入 5 个宿主工具与 `hostBuiltinSkills`（`hyperbot-guide`），**Worker 一律不挂**。工具实现闭包捕获 `g *Gateway`，在 turn 内执行：走 `reloadMu` 与 `ConfigStore.mu`，**绝不获取调用方房间的空闲锁**（否则必死锁），也不关闭正在执行自己的 Engine。宿主工具只写 `<ConfigDir>/agents/<id>/`，**绝不修改 `gateway.json`**：`gateway_add_agent` 走 `ConfigStore.CreateAgent`（先校验模型预设存在且不覆盖已有 `agent.json`，再原子写入清单与可选 `SOUL.md`/`AGENTS.md`/`WORKER.md`，失败不留孤儿目录；仅经 `setCatalogLocked` 登记进 `catalog`，首次使用时惰性启动）；`mcp_upsert` / `mcp_remove` 走 `ConfigStore.PatchAgent`（读→改→Normalize→Validate→原子写 `agent.json`→更新 `catalog`，提示用户执行 `/reload` 生效）。护栏：`gateway_add_agent` 的 id 必须匹配 `^[a-z][a-z0-9_-]{0,31}$`；`gateway_list_agents` 不暴露 `baseurl`/`apikey`、`mcp_list` 对 `headers` 掩码 `***`，`mcp_upsert` 未传 `headers` 时保留原值、传 `***` 直接拒绝。
- **目录式发现与显式 `/reload` / `/reload all` + 忙检拦截** — `<ConfigDir>/agents/<id>/` 以存在 `agent.json` 为识别约定（无 `agent.json` 静默跳过，非法目录名/损坏 JSON/未知模型预设/非法 MCP 记录日志并推 `agent_ignored` 告警跳过）。不再使用文件指纹监听或每轮自动热重载：`ConfigStore.Reload()` 在重载时无条件重读磁盘（`reloadFromDisk` 钩子校验未知 `agentID` 后再提交内存快照，`gateway.json` 损坏或全部 Agent 均失效时保留旧快照并发 `config_reload_failed`）。`Gateway.Reload(agentID)`（TUI 侧 `/reload` 默认传当前 Agent、`/reload all` 传空串全量重载）与 `/model` 在目标或共享预设/待淘汰运行中 Agent 有在途 turn 或 `sessionOp` 时拒绝执行并推送 `busy_reload`/`busy_model`（防止新旧 `Engine`/MCP 双开与状态错位，TUI 当前会话运行中亦直接拦截）；空闲目标则经 `evictAgentsLocked` 立即关闭重构。
- **`Agentrunner` 不再持有 `sessionID`** — 会话 ID 已上移至 `service/tui` 的 `sessionTarget`（Gateway 只按 `SessionKey` 查表），每次执行经 `TurnRequest.SessionID` 显式传给 `Engine.RunTurn`。
- **Go RE2 regex in tool descriptions** - 在给 agent 暴露正则的 tool 中，jsonschema description 必须写明 RE2 限制：`(?s)` 让 `.` 匹配换行、`(?m)` 让 `^`/`$` 匹配行边界、不支持 lookahead/lookbehind/backreference。参考 `service/engine/tools/functions/file.go` 中 `Grep`（`grep`）的 description。
- **copy_path/move_path tools use otiai10/copy** - `service/engine/tools/functions/filesystem.go` 的 `CopyPath` 和 `MovePath` 跨设备移动使用 `github.com/otiai10/copy`（不区分文件/目录）。`MovePath` 同设备优先 `os.Rename`（快速+原子），跨设备走 `os.RemoveAll(dst)` → `copy.Copy` → `os.RemoveAll(src)`（先删目标避免合并语义）。
- **edit_file ReplaceAll semantics** - `ReplaceAll=false`（默认）是安全检查：多处匹配时报错拒绝替换，而非只替换第一处。`ReplaceAll=true` 才执行全量替换。修改时不要移除 `len(Indexes) > 1` 的检查。
- **strings.Index loop pattern** - 在 `Now[offset:]` 上循环搜索时，`offset += idx` 定位到匹配起点后，必须再 `offset += len(matched)` 跳过已匹配内容，否则同一位置重复匹配导致死循环。
- **Tool call 后 agent 停止输出** - 如果 `logs/agents/<agent-id>.log` 无 error，且对 agent 说"继续"能恢复对话，说明是模型侧在 tool result 后概率性预测了 stop token，不是框架 bug。不需要迁就式修改。
- **`models.Openai()` / `models.Anthropic()` are the canonical model constructors** — `service/engine/session/summarizer.go` and agent creation use these two functions. They handle DeepSeek variant detection, reasoning backfill, and API auth. When creating a new model instance from config, call these instead of manually assembling openai/anthropic options.
- **APIType dispatch unified in `models.New`** — `service/engine/models/factory.go` 是唯一的 `APIType` 分发入口，供 Agent 创建与摘要器复用（未知协议返回错误而非静默 nil；`memory/sqlite.go` 无 extractor 模型）。新增 provider 类型只需扩展 `models/factory.go` 与配置校验。
- **ANSI 直出，无标签转义层** — bubbletea 渲染器本身就是 ANSI 消费者：glamour/lipgloss 的输出直接进 viewport，不存在 `TranslateANSI`/`tview.Escape`/`[-:-:-]` 补标签那一族 hack。来自框架或 LLM 的纯文本里的 `[TODO]`、`[urgent]` 都是字面量，不会被吞。
- **Tool response content must be skipped in content rendering** — `NewToolMessage` stores tool result in `Content` field alongside `Role="tool"`. Both stream and non-stream content paths check `Role != "tool"` to prevent tool JSON from leaking through the main content renderer; tool results are formatted by `toolView`（展开态）instead.
- **Multi-tool results handled in `engineRun.go`** — 框架把并行工具结果合并进一个 `tool.response` 事件（N 个 Choices）；`agentRunOnce` 对 `event.Response.Choices` 全量遍历并逐个 `emitChoice`，不只看 `Choices[0]`，确保每个结果都被渲染。
- **Glamour markdown rendering** — 正文渲染（`renderBody`，`service/tui/render.go`）：**crush 风格自定义 `ansi.StyleConfig`**（`markdownStyle()`：正文 Smoke、标题 Malibu 加粗、H1 是 primary 底徽章、行内代码 Sriracha-on-Char、代码块 Char 底 + Chroma 语法色），替换 glamour 的 "dark" 预设——预设配色与消息视觉语言不搭。`renderMarkdownMain` 在 `glamourMu` 下按归一化宽度复用 `glamourRenderers` 缓存（`*glamour.TermRenderer`），仅用于助手正文；用户消息 `userBlock` 改走 `wrapUserText` + `#DDD8FF`（`cUserFg`）纯文本原样渲染，配合 `userBar` 主色左竖线，所见即所发且避免粘贴日志/代码/URL 时被 Markdown 改写排版。宽度直接用 `st.width`（即 `t.width - 4`，不设宽度封顶，对齐 pi / OpenCode stretch 全宽布局；<40 兜底 80）。渲染失败退回原文（不吞回复）。后处理由 `stripGlamourPad` 完成：仅去除 glamour 输出首尾空行（`\n`/`\r`），**不可用正则剥行尾填充**，以免误删闭合 SGR 导致表格错位。**助手正文不加任何前缀符号**（crush 同款：块就是 `msgIndent`(PL2) 缩进的裸 markdown）。**思考块不走 glamour**——reasoning 是模型思考散文，结构化 markdown 无增益，纯文本 + `thinkingQuote`（弱化左竖线、Width 负责换行）在长思考流式重放下成本低一个量级；`renderThinking` 自带 `msgIndent`，展开态头部单独缩进，正文不要再套一层。
- **view_image 工具：图片走 steer 队列，不走 tool 消息** — Chat Completions 的 tool 结果只能是字符串，图片 `ContentParts` 会被适配器整条丢弃（只剩空回执），所以图片不能挂在 `role=tool` 上。实现分三段：① **工具校验+压缩、回临时路径**（`service/engine/tools/functions/view.go` + `imagecompress.go`，与 `read_file` 同款 `map[string]string` 结果，结果里天然没有图片字节）：一次调用一张图（`Path` 单路径，多张图就多次调用；无 `Detail` 参数——Anthropic 路径不生效，统一 auto），`viewImageInDir` 做 stat、原始体积硬上限（`maxInputBytes` 32MB，超过直接拒）与标准库 `image.DecodeConfig` 探测（校验格式为 png/jpeg/webp/gif 与 40MP 像素护栏，不依赖扩展名），再把已解码 `image.Config` 传给 `compressImage` 缩放压缩（长边缩到 ≤2000，重编码为 JPEG q80，仍超 base64 ≤2MB 预算就按 0.75 缩尺寸重试，每次从原图缩放避免累积损失），压缩版写临时文件，返回 `Path`（原始）/`Format`/`File`（临时）/`Note`（缩放/重编码说明），失败直接返回 error（单路径没有"部分成功"，错误文本就是给模型看的失败原因）；② **AfterTool 回调读临时文件入队**（`service/engine/view.go` 的 `viewSteerAfterTool`）：`ParseViewImageResult` 取出临时文件路径，读文件（**读完即删**，原文件不动），包成一条 `role=user` 消息（正文是 `ViewMarkerPrefix + "1 image"` 标记，保证事件可持久化），经 `enqueueViewImage` → `runner.EnqueueUserMessage` 排进**当前同一个 requestID 的 run**；读文件或入队失败时用 `ViewImageUndelivered` 替换工具结果（不带 `File`、`Failed` 说明原因），不让模型误以为看过图；③ **投递入队**（`engine/view.go`）。框架在本轮所有 tool 结果落盘之后、下一次模型请求之前插入，结构固定为 `assistant(tool_calls) → tool(...) → user(images)`，不会拆开 tool_call 与 tool_response。**这不是第二轮 run**：续跑由框架在同一 invocation 内完成，session 写入也由框架的排队消息事件负责（引擎不直接 `AppendEvent`），重试/取消边界、事件顺序、落盘全部归框架所有。⚠️ **工具必须是框架可执行的 `tool.CallableTool`**：曾用嵌入 `tool.Tool` 接口的包装层挂 `ResultFormatter`，接口嵌入不提升 `Call` 方法，工具运行时被框架拒绝（`unsupported tool type: *viewimage.viewTool`），而声明与拓扑断言全部正常、单测直接调函数也发现不了；`agent_topology_test.go` 的 `TestViewToolIsCallableThroughFramework` 经框架入口真调一次来防回归。⚠️ **DeepSeek 变体默认丢图片**：模型名含 `deepseek` 时 `models/openai.go` 设 `VariantDeepSeek`，框架该变体 `textOnlyMessageContent: true`，会把 user 消息里的图片块换成一句 "Omitted non-text attachments"；`service/engine/models/factory.go` 在 `AllowImageContent` 开启时对 **agent 主模型**追加 `WithTextOnlyMessageContent(false)` 覆盖，摘要器不覆盖——摘要输入本就是纯文本：框架 `summaryMessageText` 只取 `Content` 与 text parts（"Non-text parts are not summarized"），图片消息只贡献标记文本；唯一会带 image parts 的摘要路径是 cache-safe fork（克隆父请求消息），框架默认关闭、本仓未启用，将来若启用需重新评估摘要器模型的 textOnly 设置。配套约束：① **注入的 user 消息整条不进 UI 记录**（`sink.go` 的 `isHiddenUserRecord`：`emitChoice`（运行时事件）与 `LoadSession`/`replayEventToRecords`（/resume 重放）是仅有的两条 records 入口，都先过这条判定——它是引擎插入的输入而不是用户说的话，既不能画成 user 块，也不能把图片字节写进 records；只认「user 角色 + `IsViewMarker`」一种组合，将来加别的引擎注入消息在这里扩）；② **记忆召回跳过标记消息**（`service/engine/status.go` 的 `buildMemoryQueries` 遇 `IsViewMarker` 的 user 消息 `continue`，否则会用 "[view] attached ..." 当查询）；③ **单轮投递上限 + 请求视图裁剪**（`model.max_view_images`，默认 100，`0` 表示不限制）：`enqueueViewImage` 按 requestID 限制单轮投递数，到顶后图片不入队、工具结果明说没送到，投递失败退款；主/Worker 的 BeforeModel 回调再调用 `trimViewImages` 把整个请求视图裁剪到该上限（保留最新 N 张，丢弃的图片 part 换成占位文本），保证跨轮累积也不会超过 provider 的 data-uri 上限（该限制按整个 request 计）。已知风险（按当前取舍接受）：并行 `view_image` 调用（N 个单图调用）会产生 `assistant(tool_calls×N) → tool×N → user×N`——steer 队列在迭代边界整批 drain，所有 tool 消息在前、所有图片 user 消息在后；OpenAI 允许连续同角色消息，Anthropic/Gemini 兼容网关不保证（Gemini 要求 user/model 严格交替），真出问题再收敛成「一轮只发一条图片消息」；**图片 base64 会落盘 SQLite session**（event JSON 存 `session_events.event` BLOB，实测 3MB 原图 → 4MB BLOB，WAL 期间再翻倍；SQLite BLOB 上限默认 1GB，字段长度不是瓶颈，瓶颈是 DB 体积与逐轮重发的请求体——压缩到 base64 ≤2MB 就是为此）。请求视图里图片的存活范围：被摘要覆盖的历史退出请求（摘要输入纯文本，框架 `summaryMessageText` 不取非文本 part），但 `WithSkipRecentContext` 保留的最近一轮若含 view 图片仍会携带；DB 层 events 追加-only，图片字节永久留存（session_load 按需取回的就是它）。provider 一旦拒收某张图，它会留在历史里随每轮重发，直到被摘要覆盖；**图片 token 不能按 base64 字符数计**（会高估上百倍）——框架 tiktoken 计数器对图片计 0，`clampMaxTokens` 已补按尺寸估算（`service/engine/maxtokens.go` 的 `countImageTokens`：Anthropic (宽×高)/750 作保守上界，读不出尺寸估 2000），漏算会让钳制偏松、输入+max_tokens 超窗被 provider 拒；run 失败时框架关闭 steer 队列，已排队的图片消息被丢弃（session 里只剩 tool 结果），重试后模型可能重看一次图。
- **composeView 记录重放状态机** — `service/tui/render.go`。全量重组：对全部记录重放"流式尾段（tailReasoning/tailContent）+ 工具调用缓冲（toolBuf，同 ID 合并、无 ID 按 index 兜底）"，无缓存、正确性不依赖记账（缓存曾制造三个静默失效 bug，已整体移除）。流式尾段与定稿同型渲染，观感一致无切换跳变；边界记录（user/slash/warn/error/summary）先 `flushTail` 再输出自己；**块之间以空行分隔**（parts join "\n\n"）。重组按 `composeInterval`(100ms) 节流，delta 高频到达时的无效重组合并掉。
- **Boot 是同步的，别改回 goroutine** — `boot.Boot()` 顺序执行 `discoverHealthyDaemon()`、`PrepareProcessEnvForMode(logx.ModeTUI)`、`tui.LoadOrCreateConfig(...)`、`daemon.NewRemoteClient(...)` 与 `tui.NewTui(...).Run()`（配合 LIFO `defer env.Close()` 与 `defer remote.Close()`）；连接或初始化失败直接把 error 返回给 `main()`（stderr + exit 1），此时还没进 alt-screen，不需要终端还原。`tea.Quit` 必须走 bubbletea 的返回路径——不要在按键回调里直接 `os.Exit`，那会跳过退出 alt-screen / 恢复 cooked mode 的终端还原。
- **`go build ./cmd` 会失败** — 输出文件名与 `cmd/` 目录冲突（"build output cmd already exists and is a directory"）。构建必须带 `-o`（`go build -o HyperBot ./cmd`）或使用根目录的 `./build.sh` / `.\build.ps1`。
- **TUI 依赖接口：单一 `api.Client`（共享契约 `service/api`，由 `service/gateway` 实现）** — `service/api/api.go` 定义零外部依赖的 `Client` 接口、类型化 DTO（`Record`/`Message`/`ToolCall`/`RunState`/`Notice`/`StartupInfo`/`ResumeItem`/`BootstrapState`/`AgentSummary`/`ModelPreset`/`SkillItem`/`TodoItem`）与 `Rec*`/`Event*`/`Notice*`/`NoticeCode*`/`ModelField*` 常量，严格满足单向依赖约束（`boot → {engine, gateway, tui}`、`gateway → {api, engine}`、`tui → api`，`engine` 与 `tui` 互不依赖且均不依赖 `gateway`；`service/tui` 零 `trpc-agent-go` 依赖）。契约由 `service/api/api_test.go`（DTO JSON 键名锁定）与 `service/contract/{arch_test.go,mappers_test.go}`（层导入边界、Engine/API NoticeCode 对齐与 mapper 字段 vs 真实工具 schema）共同锁定。引擎交互是单一出入口模式：全包对 `t.engine` 的调用都封装在 `service/tui/engine.go`（`grep "t.engine"` 只命中该文件），加新交互先在这里立封装。`Notice` 取房间通知与进程级全局通知中 `SetAt` 更新的一条，保证启动/配置/未知 Agent 这类无会话归属的反馈也能上屏。
- **`agent.OpenaiAgent` / `agent.AnthropicAgent` 与 `service/engine/agent` 子包已合并进 `package engine`** — 合并后 `(*runtimeState).mainCallbacksWith` / `(*runtimeState).workerCallbacksWith` 直接作为运行时方法访问 `appendFlightStatus`、`enqueueViewImage` 与 `r.config`（`atomic.Pointer[config.Config]`），不再需要 `Display`/`FlightReporter` 接口。模型构造统一走 `service/engine/models/factory.go` 的 `models.New`（未知 `APIType` 返回明确错误），新的 `llmagent.Option` 一律在装配点（`members.go` 的 `opts` 列表）构造，回调集中在 `callbacks.go` 注册。
- **pull 链是渲染的心跳（drawLoop 的等价物）** — `service/tui/pull.go` 的 `pullCmd`（`tea.Tick` 订阅）/`pullOnce`。tea.Tick 到点后在 cmd 的 goroutine 上拉一轮引擎状态（横幅首次拿到后缓存原始行/消息日志按版本/运行态/通知/排队快照），产出 frameMsg 送进 Update；`applyFrame`（frame.go）处理完返回下一个 `pullCmd` 续链（与 spinner 的 Tick 续链同构）。TodoBar 在 `composeView` 通过 `api.Client.Todo(key)` 取活跃会话房间快照并缓存到 `pullState.todo`，与消息视图同帧产出；QueuedBar（`service/tui/queued.go`，左主色竖线 + `Queued N/3 ↑ recall` + 最多 3 行单行截断预览，置于 TodoBar 与输入框之间）在 `pullOnce` 每帧通过 `api.Client.Queued(key)` 拉取并即时渲染，不触发全量 markdown 重组。收益：纯 Elm 语义（不 program.Send）、按键永不被渲染阻塞。约束：① **帧不做去重**——重复帧是常态（30ms 一帧、重组 100ms 节流），脏活框架做：renderer 的 flush 有 `viewEquals` 整帧相等短路、内部是 cell 级双缓冲 diff（实测验证 cursed_renderer.go:318），自己再去重只会引入状态与 bug 面（上一版 lastSent 的先赋值后比较曾让流式输出一个字都刷不出来）；② **pullCmd 的 fn 绝不能返回 nil**——nil 不会触发 Update 的续链分支，链会静默断掉（界面冻结）；③ `pullState` 只被 pull 链的 goroutine 读写——cmd 链**串行**（同一时刻至多一个 pullCmd 在飞：Init 发一个、applyFrame 每帧续一个），并发两个就是数据竞争；④ `applyFrame` 的每个处理路径都必须返回 pullCmd（续链的无条件首项），漏一处链就断、界面冻结；⑤ 帧里的 view/todo/queued/notice 都是**已渲染的最终形态文本**（上色、截断都在 pull 侧完成），Update 只做赋值与布局重算；⑥ 横幅组装前检查宽度就绪，并保留结构化的 `bannerInfo`，后续 `widthChanged` 自动随新宽度重排。pull 链无需收编：退出后孤儿 tick 的消息被 `Send` 的 ctx.Done 分支丢弃（框架对 cmd 的退出容忍见 handleCommands 注释）。
- **底部栏与 spinner** — `service/tui/bottom.go` + `spinner.go`。单行 `左 spinner + gap + 右对齐 notice · 当前 Agent 名`（`agentBadgeStyle` 使用前景绿 `cSuccess` 加粗高亮、无背景色块，优先展示 `api.AgentSummary.Name` 并在未命名或未知时回退 `agentID`；超长按可用列宽截断 `…`，极窄终端自动隐藏，notice 超宽时按右侧扣除 Agent 名与 ` · ` 分隔符后的剩余空间截断补 `\x1b[m`，确保全宽度严格单行不溢出）；spinner 是圆点滑窗（8 个实心 `•` 沿 12 格轨道循环，空位留白；空闲态为暗紫静态点轨，明度比边框压一档），颜色锚定输入框边框紫（62 号 ≈ Hsv 240°, 0.56, 0.84）——色相 240±20 往返、S/V 贴边框，替代旧版全彩 HSV 色轮；整帧一个颜色逐帧推进（bubbles 原生模型）。运行态由 `applyFrame` 检测 running 翻转调 `Start()` 起帧链（返回 tick cmd 续链），`Stop()` 后链自然断——不需要独立时钟。当前 Agent 标签由事件循环通过 `setTarget`/`recordBootstrapMeta` 写入 `bottom` 与 `agentLabel atomic.Pointer[string]`，pull 链无锁读取快照计算右栏常驻 hint 档位。notice 槽位 TTL（4s，从引擎 setAt 起算）与常驻 hint 的取舍在 engine.go 的 `fetchNotice` 里做，运行态 hint 多一条 "esc to interrupt"。
- **TodoBar 的 `✓`/`◉`/`○` 是"系统消息不带符号"规则的豁免** — 它们承载 **per-item 状态语义**（左竖线对齐输入框与消息流；头行 `Tasks` + 紧凑进度条 `━`/`─` + `done/total` 与折叠余量；已完成 `✓` 绿标+灰字删除线、进行中 `◉` info 蓝标+亮白加粗正文、待办 `○` 灰标+次白正文；全完成时左竖线与头行切绿）；数据来自 `api.Client.Todo(key)`（`todo_write` AfterTool 回调经 `EngineSink.OnTodoSnapshot` 推送到 `sessionRoom` 的内存快照，不查会话库、不按 records 版本缓存）：全部完成后用户提交下一条输入时由 Gateway 的 `sessionRoom` 隐藏，TUI 只渲染收到的快照；保留条目上限（8 条）与 `TodoStatusBar` 一致。ANSI 输出下方括号是字面量，无需转义。
- **Startup Banner** — `service/tui/banner.go`（**刻意独立成文件**：横幅是纯数据 + 纯函数，与组件装配是两类东西）。无边框双栏极简布局：左栏 19 列居中 `HyperBot v4` + 4 行蓝紫渐变机器人字标（与右侧 5 行等高齐平），右栏系统摘要（model+上下文窗口 / endpoint / cwd / tools·skills·mcp / agent·session，label 补齐到 13 列，不强行拉满宽屏空白；**严格 5 行**与左栏 1 标题 + 4 行字标等高，agent 与 session 合并进第 5 行而不是新增一行）。窄终端（`width - 22 < 24`）自动降级为 `composeCompact` 紧凑 4 行摘要版；`pullState` 缓存结构化的 `bannerInfo`，窗口 resize 或**目标三元组变化**时按新宽度/新目标重排。职责划分：`runtimeState.runtimeInfo()` 只提供**原始数据**（model/contextWindow/endpoint/原始 cwd/tools/skills/mcp，不含 `session`；`initWithConfig()` 阶段即调用 `loadMCPFromConfig()` 惰性实例化 `mcpToolsets`，保证首屏 `mcp` 计数真实准确），`service/gateway/client.go` 负责路径 `~` 缩写并拼上调用方传入的 `agentID` 与 `shortID(sessionID)` 产出 `StartupInfo(agentID, sessionID)`，label 排版与降级全部由 TUI（`banner.go` 的 `compose`/`composeCompact`）决定。
- **宽度度量：`ansi.StringWidth` / `lipgloss.Width`/`Height`，不要用 rune 数** —— 中文是 2 cell、`█`/`╭╮╰╯│─`/`⬝`/`→` 实测都是 1 cell，且度量函数对 ANSI 序列与宽字符都正确处理。凡是要按显示宽度对齐/补齐/截断的地方（横幅拼版、底部栏 gap）一律走这两个 API；截断用 `ansi.Truncate(s, w-1, "…")`（display-width-aware）。
- **运行态由 Gateway `sessionRoom` 与引擎 `runRegistry` 协同表达** — 当前会话运行态由 `sessionRoom` 的 `activeReqID`/`activeCancel` 表达，引擎侧 `runRegistry` 按 `requestID` 追踪所有并发在途轮次（ctx/requestID/retry 一次成对安装）；`RunTurn` 的 `defer runs.finish(ar)` 与提交协程收尾保证 panic 也能复位，spinner 不会永远转；`cancelRequested` 随 `activeRun` 对象回收，不存在跨轮泄漏。不要另加"紧贴 agentRunOnce"的 setRunning。
- **viewport 底部跟随** — 写入前取 `AtBottom()`（写入后内容变长，同一滚动位置会被误判成"不在底部"），`SetContent` 后在底才 `GotoBottom()`——用户上翻查看历史时不被打扰，回到底部后恢复跟随。鼠标滚轮由 `tea.MouseWheelMsg` 转发 viewport 处理。
- **自动重试策略（"配置层健康检查"语义）** — `service/engine/engineRun.go`：`defaultErrorMaxTimes=3` / `defaultErrorSleepGap=3s` 编译期常量，每轮 `RunTurn` 在局部维护失败计数（不跨轮）。归零条件：`agentRunOnce` 收到**任何带 Choices 的 Response 事件**（第一个 token 即归、含流式部分块）——能吐 token = key/端点/鉴权/本地网络全通，故障只剩传输层抖动，随机性强、重试期望为正，自动重试到成功为止；**零输出**失败（鉴权 401、连接拒绝、上下文超限 400）才是"配置有问题"，3 次耗尽写 `RecError` 交还用户。确定性中途失败（超时、内容过滤）会无限自动重试是刻意接受的代价，靠人盯着兜底，配套动作是把主模型 `httptimeout` 调大。退避用 `retrySleep` 按 200ms 分片轮询 `consumeCancelRequested`，ESC 可打断（打断后 `activeRun` 直接结束本轮），不再有不可中断的阻塞 sleep。
- **重试只重放干净 prompt** — 首次提交的 user 消息已由框架写入 session，重试传空串（`prompt = ""`），错误详情只进消息日志（`RecError`/`RecWarn`），不喂回模型；旧的 `AgentError`/`PartialOutput` 已随输入循环一起删除，失败轮的部分输出没有回灌路径（若将来要恢复"被中断的助手输出进历史"，正确机制是框架的 `WithPersistInterruptedAssistant`，代价是被打断的半句话永久进入历史并影响后续轮次）。
- **系统消息不带装饰符号** — 语义完全由颜色承载（红=错误、黄=警告、绿=成功、青=信息）。样式 helpers 现全部在 `service/tui/styles.go`（charmtone 调色板）：`errText`（ERROR 徽章 + 弱化正文）/`warnText`/`summaryText`（状态消息）与 `noticeXxx`（通知栏）**不带符号**；`userBlock` 的左竖线、`toolHeader` 的 `▸/▾`、`thinkingQuote` 的弱化竖线**是对话内容的视觉标记**（crush 同款），不算装饰符号。新增样式 helper 时必须遵守。语义命名（`errText` 等）比裸的 `colorText` 有价值，**刻意不合并**。状态消息与正文同签"**compose 阶段排完版、viewport 零改写**"契约（viewport SoftWrap=false 只横向裁切不换行）：`errText`/`warnText`/`summaryText` 宽度作参数（扣 `msgIndentW`），经 `wrapStatusText` 清洗（剥 ANSI、\r 归一、tab 展开——tab 测宽为 0 而终端展开到制表位，含 tab 行会"测量达标、实际超宽"越界）后按 `ansi.Wrap` 词级折行、超长无空格词回退按列硬折；`errText` 徽章只出首行、续行悬挂缩进 8 列；多行文本经 `colorLines` 逐行独立 SGR（成对 reset，防跨行串色）。
- **`(*e).Field` 风格** — 项目从包级全局变量重构为 `Engine`/`Tui` struct 时保留了 `(*e).Field` 这类指针解引用写法（旧代码里仍可见）。新代码直接写 `e.runtime.agentName` 即可；看到旧写法是历史原因，不必模仿。配置快照通过 `runtimeState.config`（`atomic.Pointer[config.Config]`）读写。

## Manual Memory (SQLite)

Persistent long-term memory using SQLite. **No background extractor** — every write is an explicit tool call by the main agent (search-before-store, on-the-spot writes, in-place maintenance). The main agent is the sole memory manager; Worker gets no memory tools.

### Architecture
- `service/engine/memory/sqlite.go` — factory: `memorysqlite.NewService(db, WithSoftDelete(true), WithMemoryLimit(100000), WithToolEnabled(memory.DeleteToolName, true))`. DSN enables WAL + `_busy_timeout=15000` + `_txlock=immediate`（写锁提到事务开头，避免延迟锁升级触发 SQLITE_BUSY 绕过 busy_timeout）. No extractor.
- `service/engine/assemble.go` — `buildMemoryService()`（在 `initWithConfig()` 里调用）创建服务，DB 路径 `<DataDir>/memory.db`，挂到 `runtimeState.memoryService`（`engineCore.go` 的字段，类型 `memory.Service`）
- `service/engine/assemble.go` — `newRunner()` 通过 `runner.WithMemoryService(r.memoryService)` 挂到 runner
- `service/engine/members.go` — `initMainAgentWith()` 把 `r.memoryService.Tools()`（`memory_search`/`memory_load`/`memory_add`/`memory_update`）append 进主 agent 的 `extraTools`；Worker 不拿记忆工具
- 无 preload：记忆以两条路进入模型——状态栏 `[MEMORY]` 双路召回（`status.go`，每次 BeforeModel 独立检索）与 agent 主动 `memory_search`
- `service/engine/prompt/runtime_protocol.md` — `# Memory` section: nothing is written automatically (no extractor; the memory tools are the only write path) and defines recall/tool discipline

### Key behaviors
- **Agent-managed writes**: main agent stores/corrects/deletes via `memory_add`/`memory_update`/`memory_delete` when it notices durable facts; `memory_clear` is not exposed (dangerous op)
- **Ambient recall**: `[MEMORY]` status-bar injection is a candidate hint, not a fact source (stated in the prompt)
- **Search**: keyword-based (BM25 + CJK gse segmentation). No embedder needed.
- **Soft delete**: rows are flagged, not erased; `memory_delete` works only because of the explicit `WithToolEnabled(memory.DeleteToolName, true)` in the factory

### Gotchas
- `buildMemoryService()` MUST run before `newRunner()` — the agent factory reads `r.memoryService.Tools()`; nil service skips tools (members.go 有 nil 守卫，但丢失记忆功能不会报错，排查时先看 `Start()`/`initWithConfig()` 是否失败)
- `NewSQLiteMemoryService` imports `memory` framework package only — no config/model dependency (no extractor model)
- Default memory limit: 100000 (`service/engine/memory/sqlite.go:WithMemoryLimit`)

## Context Management

HyperBot uses three complementary mechanisms to prevent context overflow:

### 1. Session Summarization (`service/engine/session/summarizer.go` + `service/engine/members.go`)
- `WithAddSessionSummary(true)` on the LLM agent enables async summary injection
- Summarizer triggers at `CheckTokenThreshold(0.70 * contextwindow)` via `WithContextThreshold`
- `WithSkipRecentContext` preserves the last complete interaction cycle (from last user message to tail) from being summarized — keeps current turn intact in prompt
- `WithToolResultFormatter` truncates tool results to 1000 runes (head 500 + tail 500) before entering summary model input — reduces noise, improves summary quality
- `WithSyncSummaryIntraRun(true)` enables synchronous summary refresh between LLM loop iterations in the same run — ensures compressed state is visible to next LLM call in long ReAct chains
- `WithSessionSummaryInjectionMode(SessionSummaryInjectionUser)` injects summary into user message instead of system message — keeps system prompt clean (SOP rules only), summary participates in normal window management
- Token counting uses `model/tiktoken` (BPE), configured via `summary.SetTokenCounter(counter)`
- Summary model is the same as main model; for DeepSeek reasoning models, the token counter falls back to `cl100k_base` (within ~4-7% of DeepSeek's actual count per empirical testing)
- If summaries fail silently (check `logs/agents/<agent-id>.log` for "summary worker failed"), session continues uncompressed → context grows unbounded → API errors
- Post-summary hook strips `<think>...</think>` tags from summary text
- `WithToolResultFormatter` affects summary input AND threshold token counting — the formatter truncates content before token estimation, so the effective threshold is based on truncated content, not original. This is intentional: summary model sees cleaner input and produces better state recovery
- `extractTokenThresholdMessage` includes `ReasoningContent` in calculation (previously dropped silently, causing delayed summarization for DeepSeek reasoning models)

### 2. Context Compaction (`service/engine/members.go` — `contextCompactionOptions`)
- `WithEnableContextCompaction(true)` enables deterministic tool result compression and the pre-LLM synchronous summary fallback (`maybeCompactContextBeforeLLM`) before each LLM call
- Pass 1 / Pass 2 thresholds scale by `modelConfig.ContextWindow` via `compactionTokenThresholds` so standard `<64KB` files stay intact in large windows without breaking prefix KV cache:
  - `≥500K` (e.g. `1M`): **Pass 1 = `32,768`**, **Pass 2 = `24,576`**
  - `128K–500K`: **Pass 1 = `24,576`**, **Pass 2 = `16,384`**
  - `≤64K` / fallback: **Pass 1 = `8,192`**, **Pass 2 = `8,192`**
- **Pass 1**: Historical tool results exceeding the Pass 1 budget (beyond current + `KeepRecentRequests` = 1) → replaced with `[elided]` placeholder
- **Pass 2**: Any tool result (including current request) exceeding the Pass 2 budget → head+tail truncation with `[...N chars truncated...]` marker
- Triggers pre-LLM sync fallback at 75% context window (`WithContextCompactionThresholdRatio(0.75)`)
- If still over threshold after compaction → sync `CreateSessionSummary` runs as fallback → request rebuilt

### 3. On-Demand Session (`service/engine/members.go`)
- `WithEnableOnDemandSession(false)` disables `session_load`/`session_search` injection by default (in ablation benchmarks, coding agents preferred `grep`/`read_file` with 0 `session_load` calls across standard multi-turn tasks, while Pass 2 recovery hints could trigger duplicate `session_load` amplification loops in single-turn bursts)

### Troubleshooting Context Overflow
- **Symptom**: API error "requested X tokens exceeds maximum Y" (X >> Y)
- **Check**: `logs/agents/<agent-id>.log` for "summary worker failed" — if present, summaries are failing
- **Verify**: `contextwindow` in config MUST be ≤ actual model limit (not larger, or threshold triggers too late)
- **Note**: tiktoken `cl100k_base` vs DeepSeek API token count differs ~4-7% (empirically verified) — not enough to explain large discrepancies
- **Root cause pattern**: first summary attempt fails → delta grows unbounded → all subsequent attempts also fail (cascade failure)
- **Fix**: keep Context Compaction enabled + lower `CheckTokenThresholdPercent` if needed

## Documentation Style

- README.md and README_en.md should be feature-focused and user-facing — highlight what the project does, not internal architecture or code organization
- Keep both language versions in sync when updating either one
