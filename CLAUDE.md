# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Build Commands

```bash
# Run directly（入口在 cmd/，根目录没有 main.go）
go run ./cmd

# Build script（必须在 cmd/ 目录运行，输出到 cmd/release/HyperBot）
cd cmd && ./build.sh

# Build manually
# 注意：go build ./cmd 会因输出名与 cmd/ 目录冲突失败，必须用 -o
go build -ldflags "-s -w" -buildvcs=false -o HyperBot ./cmd

# Cross-compile via Makefile
make linux-x64        # → release/linux-x64/HyperBot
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
cmd/main.go → boot.Boot() → service/engine + service/tui
    ├── boot/boot.go         (启动编排: NewTui(e) → goroutine{e.Init → e.AgentStart} → tui.Run())
    │
    ├── service/engine/      (业务核心: Engine struct 封装全部状态，经 EngineView 接口暴露给 TUI pull)
    │   ├── engineCore.go    (Engine struct、GetEngineService 工厂、AgentStart 主循环、newSessionID、重试策略常量)
    │   ├── init.go          (newRunner: 双具名 agent 工厂 + inprocess.Service + taskrun 工具集；refresh 每回合重建配置/技能/Worker)
    │   ├── members.go       (主 agent 与 Worker 的共享装配路径: agentRole/buildAgent/initMainAgent/initWorker)
    │   ├── flight.go        ([IN-FLIGHT] 在途 task run 摘要，注入主 agent 状态栏——派发后的 pull 式通知)
    │   ├── engineRun.go     (agentRunIteratively 输入循环 /exit /new ESC；agentRunOnce 事件流消费；turnCode/turnResult)
    │   ├── uistate.go       (EngineView 的引擎侧读契约: wire schema + pull getter + SubmitInput/Interrupt)
    │   ├── engineState.go   (可观察状态内部写侧: 记录写入/emitChoice/槽位 setter + turn 生命周期 + retry 锁入口)
    │   ├── agent/           (base.go LLMAgent 装配，内含按 APIType 选模型的分支; status.go 状态栏注入逻辑 + Display/FlightReporter 接口; callbacks.go 全部框架回调的统一注册点)
    │   ├── config/          (config.go Config 结构+LoadConfig; mcp.go SSE/streamable_http+stdin MCP 配置; template.go embed)
    │   ├── memory/          (sqlite.go SQLite 记忆服务工厂)
    │   ├── models/          (openai.go/anthropic.go 模型适配器，DeepSeek 变体自动检测)
    │   ├── observability/   (observability.go ObserverService 接口 + langfuse.go Langfuse trace 启停/收尾)
    │   ├── prompt/          (systemprompt.md + workerprompt.md embedFS)
    │   ├── session/         (memSessionService.go 摘要会话; summarizer.go; prompt/ 摘要模板)
    │   └── tools/
    │       ├── functions/   (file.go, filesystem.go, view.go, todo.go 给 LLM 的文件/文件系统/图片/清单工具; jsonmapper.go 参数映射登记)
    │       └── toolsets/    (mcp.go SSE/streamable_http/stdin MCP; localexec/ 命令执行 5 工具)
    │
    ├── service/tui/         (bubbletea v2 界面，风格延续 charm 生态 demo)
    │   ├── tui.go           (主 model：TUI 结构体 + NewTui/Init/Update/View/Run，文件顶部有全包文件布局图)
    │   ├── model.go         (跨界 wire JSON 形状 + frameMsg/pullSkipMsg——demo 的 model/model.go 同位物)
    │   ├── engine.go        (引擎交互单一出入口：EngineView 接口 + fetchXxx/submitInput/interrupt——grep "t.engine" 只命中此文件)
    │   ├── pull.go          (拉取订阅：pullInterval/composeInterval、pullState、pullCmd/pullOnce)
    │   ├── frame.go         (帧落地：applyFrame/applyViewText/componentWidth/wrapViewText)
    │   ├── handler.go       (keyMsgHandler: 终态等键/浮层/enter 提交/esc 中断/ctrl+k)
    │   ├── component.go     (NewPrettyTextArea/NewPrettyViewport、recalcComponentSize、draw 拼版、帮助浮层 Compositor)
    │   ├── render.go        (composeView 记录重放状态机、boundaryViews 边界记录分发表 + slashView/warnView/errView/summaryView 扁平具名函数、toolBuf、newGlamourRenderer/renderMarkdownMain/renderMarkdownUser、renderBody、renderThinking、renderNotice/composeHint/renderFatal、crush 风格 markdownStyle)
    │   ├── styles.go        (Charmtone 调色板 + 消息样式：userBar/msgIndent/thinkingQuote/errorTag/toolHeader/wrapStatusText+colorLines——对齐 crush 的消息视觉语言，状态消息宽度感知折行)
    │   ├── banner.go        (启动横幅：三段拼版、lipgloss/ansi 宽度度量)
    │   ├── helps.go         (帮助浮层 items/选中/refreshItems)
    │   ├── bottom.go        (底部单行栏：spinner + gap + notice，notice 的唯一持有者)
    │   ├── spinner.go       (圆点滑窗 spinner: 8 实心点沿 12 格轨道循环 + 输入框边框紫渐变色相往返)
    │   └── render_test.go   (渲染/按键/pull 的单测，fakeEngine 桩)
    │
    └── utils/               (pretty 包已删除——文本样式全部收进 service/tui/styles.go)
```

### Key Design Patterns

**UI Layout**（bubbletea v2 + lipgloss，无 tview）：整屏 = `viewport`(消息区，占剩余高度) + TodoBar(0 到 N 行动态渲染文本，无清单时不占行) + `textarea`(圆角边框色 62、动态高度 1→5) + `bottom`(单行：spinner + gap + notice，notice 由 bottom 唯一持有)，两侧各 2 列 padding；帮助浮层用 lipgloss `Compositor` 居中叠加(z=1)。**消息渲染对齐 crush**（charmtone 调色板）：用户消息 = primary(#6B50FF) 左竖线 + markdown；助手块统一左缩进 2、无前缀符号；**思考块与工具块默认折叠**（`collapse.go`）——思考块 = `▸ Thinking · N chars`，工具行 = `▸ 工具名 参数摘要`（▸ 点击提示、工具名 info 蓝 / 参数 muted；不做 ✓/✗ 状态判定——框架无结构化错误位，文本启发式只会误报），点击头部展开全文（▾），块 ID 由记录序号稳定生成；展开态思考正文 = 弱化左竖线引用盒；错误 = ` ERROR ` 红底徽章 + 弱化正文；容器宽 cap 180 列（代码/diff/表格与工具块用足 180，纯散文/思考/状态文本保持 120 列可读行宽）；块间空行分隔。渲染线程模型：**pull 链（tea.Tick 订阅）**——`pullCmd` 到点后在 cmd 的 goroutine 上拉引擎状态、做重活（全量重组 + glamour），产出 **frameMsg**（Elm 消息通道，不用 program.Send），`applyFrame` 处理完返回下一个 `pullCmd` 续链（与 spinner 的 Tick 续链同构）。帧**不做去重**：重复帧的脏活框架做（renderer flush 的 viewEquals 整帧短路 + cell 级双缓冲 diff）；`applyFrame` 的逐字段比较是真正的防线——view/todo/notice 未变时不触碰 viewport、不做布局重算。事件循环只收轻量帧与终端事件——按键永不被渲染阻塞；v2 里 Update 与 View 在 eventLoop 上串行执行，model 字段单写者即安全。按键：enter 提交（`SubmitInput` 失败保留输入）、shift+enter/ctrl+j 换行（textarea 的 InsertNewline 必须显式改绑，默认绑裸 enter）、esc 关浮层→运行中中断、ctrl+k 浮层开关、ctrl+c 退出。终态：帧带 fatal → waitKey=true（init 错误）渲染上屏、任意键退出；waitKey=false（/exit，无告别语）直接 `tea.Quit`。

高度分配（`recalcComponentSize`）：`viewport` = 总高 - `ta.View()` 高(含边框,动态 1→5 行) - bottom 1 行 - todo 行数(`lipgloss.Height`)，最小 1；无清单时 todo 不占行（`draw` 里空串不进 JoinVertical）。

**Startup Flow**: `main()` → `boot.Boot()`:
- `tui.NewTui(e)` — 轻量构造（只装配子组件，不触盘、不阻塞），`*Engine` 经 `EngineView` 接口注入
- `go func() { e.Init(); e.AgentStart() }()` — **必须在 goroutine 里执行**：init 序列（`preCheckLoad` → `newRunner`）的错误路径会 `parkWithFatal`（置终态 + `select{}` 永久驻留），靠 TUI 的 pull 链观察到 fatal 后渲染并停止。同步执行会在 `tui.Run()` 之前把 goroutine 永久卡死（首启无配置、配置错误、sqlite 初始化失败时白屏）
- `tui.Run()` — 主 goroutine 上跑 `tea.Program.Run()`，阻塞到 `tea.Quit`（终态 waitKey→任意键 / ctrl+c）；pull 链由 `Init()` 返回的 `pullCmd` 起链，纯 cmd 续链、不依赖 program 引用

**Agent Creation Flow**: `GetEngineService()` runs `preCheckLoad()`: redirects framework logs to `hyperbot.log`, loads/creates `hyperbot.yaml` and `skills/` folder, replaces `{{OSTYPE}}`, `{{HOME}}` and other placeholders in system prompt (`{{DATE}}`/`{{CWD}}` removed — now provided by the status bar), inits memory/session services, calls `loadSkills()` (populates `HelpItemsJSON`), then `newRunner()` registers an agent factory that builds the LLMAgent based on `APIType`. All init progress/error messages go to the message log (`Records`).

**Agent Status Bar**: （**这里的 "Status Bar" 指注入 LLM prompt 的 `[STATUS]` 文本行，与 TUI 界面无关；TUI 顶部曾有的装饰性状态栏已移除，两者不要混淆。**）`service/engine/agent/status.go`（注入逻辑）+ `agent/callbacks.go`（注册点 `MainCallbacks`）— appends a system status line (TIMENOW/CWD/MEMORY) to the **tail** of every LLM request via `llmagent.WithModelCallbacks`, assembled in `members.go` (`buildAgent`), which is why it covers both APITypes. Constraints: ① append at tail, never prepend — the status changes every call, a head position breaks automatic prefix caching (measured: 95-99% hit at tail vs 0 at head); ② requires `openai.WithOptimizeForCache(false)` in `service/engine/models/openai.go` — otherwise the framework reorders trailing system messages to the front, defeating the cache; ③ `{{DATE}}`/`{{CWD}}` were removed from `systemprompt.md`/`init.go` since the status bar overlaps them. The status never enters session/history, so summaries and compaction are unaffected. **Todo injection**: the same callback also appends `functionTools.TodoStatusBar(ctx)` — it fetches the invocation via `agent.InvocationFromContext(ctx)` (BeforeModel ctx carries it, `llmflow.go` `withInvocationContextIfMissing`), reads the checklist with the framework's public `todo.GetTodos(inv.Session, inv.Branch)` (same key `temp:todos[:branch]` as todo_write), and renders a vertical summary with every element on its own line: a `[TODO]` header line, one `◐ in-progress` line, one `☐ pending` line per item, and a trailing `(N more · N done)` count line; pending capped at 8 items. **The exact same string is also pushed to the UI** via `Display.SetTodoText(...)` so `TodoBar` can show it — `todo.go` is untouched and there is only one renderer. `Display` is a 1-method interface declared inside the `agent` package, and `members.go` passes `e` straight into `agent.MainCallbacks` at the assembly site (non-interactive callers pass `nil`, which still injects into the prompt but skips the UI push). **The display must be called even when the string is empty** — `todo_write` auto-clears the list when all items are completed, at which point `TodoStatusBar` returns `""`, and TodoBar relies on that empty push to `ResizeItem` its height back to 0. Empty when no checklist → nothing appended to the prompt. Checklist changes only affect the tail message, so prefix caching stays intact; takes effect on the very next LLM hop after todo_write runs, and survives compaction (which only trims history, not session state). **Memory injection (`[MEMORY]`)**: `status.go` 每次 BeforeModel 独立执行双路召回，不保存轮内状态：`[USER]` 使用当前轮完整用户输入，`[REASONING]` 收集当前轮所有 assistant 的 `ReasoningContent`，恢复时间序后取尾部最多五个完整句子（UAX #29 分句）；无 reasoning 时不查第二路，也不用 content 兜底，采样不跨当前 user 边界。两路各取前 5 条（阈值 0.03），按 ID 去重且用户路优先，总注入最多 10 条。每条以候选语气展示，百分比在各自渠道内归一化、跨渠道不比较；单条正文完整注入，不做长度截断。成功零命中显示 `0 hits`，检索失败静默降级并记录日志；日志包含两路 query、注入 ID 和原始分，块头不带机制版本。查询、分句、去重和渲染均有单测（`status_test.go`）。

**Adding Function Tools**: create function → wrap with `function.NewFunctionTool()` → register in `Get*Tools()` (e.g. `GetFileSystemTools`) → assembled in `members.go` (`initMainAgent`/`initWorker` 的 `buildAgent`). Missing registration means the tool silently won't appear.

**Framework Built-in Tool (todo_write)**: 框架自带工具（`tool/todo`），封装在 `service/engine/tools/functions/todo.go`：任务清单写进 session state（`temp:todos[:branch]`，按 invocation branch 分键隔离），每次调用整份替换；由 `members.go` 的 `initMainAgent` 并入主 agent 的 `extraTools`（**不进 `builtinTools`**——Worker 不持有计划权，见 taskrun 拓扑）；使用说明由 `{{TODO_PROMPT}}` 占位符注入 `prompt/systemprompt.md`，内容取 `todo.DefaultToolPrompt`（随框架版本走，不硬编码）。渲染字段在 `jsonmapper.go` 用常量 `todoWriteToolName` 注册，只显示 `message`（避免整份清单 JSON 刷屏）。**注意**：框架还有个 `await_user_reply`（`tool/awaitreply`）追问路由工具，**本项目未启用**——主 agent 与 Worker 分属不同 session，"子 agent 追问后直达"需要先把 Worker 事件回传主循环（见 Input multiplexing 的 TriggerCh 计划），届时再考虑。

**Dialog Loop**: `Engine.agentRunIteratively()` manages user input:
- `/exit` → terminate
- `/new` → reset session + TUI clear（TUI 先 NewConversation 再 ClearRecords；屏幕历史与展开态一起重置）
- `ESC` → cancel current agent response via `context.WithCancel`
- text → invoke `agentRunOnce()`
- error → 退避 `errorSleepGap` 后自动重试，连续 `errorMaxTimes` 次后放弃并把控制权交还用户（`Code` 保持 `Error`，由 `agentRunIteratively` 的 `errorStreak < errorMaxTimes` 判定转入 `else` 兜底分支等输入）

- **`turnCode` 的六个值与 `Startup` 的作用** — `Startup=0`（程序启动，尚未有任何一轮对话）、`New=1`（用户敲 `/new`）、`Int=2`（ESC 中断）、`Error=3`、`Exit=4`、`Continue=5`。承载它的结构体是 `turnInfo`（曾名 `turnResult`）。`AgentStart` 的**初始** `MsgContext` 用 `Startup` 而不是 `New`：刚启动时不存在"上一轮对话"，推一条"新对话已开始"到 NoticeBar 是噪音，此时显示 `ctrl+k for help` 更有用；`New` 只留给用户真的敲 `/new` 的场合。`Startup` **永远不会被 `agentRunIteratively` 返回**，只作为初始值存在——这也让它成为**启动横幅的唯一挂载点**（`agentRunIteratively` 顶部 `if Code == Startup { ShowStartupBanner(...) }`），横幅因此必然只打印一次。刻意取 `0` 是为了让 `turnInfo` 的零值就是它——未显式设置 `Code` 时会落到最安静、最安全的默认行为（不推通知、不打横幅、走 `else` 兜底等用户输入）。这也正是"Error 优先 + else 兜底"那个结构的收益兑现：**新增一个 turnCode 不需要在任何条件里登记**，它会自动落到"等用户输入"这条安全路径上；若仍用旧的 `New || Continue || Int` 列举写法，新增 code 会两个分支都不进、导致循环体空转 100% CPU。

**Note**: `/flush` no longer exists — since commit c1d966e the runner reloads config/skills/tools automatically on every run (`reload()` in the agent factory). Session history is preserved because `reload()` never rebuilds the session service.

**Streaming Events**: `Engine.agentRunOnce()` calls `runner.Run()` and consumes an event stream. Messages render with:
- Reasoning content: yellow dim text (suppressible via `show_reasoning: false`)
- Tool calls/results: collapsed by default via `toolBlock` — `▸ 工具名 参数摘要` 头部行（▸ 点击提示、工具名 info 蓝 Malibu、参数 muted），点击头部展开完整 `toolView`（参数区/结果区竖线、diff、代码块）。不做 ✓/✗ 状态判定：框架把工具错误直接写成 Content、没有结构化错误位，文本枚举必然误报；结果内容展开后可见。对齐 crush 的 toolHeader 视觉；折叠态每行必须按本轮宽度截断，不能靠终端折行（点击命中依赖行号）。

**LocalExec ToolSet**: Built-in 5-tool system for command lifecycle（工具集名为空时框架不加前缀，统一使用 `command_*` 小写 `snake_case`）:
| Tool | Purpose |
|------|---------|
| `command_run` | Execute a command; blocks up to 20s — returns Status/ExitCode/Output inline if it finishes, otherwise switches to background and returns the command ID |
| `command_status` | Query status; `WaitSeconds` blocks until done or timeout (每秒轮询，完成即返回) |
| `command_output` | Get stdout or stderr of a command |
| `command_intervene` | Write to stdin or send signals |
| `command_kill` | Force terminate |

`command_run` 与 `command_output` 的输出体量不可控，超过 `inlineMaxBytes`（64KB，定义在 `localexec/tooloutput.go`）就整份落盘到 `<exeDir>/output/tool-outputs/`，只内联头部 2KB 预览，并在结果里附 `OutputFile`/`TotalBytes`/`Note`，引导 agent 用 `read_file`（靠 `NextOffset` 分页）或 `grep` 取用完整内容。落盘是「成功交付」而不是失败，所以走正常返回值、不走 error——否则调用方的 `if err != nil` 会把整个结果 map 连同文件路径一起丢掉。落盘文件名是 `<id>.<创建时间戳>.<seq>.output`（`20060102-150405` + 进程内自增序号）：时间戳供 GC 判新旧——落盘文件是 `deliver` 一次性写完的快照、写完不再改动，所以创建时间就是全部信息，不必 stat mtime；seq 兜住同一秒内的多次落盘，因为同一 job 会被反复取用（run 落一次、output 查 stdout/stderr 又各落一次），只用 id 命名会让后一次悄悄覆盖前一次。GC 对解析不出时间戳的名字一律跳过，宁可漏删不可误删。这套机制只有 localexec 用，所以是包内私有而非独立包；`functions/file.go` 只需要其中的 rune 边界裁剪，自带一份 `trimPartialRune`。

工具用法不写进 `systemprompt.md`——参数形状与跨工具引用都由 `tools.go` 的 `function.WithDescription` 和 jsonschema tag 承载（描述跟着工具走，Worker 复用时也带得上）。prompt 的 `# Command Execution` 只保留正向的工具名事实（`command_run`/`grep`），负向枚举（"没有 Bash 工具"之类）不写——工具清单本身在每次请求里，幻觉调用最多自纠一轮；执行协议、OS 选型指导、输出规范、重试纪律等约束/指导段已按"只留角色定义与必要性提示"的宗旨整体删除。

**TaskRun 后台任务（主 agent / Worker 双 agent 拓扑，仿 HackerTeam）**: cron agent 已淘汰删除（定时自主运行基本无人使用；robfig/cron 依赖一并移除，磁盘上的旧 `cronagent.json` 存档不主动清理）。替代机制是框架 `agent/taskrun` 三件套：
- **装配**（`init.go` `newRunner`）：runner 注册两个具名 agent——主 agent（默认名 = Agentname，工厂走 `refresh()` + `initMainAgent`）和 `Worker`（`runner.WithAgentFactory(workerAgentName, ...)`，工厂只做 `e.worker.Load()` 原子读）；随后 `inprocess.NewService(Runner)` + `service.Start(context.Background())`（**不能挂 turn 的 ctx**：turn 结束不该杀掉还在跑的 run）+ `taskrun.NewTools(service, WithDefaultAgentName(\"Worker\"), WithSessionService(SessionService_p))`（打开 read_task_run_transcript）。`refresh()` 返回 error（签名已改）：worker 构造失败由工厂转发给 runner，走错误预算而非 parkWithFatal。
- **Worker 原子发布**：worker 实例在 `refresh`（主 goroutine）里构造并 `e.worker.Store(worker)`；并发 spawn 只做原子读，不会重复 reload 配置/刷新 MCP。`releaseRuntime` 里 `worker.Store(nil)`——flush 间隙的 spawn 得到 "worker is not initialized" 而非引用旧一代资产。
- **角色差异**（`members.go`，agentRole/buildAgent 共享装配路径）：主/Worker 共用模型参数、builtinTools（fileops+filesystem）、localexec/MCP 工具集、技能库、压缩策略；主 agent 专属 = 记忆工具 + todo_write + taskrun 六工具（`extraTools`），Worker 零专属。**todo_write 不在 builtinTools**（计划只由主 agent 持有）。拓扑契约由 `agent_topology_test.go` 锁定：共享执行工具、主独有状态/调度工具、Worker 无多余工具。
- **状态栏分工**（注入逻辑在 `agent/status.go`，注册统一在 `agent/callbacks.go`）：主 agent 用 `MainCallbacks(display, flight, clamp, enqueueView)`——base/todo/记忆/在途任务全开，`enqueueView` 非 nil 时另注册 view_image 的 AfterTool 回调；Worker 用 `WorkerCallbacks(clamp)`——只有基础状态栏。`WithModelCallbacks`/`WithToolCallbacks` 都是整体覆盖语义，两类回调必须在 callbacks.go 一次装齐，不在装配点零散追加。`FlightReporter` 接口（`AppendFlightStatus`）由 Engine 在 `flight.go` 实现：按当前 invocation session 过滤 `taskService.List`，`[IN-FLIGHT]` 行注入状态栏尾部（/new 后旧 run 不再出现）。这是**pull 式通知**——无 Observer、无事件循环，每次模型调用前查一次；在途 run 由模型经 `[IN-FLIGHT]` 自行察觉并用 get/wait/cancel 处理。prompt 侧由 `# Status Block` 段落集中说明四类注入（[STATUS]/[TODO]/[MEMORY]/[IN-FLIGHT]）的含义与性质（每次调用重生成、不进 session 历史），Background Task Runs / Memory / Task Planning 各段只交叉引用不再内嵌解释——新增注入项时 Status Block 段与对应段落各加一行即可。
- **生命周期顺序**：`Shutdown` 与 `releaseRuntime` 都是 taskService 最先关（取消并等待在跑 Worker——它们还在用 MCP/localexec），再 Runner、再工具集。
- **Worker 提示词** `prompt/workerprompt.md`：三条角色 bullet——不能追问（brief 不完整时做能做的并在报告里说明缺什么）、command_run 作业表与 dispatcher 共享、最终 assistant 消息即 run result；环境块占位符与主 prompt 共用 `applyPromptPlaceholders`（assemble.go，已抽公共函数）。`systemprompt.md` 的 `# Background Task Runs` 节只保留 taskrun 机制说明（async 优先、task 文本即完整 brief、[IN-FLIGHT] 提示）。TUI 渲染字段在 `tools/parammapper.go` 的 `injectTaskRunMapper` 注册（start/list/get/wait/cancel/transcript 六工具，裸名无前缀）。
- **run 持久化**：inprocess 默认 MemoryStore，run 记录进程内有效（重启即失，无 stale 清理需求）；Worker 的完整 transcript 落在 child session（SQLite session.db，`/resume` 可见）。
- **后续方向**：Worker 完成事件回传主循环（`engineRun.go` 的 `agentLoop` select 加 TriggerCh 分支——Input multiplexing 条目里已有设计）是下一步；届时 `await_user_reply` 直达路由才有启用条件。

**MCP Integration**: Configured via `hyperbot.yaml` with support for `sse` and `streamable_http` transport types. Also supports stdin-based MCP via `stdin_mcp` config. 每个可配 `timeout` 字段（单位/秒，沿用 `httptimeout` 惯例，`<=0` 落默认值 `defaultMCPTimeout = 2min`，定义在 `toolsets/mcp.go`）——框架的 `createTimeoutContext` 把超时包在**每次 CallTool 上**（不是连接超时），所以这个值决定单次工具调用上限；长分析型 server（REA 类）务必调大。ESC 打断不受影响：取消在父 ctx 上传播，`context.Canceled` 与超时的 `DeadlineExceeded` 是两条路。两个已知行为：框架的 `WithSessionReconnect` 刻意排除超时（连接失败才重连），超时不会触发重连副作用；`toolsets/mcp.go` 用 `friendlyToolSet` 装饰器把超时错误改写成带时长与出路的文本（「retrying the same call will time out again: use a narrower task, or raise the 'timeout' field」）——框架把工具错误的 `err.Error()` 原文回给模型，裸的 `context deadline exceeded` 只会引来无意义重试。装饰器转发 `ToolMetadata`（`tool.MetadataOf(inner)`，mcpTool 实现了 MetadataProvider，不转发会让框架断言拿到零值元数据），不转发 StreamableCall（mcpTool 无流式形态）。改框架错误文本不可行：无 replace 指令，trpc-agent-go 是远端 pinned 依赖，装饰器是 HyperBot 侧唯一的拦截点。

**Session Memory**: `InMemorySessionService` is stored in `(*e).SessionService_p` (Engine struct). `reload()` (called from the agent factory on every run) refreshes config/tools/skills without touching the session service, so conversation history always survives. If adding a new reload step, keep it before the factory builds the agent.

**Session Summarization**: `service/engine/session/summarizer.go` — token + time thresholds via `WithChecksAny`, plus `WithSkipRecent`, `WithToolResultFormatter`, `WithSyncSummaryIntraRun`, and `WithSessionSummaryInjectionMode(SessionSummaryInjectionUser)`. Requires `session.NewMemorySessionService` with summarizer AND `llmagent.WithAddSessionSummary(true)`. Key gotchas: `contextwindow` in hyperbot.yaml MUST match the actual API provider limit; `WithToolResultFormatter` truncates tool results before token estimation, affecting both summary input and threshold counting. See Context Management section for full details.

**Deployed Config**: User config lives in `<cwd>/.hyperbot/hyperbot.yaml` (the working directory where the binary runs). On the author's machine this is `C:\Users\<user>\OneDrive - ...\应用\hyperbot\.hyperbot\`, but it varies by platform. The repo's `.hyperbot/` is for development only.

## Configuration

Auto-generated to `hyperbot.yaml` on first run. Supports:
- User ID (auto-generated UUID)
- Model config (model name, base URL, API key, API type: `openai` or `anthropic`)
- `anthropicAuthHeaderTransfer` (bool): if `true`, uses `Authorization: Bearer <apikey>` header instead of default `X-Api-Key` — for proxies/gateways that require Bearer auth
- `contextwindow` (int): context window size in tokens, MUST be ≤ actual model limit
- `maxtokens` (int): max generation tokens per request, default 25600 (`config.Model.MaxTokens`, wired into `model.GenerationConfig.MaxTokens` via `WithGenerationConfig` in `service/engine/init.go`; safe for Claude 4.x floor 32k and DeepSeek 64k — Claude 3.5 and older cap at 8192)
- `show_reasoning` (bool): display reasoning/thinking content
- `vision` (bool): 仅多模态模型开启；为 true 时主 agent 注册 `view_image` 工具（Worker 不注册），模型可按路径读取本地图片（原始 ≤32MB，自动压缩到 base64 ≤2MB、长边 ≤2000），图片经 steer 队列作为 user 消息送回同一轮 run；默认 `false`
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
- **trpc-agent-go** v1.12.0: Agent framework core（正式版 tag；session/summary 摘要机制在 v1.11 有重构，改动前对比两版行为）
- **trpc-agent-go/model/anthropic** v1.12.0: Anthropic model adapter（独立子模块，须单独升级）
- **trpc-agent-go/model/tiktoken** v1.12.0: Tiktoken-based token counter (replaces SimpleTokenCounter default)
- **trpc-mcp-go** v0.0.18: MCP tool protocol support（独立于 agent-go 版本，可单独升降）
- **openai-go** v1.12.0: OpenAI API SDK
- **anthropic-sdk-go** v1.66.0: Anthropic API SDK
- **zap** v1.28.0: Logging
- **otiai10/copy** v1.14.1: Cross-device file/directory copy for copy_path and move_path tools

## Notes

- Go 1.26.4+ required
- Tests: `service/engine/uistate_test.go`（引擎 wire 契约）+ `service/engine/agent_topology_test.go`（双 agent 工具拓扑）+ `service/engine/agent/status_test.go`（记忆注入纯函数：完整用户查询/reasoning 尾部五句/不跨轮/无 content 兜底/双路独立归一化/跨路去重/长正文完整注入）+ `service/tui/render_test.go`（渲染/按键/pull，fakeEngine 桩）
- Skills are loaded from `skills/` directory in Knowledge-Only mode (commands go through LocalExec)
- Framework logs are redirected to `hyperbot.log` to avoid TUI interference
- **Langfuse 可观测性（`service/engine/observability/`）** — `ObserverService` 接口 + langfuse 实现，装在 `Engine.Init`（flush 之后、setBootState 之前）。三条硬约束：① **`langfuse.Start` 每进程只能调一次**——框架对已存在的 SDK provider 走 `RegisterSpanProcessor` 追加分支，二次调用所有 span 双份导出，所以刻意不进 `flush()` 重建链（改配置需重启）；② **`otel.SetErrorHandler` 必须设**（`langfuse.go` Start 里已设）——OTel 默认错误 handler 自建 `log.New(os.Stderr)`，bootstrap 的 `stdlog.SetOutput` 重定向拦不住它，alt-screen 下后台导出持续失败会撕碎 TUI，已导流进框架 `log.Default`（= hyperbot.log）；③ **`Stop` 自带 5s 超时**——收尾是同步上传（OTLP client 10s 请求超时 × retry 退避），无 deadline 会挂住 `/exit`；且 ctx 必须新鲜，不能传已取消的 turn ctx。`Shutdown` 里 ob 排在 taskService/runner/MCP 之后（在跑 Worker 的 span 先 End，尾批 flush 才完整）。Init 三分支各推一条 notice：未知 service → warning、Start 失败 → warning（软失败不 `parkWithFatal`：观测后端不可用不阻断聊天）、成功 → success（注意 `Start` 成功 ≠ 后端可达，启动路径无网络 I/O，导出失败只进 hyperbot.log）。yaml 非空字段转 `Option`、框架内部先读 env 再应用 opts——"yaml 优先、env 兜底"无需合并逻辑。
- **帮助浮层动态项** — 默认项（ctrl+k、/new、/exit）在 `helps.refresh()` 里写死（`service/tui/helps.go`），技能项每次打开浮层时从引擎 `HelpItemsJSON()` 拉取（`loadSkills` 随时可能重建列表）。浮层样式延续 charm demo：居中圆角盒（色 62）、上下选择、enter 把指令插入输入框。
- **embedFS case sensitivity** - `//go:embed` + `ReadFile` paths are case-sensitive on Linux. File named `systemprompt.md` but code reading `systemPrompt.md` silently returns empty string (error ignored with `_`). Always match exact file name case between `go:embed` glob patterns and `ReadFile` calls.
- **`model/anthropic` 子模块版本对齐** — 根模块与 `model/anthropic` 子模块在 go.mod 中独立锁版本，升级根模块不会带上子模块修复。DeepSeek anthropic 端点要求 object schema 的 properties 非 null；无参 MCP 工具在旧版（v1.11.2 及更早）下序列化为 `"properties":null` 导致 400。升级时必须显式同时升级两者到含修复版本（#2501，commit cdaece75；现锁 `v1.12.0` 正式版）
- **Skills identity contamination** - The deployed `skills/` folder (`~/.hyperbot/skills/`) contains OpenClaw skill files (self-improving-agent, find-skills, etc.) that reference "OpenClaw", "Claude Code", "clawdhub". When loaded via `llmagent.WithSkills()`, these contaminate the agent's identity. Use only HyperBot-specific skills or keep the folder empty.
- **[MEMORY] 验证口径** — 每跳日志记录两路 query、各渠道注入数量、记忆 ID 与原始分；用真实会话重放比较召回结果，不凭 agent 内省判断效果。查询采样、跨轮边界、跨渠道去重和相对分均锁进 `status_test.go`。
- **bracketed paste** - bubbletea v2 默认启用 bracketed paste，终端粘贴的整段文本（含换行）以 `tea.PasteMsg` 到达，`Update` 里转发给 textarea 处理。
- **Input multiplexing (inputCh)** - 引擎字段 `inputCh`（**unbuffered**），TUI 侧 enter 提交走 `Engine.SubmitInput(line)`（内部 select-default）：引擎忙（无人接收）时返回 false，TUI **不清空输入框**（`ta.Reset()` 只在投递成功时执行），用户输入永不丢失、事件循环永不阻塞。引擎循环用 `select { case userPrompt = <-e.inputCh: }` 读取（`service/engine/engineRun.go`）。select 是扩展点——计划任务结果回传（schedule agent）将在 select 上加 TriggerCh 分支 + 前置 DrainPending 检查。agent 运行期间用户敲 enter：投递失败内容保留，Shift+Enter/Ctrl+J 仍可换行、Ctrl+K 帮助仍可用。
- **Go RE2 regex in tool descriptions** - 在给 agent 暴露正则的 tool 中，jsonschema description 必须写明 RE2 限制：`(?s)` 让 `.` 匹配换行、`(?m)` 让 `^`/`$` 匹配行边界、不支持 lookahead/lookbehind/backreference。参考 `service/engine/tools/functions/file.go` 中 `Grep`（`grep`）的 description。
- **copy_path/move_path tools use otiai10/copy** - `service/engine/tools/functions/filesystem.go` 的 `CopyPath` 和 `MovePath` 跨设备移动使用 `github.com/otiai10/copy`（不区分文件/目录）。`MovePath` 同设备优先 `os.Rename`（快速+原子），跨设备走 `os.RemoveAll(dst)` → `copy.Copy` → `os.RemoveAll(src)`（先删目标避免合并语义）。
- **edit_file ReplaceAll semantics** - `ReplaceAll=false`（默认）是安全检查：多处匹配时报错拒绝替换，而非只替换第一处。`ReplaceAll=true` 才执行全量替换。修改时不要移除 `len(Indexes) > 1` 的检查。
- **strings.Index loop pattern** - 在 `Now[offset:]` 上循环搜索时，`offset += idx` 定位到匹配起点后，必须再 `offset += len(matched)` 跳过已匹配内容，否则同一位置重复匹配导致死循环。
- **Tool call 后 agent 停止输出** - 如果 `hyperbot.log` 无 error，且对 agent 说"继续"能恢复对话，说明是模型侧在 tool result 后概率性预测了 stop token，不是框架 bug。不需要迁就式修改。
- **`models.Openai()` / `models.Anthropic()` are the canonical model constructors** — `service/engine/session/summarizer.go` and agent creation use these two functions. They handle DeepSeek variant detection, reasoning backfill, and API auth. When creating a new model instance from config, call these instead of manually assembling openai/anthropic options.
- **APIType dispatch duplicated 4×** — `service/engine/agent/base.go`、`service/engine/session/summarizer.go`、`service/engine/memory/sqlite.go`、`service/engine/models/*` 各有一份 `if APIType == "openai" ... else if "anthropic"` 分支。新增 provider 类型必须同步改这 4 处，否则 agent 会静默使用 nil summary/memory model。
- **ANSI 直出，无标签转义层** — bubbletea 渲染器本身就是 ANSI 消费者：glamour/lipgloss 的输出直接进 viewport，不存在 `TranslateANSI`/`tview.Escape`/`[-:-:-]` 补标签那一族 hack。来自框架或 LLM 的纯文本里的 `[TODO]`、`[urgent]` 都是字面量，不会被吞。
- **Tool response content must be skipped in content rendering** — `NewToolMessage` stores tool result in `Content` field alongside `Role="tool"`. Both stream and non-stream content paths check `Role != "tool"` to prevent tool JSON from leaking through the main content renderer. Without this, tool results appear as raw JSON in body text while also being formatted via `TToolResult`.
- **Multi-tool results handled in `engineRun.go`** — Framework merges parallel tool results into a single `tool.response` event with N Choices. `agentRunOnce` detects `ObjectTypeToolResponse` and iterates ALL Choices (not just `Choices[0]`), ensuring every result is rendered.
- **Glamour markdown rendering** — 正文渲染（`renderBody`，`service/tui/render.go`）：**crush 风格自定义 `ansi.StyleConfig`**（`markdownStyle()`：正文 Smoke、标题 Malibu 加粗、H1 是 primary 底徽章、行内代码 Sriracha-on-Char、代码块 Char 底 + Chroma 语法色），替换 glamour 的 "dark" 预设——预设配色与消息视觉语言不搭。`newGlamourRenderer` 每次按宽度直建渲染器（构建 ~28µs，不缓存）：main（助手正文）与 user（用户输入，`WithPreservedNewLines`——用户文本在 textarea 手打，保留换行，渲染后与输入所见一致）。容器总宽用 `layoutWidth(st.width)`（**cap 180 列**，全屏减少黑边；<40 兜底 80），其中纯文字段落/思考块/状态文本通过 `proseWidth` 保持 **cap 120 列**可读行宽，含围栏代码块或表格的 Markdown 经 `bodyWidth` 放开到完整容器宽。渲染失败退回原文（不吞回复）。后处理必须保留（`stripGlamourPad` 统一做，user/main 共用）：① `glamourTailPad` 正则剥行尾"空白+SGR"填充（实测 153B markdown 渲出 12.7KB、92% 是填充）；② 剥填充会剥掉行尾 reset，非空行必须补 `\x1b[m`，否则颜色泄漏到后续行。**助手正文不加任何前缀符号**（crush 同款：块就是 `msgIndent`(PL2) 缩进的裸 markdown）。**思考块不走 glamour**——reasoning 是模型思考散文，结构化 markdown 无增益，纯文本 + `thinkingQuote`（弱化左竖线、Width 负责换行）在长思考流式重放下成本低一个量级；`renderThinking` 自带 `msgIndent`，展开态头部单独缩进，正文不要再套一层。
- **view_image 工具：图片走 steer 队列，不走 tool 消息** — Chat Completions 的 tool 结果只能是字符串，图片 `ContentParts` 会被适配器整条丢弃（只剩空回执），所以图片不能挂在 `role=tool` 上。实现分三段：① **工具校验+压缩、回临时路径**（`service/engine/tools/functions/view.go` + `imagecompress.go`，与 `ReadFile` 同款 `map[string]string` 结果，结果里天然没有图片字节）：一次调用一张图（`Path` 单路径，多张图就多次调用；无 `Detail` 参数——Anthropic 路径不生效，统一 auto），`ViewImage` 做 stat、原始体积硬上限（`maxInputBytes` 32MB，超过直接拒）与魔数探测（`h2non/filetype`，只读文件头 512 字节；后缀不参与判断，`.png` 里装 JPEG 也按内容算），然后解码压缩（`image.DecodeConfig` 先做 40MP 像素护栏；长边缩到 ≤2000，重编码为 JPEG q80，仍超 base64 ≤2MB 预算就按 0.75 缩尺寸重试，每次从原图缩放避免累积损失），压缩版写临时文件，返回 `Path`（原始）/`Format`/`File`（临时）/`Note`（缩放/重编码说明），失败直接返回 error（单路径没有"部分成功"，错误文本就是给模型看的失败原因）；② **AfterTool 回调读临时文件入队**（`agent/callbacks.go` 的 `viewSteerAfterTool`）：`ParseViewImageResult` 取出临时文件路径，读文件（**读完即删**，原文件不动），包成一条 `role=user` 消息（正文是 `ViewMarkerPrefix + "1 image"` 标记，保证事件可持久化），经 `engine/view.go` 的 `enqueueViewImage` → `runner.EnqueueUserMessage` 排进**当前同一个 requestID 的 run**；读文件或入队失败时用 `ViewImageUndelivered` 替换工具结果（不带 `File`、`Failed` 说明原因），不让模型误以为看过图；③ **名额记账**（`engine/view.go`）。框架在本轮所有 tool 结果落盘之后、下一次模型请求之前插入，结构固定为 `assistant(tool_calls) → tool(...) → user(images)`，不会拆开 tool_call 与 tool_response。**这不是第二轮 run**：续跑由框架在同一 invocation 内完成，session 写入也由框架的排队消息事件负责（引擎不直接 `AppendEvent`），重试/取消边界、事件顺序、落盘全部归框架所有。⚠️ **工具必须是框架可执行的 `tool.CallableTool`**：曾用嵌入 `tool.Tool` 接口的包装层挂 `ResultFormatter`，接口嵌入不提升 `Call` 方法，工具运行时被框架拒绝（`unsupported tool type: *viewimage.viewTool`），而声明与拓扑断言全部正常、单测直接调函数也发现不了；`agent_topology_test.go` 的 `TestViewToolIsCallableThroughFramework` 经框架入口真调一次来防回归。⚠️ **DeepSeek 变体默认丢图片**：模型名含 `deepseek` 时 `models/openai.go` 设 `VariantDeepSeek`，框架该变体 `textOnlyMessageContent: true`，会把 user 消息里的图片块换成一句 "Omitted non-text attachments"；`agent/base.go` 在 `model.vision` 开启时对 **agent 主模型**追加 `WithTextOnlyMessageContent(false)` 覆盖，摘要器不覆盖——摘要输入本就是纯文本：框架 `summaryMessageText` 只取 `Content` 与 text parts（"Non-text parts are not summarized"），图片消息只贡献标记文本；唯一会带 image parts 的摘要路径是 cache-safe fork（克隆父请求消息），框架默认关闭、本仓未启用，将来若启用需重新评估摘要器模型的 textOnly 设置。配套约束：① **注入的 user 消息整条不进 UI 记录**（`engineState.go` 的 `isHiddenUserRecord`：`emitChoice`（运行时事件）与 `replayEvent`（/resume 重放）是仅有的两条 records 入口，都先过这条判定——它是引擎插入的输入而不是用户说的话，既不能画成 user 块，也不能把图片字节写进 records；只认「user 角色 + `IsViewMarker`」一种组合，将来加别的引擎注入消息在这里扩）；② **记忆召回跳过标记消息**（`agent/status.go` 的 `buildMemoryQueries` 遇 `IsViewMarker` 的 user 消息 `continue`，否则会用 "[view] attached ..." 当查询）；③ **名额上限**（每个 requestID 最多 `maxViewDeliveries` 条图片消息，到顶后图片不入队、工具结果明说没送到；投递失败会退款，避免失败尝试耗尽预算）。已知风险（按当前取舍接受）：并行 `view_image` 调用（N 个单图调用）会产生 `assistant(tool_calls×N) → tool×N → user×N`——steer 队列在迭代边界整批 drain，所有 tool 消息在前、所有图片 user 消息在后；OpenAI 允许连续同角色消息，Anthropic/Gemini 兼容网关不保证（Gemini 要求 user/model 严格交替），真出问题再收敛成「一轮只发一条图片消息」；**图片 base64 会落盘 SQLite session**（event JSON 存 `session_events.event` BLOB，实测 3MB 原图 → 4MB BLOB，WAL 期间再翻倍；SQLite BLOB 上限默认 1GB，字段长度不是瓶颈，瓶颈是 DB 体积与逐轮重发的请求体——压缩到 base64 ≤2MB 就是为此）。请求视图里图片的存活范围：被摘要覆盖的历史退出请求（摘要输入纯文本，框架 `summaryMessageText` 不取非文本 part），但 `WithSkipRecentContext` 保留的最近一轮若含 view 图片仍会携带；DB 层 events 追加-only，图片字节永久留存（session_load 按需取回的就是它）。provider 一旦拒收某张图，它会留在历史里随每轮重发，直到被摘要覆盖；**图片 token 不能按 base64 字符数计**（会高估上百倍）——框架 tiktoken 计数器对图片计 0，`clampMaxTokens` 已补按尺寸估算（`agent/maxtokens.go` 的 `countImageTokens`：Anthropic (宽×高)/750 作保守上界，读不出尺寸估 2000），漏算会让钳制偏松、输入+max_tokens 超窗被 provider 拒；run 失败时框架关闭 steer 队列，已排队的图片消息被丢弃（session 里只剩 tool 结果），重试后模型可能重看一次图。
- **`show_reasoning` config** — `config.Model.ShowReasoning` (`yaml:"show_reasoning"`) controls whether reasoning/thinking content is displayed. Default `true` (template default; bool zero-value is false for configs missing the field). Affects both stream (chunk-level skip) and non-stream (whole-block skip) paths. Set `show_reasoning: false` in `hyperbot.yaml` to disable.
- **composeView 记录重放状态机** — `service/tui/render.go`。全量重组：对全部记录重放"流式尾段（tailReasoning/tailContent）+ 工具调用缓冲（toolBuf，同 ID 合并、无 ID 按 index 兜底）"，无缓存、正确性不依赖记账（缓存曾制造三个静默失效 bug，已整体移除）。流式尾段与定稿同型渲染，观感一致无切换跳变；边界记录（user/slash/warn/error/summary）先 `flushTail` 再输出自己；**块之间以空行分隔**（parts join "\n\n"）。重组按 `composeInterval`(100ms) 节流，delta 高频到达时的无效重组合并掉。目检渲染效果：`HYPERBOT_RENDER_PREVIEW=1 go test ./service/tui/ -run TestRenderPreview`（preview_test.go 落盘 /tmp/opencode/render-preview.txt）。
- **Engine init must stay in a goroutine** — `boot.Boot()` 把 `Init`（内含 `preCheckLoad`）放在 goroutine 里跑，与 `tui.Run()` 并发。不要改回同步：`parkWithFatal` 末尾用 `select{}` **故意永久阻塞**，靠 TUI 的 pull 链观察到 fatal → 渲染 → 等键（waitKey=true 的 init 错误）或直接 `tea.Quit`（/exit）→ `Run()` 返回收尾。两个不要改的点：① 不要把 `select{}` 换成"回调 close(chan) 后返回"——调用方（init 序列）打完致命错误后并没有 `return`，helper 一返回引擎 goroutine 就会带着未初始化的状态（如 nil memory service）继续跑，最后在别处 panic；② 不要在按键回调里直接 `os.Exit`——bubbletea 的终端还原（退出 alt-screen、恢复 cooked mode）在 `p.Run()` 的返回路径上，硬退出会跳过它。
- **`go build ./cmd` 会失败** — 输出文件名与 `cmd/` 目录冲突（"build output cmd already exists and is a directory"）。构建必须带 `-o`（`go build -o HyperBot ./cmd`）或使用 `cmd/build.sh`（需在 cmd/ 目录内运行）。
- **TUI 依赖接口：单一 `EngineView`（消费方定义）** — `service/tui/engine.go` 里的 `EngineView`（9 方法：Version/Records/RunStateJSON/TodoText/NoticeJSON/StartupInfo/HelpItemsJSON/SubmitInput/Interrupt）是 TUI 对引擎的全部依赖，上下游零 import、跨界只有 stdlib 类型与 JSON 文本。引擎交互是单一出入口模式：全包对 `t.engine` 的调用与 JSON 解析都封装在 engine.go 的 fetch*/submit*/interrupt* 里（grep "t.engine" 只命中该文件），加新交互先在这里立封装。引擎侧消费方的小接口不变：`session.msgPrinter`（1 方法）、`agent.Display`（1 方法：`SetTodoText`，名字按能力命名，将来加别的展示项直接扩方法）。wire JSON 形状（wireRecord/wireRunState/wireNotice/wireHelpItem，集中在 model.go）与引擎侧 `uistate.go` 的 schema 对齐。
- **`agent.OpenaiAgent` / `agent.AnthropicAgent` 已删除** — 它们是零逻辑的纯透传包装（函数体只有一行 `ConfigBaseAgent(...)`），而 `ConfigBaseAgent` 内部本来就按 `m.APIType` 分支选模型，`init.go` 又在同一个字段上分支一次去选包装函数——**同一个判断做两遍，中间那层唯一的作用是被穿过去**。现在 `init.go` 直接调 `agent.ConfigBaseAgent`，`agent/` 目录只剩 `base.go` + `status.go` + `callbacks.go`。`APIType` 校验改用排除法单独做一次且**必须保留**：`ConfigBaseAgent` 对未知类型是静默不设模型（agent 照样建得出来、跑起来才失败），那个 `if apiType != "openai" && apiType != "anthropic"` 是唯一能给出可读配置错误的地方。⚠️ 将来给 `ConfigBaseAgent` 加参数时**不要再引入 per-APIType 的包装层**——参数穿透的噪音来源是包装函数本身，不是参数。同理，新的 `llmagent.Option`（如回调 `agent.MainCallbacks(...)`）**一律在装配点（`members.go` 的 `opts` 列表）构造**，回调本身集中在 `agent/callbacks.go` 注册，不要在 `ConfigBaseAgent` 内部追加：`ConfigBaseAgent` 只负责按 APIType 选模型，装配意图集中在调用点才看得全。
- **pull 链是渲染的心跳（drawLoop 的等价物）** — `service/tui/pull.go` 的 `pullCmd`（`tea.Tick` 订阅）/`pullOnce`。tea.Tick 到点后在 cmd 的 goroutine 上拉一轮引擎五类状态（横幅一次/消息日志按版本/运行态/清单/通知）+ 终态观察，产出 frameMsg 送进 Update；`applyFrame`（frame.go）处理完返回下一个 `pullCmd` 续链（与 spinner 的 Tick 续链同构）。收益：纯 Elm 语义（不 program.Send）、按键永不被渲染阻塞。约束：① **帧不做去重**——重复帧是常态（30ms 一帧、重组 100ms 节流），脏活框架做：renderer 的 flush 有 `viewEquals` 整帧相等短路、内部是 cell 级双缓冲 diff（实测验证 cursed_renderer.go:318），自己再去重只会引入状态与 bug 面（上一版 lastSent 的先赋值后比较曾让流式输出一个字都刷不出来）；② **pullCmd 的 fn 绝不能返回 nil**——nil 不会触发 Update 的续链分支，链会静默断掉（界面冻结）；坏帧（RunStateJSON 解析失败，理论死路）用 `pullSkipMsg` 保活；③ `pullState` 只被 pull 链的 goroutine 读写——cmd 链**串行**（同一时刻至多一个 pullCmd 在飞：Init 发一个、applyFrame 每帧续一个），并发两个就是数据竞争；④ `applyFrame` 的每个处理路径都必须返回 pullCmd（续链的无条件首项），漏一处链就断、界面冻结；⑤ 帧里的 view/todo/notice 都是**已渲染的最终形态文本**（上色、截断都在 pull 侧完成），Update 只做赋值与布局重算，且布局重算有 `changed` 门控（全部字段未变时连 recalc 都省）；⑥ fatal 不 bump Version——`pullState.lastFatal` 变化必须显式置 pending，否则终态消息不上屏；⑦ 横幅组装前检查宽度就绪（0 宽度会把横幅永久降级成堆叠版）。pull 链无需收编：退出后孤儿 tick 的消息被 `Send` 的 ctx.Done 分支丢弃（框架对 cmd 的退出容忍见 handleCommands 注释）。
- **底部栏与 spinner** — `service/tui/bottom.go` + `spinner.go`。单行 `spinner + gap + notice`（charm demo 同款）；spinner 是圆点滑窗（8 个实心 `•` 沿 12 格轨道循环，空位留白；空闲态为暗紫静态点轨，明度比边框压一档），颜色锚定输入框边框紫（62 号 ≈ Hsv 240°, 0.56, 0.84）——色相 240±20 往返、S/V 贴边框，替代旧版全彩 HSV 色轮；整帧一个颜色逐帧推进（bubbles 原生模型）。运行态由 `applyFrame` 检测 running 翻转调 `Start()` 起帧链（返回 tick cmd 续链），`Stop()` 后链自然断——不需要独立时钟。gap 为负时夹 0（`strings.Repeat` 负数会 panic）。notice 槽位 TTL（4s，从引擎 setAt 起算）与常驻 hint 的取舍在 engine.go 的 `fetchNotice` 里做，运行态 hint 多一条 "esc to interrupt"。
- **TodoBar 的 `◐`/`☐` 是"系统消息不带符号"规则的豁免** — 三条理由：① 它们承载 **per-item 状态语义**（进行中 vs 待办），不是装饰；② 各行的状态差别靠 `todoLines` 按行首符号逐行上色（进行中 info 蓝、待办正文色、头行/计数行弱化）——按前缀判色不需要 sink 推结构化数据，但前提就是符号必须存在，去掉符号颜色区分随之失效；③ `[TODO]` 前缀保留（在专门的栏里起到"这栏是什么"的标识作用）。**不要拿"系统消息不带符号"那条规则来"修"它。** ANSI 输出下方括号是字面量，无需转义。
- **Startup Banner** — `service/tui/banner.go`（**刻意独立成文件**：横幅是纯数据 + 纯函数，与组件装配是两类东西）。程序启动时往消息区写一段一次性横幅：左侧 5×12 的蓝青渐变 `H` 字标、中间配置摘要（model+上下文窗口 / endpoint / cwd / tools·skills·mcp / session，label 补齐到 13 列）、右侧带方框的 `getting started` 键位提示（3 条，加边框正好 5 行，与 logo 和信息列**等高齐平**——加减面板条目会破坏这个等高关系）。**总宽不固定，由内容决定**：三段里只有信息列是弹性的，降级顺序是 ① 放得下 → 三列完整版零截断 ② 放不下 → 信息列压到剩余空间（截断补 `…`）保住三列 ③ 压到 `bannerConfigMinWidth`(24) 以下 → 纵向堆叠、去掉方框。**挂载时机**：pull 链在 `StartupInfo` 就绪且宽度非零后的第一轮 `composeBanner` 一次（引擎 init 未完成时等下一轮再拉），必然只渲染一次。**它是"死文本"**：写入后随对话滚动、resize 不重排（viewport 软换行兜底）——这是刻意的语义（启动横幅本来就是一次性历史记录）。拼版按 OOP 组织：`banner` 结构体描述三段内容（`bannerLogo`/`bannerLogoColors` 包级数据 + `info` + `bannerPanel`），`newBanner(infoLines).compose(width)` 负责拼版——拼版方法不读 model、宽度作参数传入（保持可单测性）。职责划分：Engine 的 `startupInfoLines()` 决定**显示什么**（label 补齐到 13 列、`$HOME`→`~`、BaseURL 只取 host、session id 截前 8 位、`SkillRepo` 判空——`loadSkills` 里 `NewFSRepository` 的错误被 `_` 忽略了，不判空会启动即 panic），TUI 决定**怎么排**。不含版本号（项目无版本注入机制，`build.sh` 的 ldflags 只有 `-s -w`）。
- **宽度度量：`ansi.StringWidth` / `lipgloss.Width`/`Height`，不要用 rune 数** —— 中文是 2 cell、`█`/`╭╮╰╯│─`/`⬝`/`→` 实测都是 1 cell，且度量函数对 ANSI 序列与宽字符都正确处理。凡是要按显示宽度对齐/补齐/截断的地方（横幅拼版、底部栏 gap）一律走这两个 API；截断用 `ansi.Truncate(s, w-1, "…")`（display-width-aware）。
- **`SetAgentRunning` 的调用位置** — `service/engine/engineRun.go` 的 `agentRunIteratively` 里，紧贴 `agentRunOnce` 调用：`setRunning(true)` + `defer setRunning(false)`。两个不要改的点：① 用 `defer` 而不是调用后直接复位——`agentRunOnce` 跑的是框架代码，panic 时 spinner 会永远转；② **不要挂到 `agentRunIteratively` 开头那个 `Ctx, cancel := context.WithCancel(Ctx)` 上**——那个 ctx 是给 ESC 中断用的，生命周期包含前面等用户输入的阶段，挂上去 spinner 会在用户还没打字时就转起来。运行态逻辑刻意不放在 `agentRunOnce` 内部：UI 表现是调用方的关注点，且 "Input multiplexing" 条里计划的 schedule agent 可能非交互地调用 `agentRunOnce`。
- **viewport 底部跟随** — 写入前取 `AtBottom()`（写入后内容变长，同一滚动位置会被误判成"不在底部"），`SetContent` 后在底才 `GotoBottom()`——用户上翻查看历史时不被打扰，回到底部后恢复跟随。鼠标滚轮由 `tea.MouseWheelMsg` 转发 viewport 处理。
- **连续错误重试策略** — `service/engine/engineCore.go` 的 `AgentStart` + `service/engine/engineRun.go` 的 `agentRunIteratively`。改前 `Code == Error` 会直接构造一句"之前的对话发生了错误……请继续完成对话"再跑一轮，**无等待、无次数上限**：API key 失效/断网/额度耗尽这类持久性错误会导致无限热循环，每轮都发真实 API 请求、都打一条错误、都新建 `context.WithCancel`、都重注册 ESC 捕获。现在：两个编译期常量 `errorMaxTimes = 3` / `errorSleepGap = 3 * time.Second`（刻意不做成 yaml 配置，也没做成 Engine 字段——它们是常量，做成字段只是多一层间接且无人会赋别的值）；唯一的运行时状态是 `Engine.errorStreak int`，**递增**而非递减（递增只需归零，不需要"记住初始值再恢复"）。`errorStreak` 的归零时机：① **任意带 Choices 的 Response 事件**（`agentRunOnce` 事件循环内，第一个 token 即归、含流式部分块——语义是"配置层健康检查"，详见下条）；② `Ctx.Done`（ESC 打断，人已介入，同在 `agentRunOnce` 里归）；③ `New`（`/new` 在输入分支里提前 return，跑不到 `agentRunOnce`，必须在 `AgentStart` 的 `New` 分支单独归）；④ `AgentStart` 的兜底 `else` 分支对 `Continue`/`Int` 再归一次。**用户手动提交输入不归零**（2026-09 改，旧的第四个归零点已删）。耗尽只可能由**零输出失败**触发（鉴权 401/连接拒绝/上下文超限 400 这类配置层错误）；中途死亡类失败（流式出字后断）在 ① 的作用下永不耗尽，自动重试到成功或人介入为止——刻意的设计，见下条。**只有"零输出的自动重试链"内部不归零**——那正是要计数的时候。耗尽时三个不要改的点：`Code` 保持 `Error`（`Int` 的语义是"用户按了 ESC"，填假状态码去蹭"回到输入循环"的副作用是错的）；`errorStreak` **不归零**（归零会让下一轮重新满足自动重试条件，无限循环照旧）；用 `MsgContext = *EndTurn_p` 整体复用而不新造 literal（新建会静默丢掉 `Reason` 与 `PartialOutput`）。已知限制：`time.Sleep(errorSleepGap)` 期间引擎 goroutine 阻塞、不监听 `inputChan`，打字无反应（文本会留在框里），ESC 捕获也已被 defer 清掉，只有 Ctrl+C 能中断——要可中断得引入信号 channel 或 ctx，属额外机制，暂不做，靠 3 秒短间隔 + sleep **之前**先打提示来缓解。
- **errorStreak 的语义是"配置层健康检查"，不是"有界重试预算"** —— 归零条件：`agentRunOnce` 收到任何带 Choices 的 Response 事件，**第一个 token 就归零（含流式部分块）**。理由：能吐 token = key/端点/鉴权/本地网络全部证明可用，故障只可能来自传输层抖动（代理掐断、服务端断流），随机性强、重试期望为正，自动重试到成功为止；**零输出**失败（鉴权 401、连接拒绝、上下文超限 400）才是"配置有问题"，重试期望为零，3 次耗尽交还用户，"连续 N 次失败"提示的实际含义就是"检查配置"。历史：曾按"有界预算"语义否决"有输出就归零"（2026-09 上，理由是确定性中途失败会无限循环），同日把计数器目的重新定义为健康检查后改为采纳——**确定性中途失败（超时、内容过滤）会无限自动重试是刻意接受的代价**，靠人盯着兜底，配套动作是把主模型 `httptimeout` 调大让超时死亡本身变罕见。`PartialOutput` 不作为任何判据（它不含 `ReasoningContent` 与 `ToolCalls`，见下条）。手动输入不归零（见上条）。
- **`agentRunIteratively` 的输入循环用 "Error 优先 + else 兜底"** — 条件是 `if inputContext.Code == Error && (*e).errorStreak < errorMaxTimes { 自动重试 } else { 等用户输入 }`。**不要改回列举 `New || Continue || Int`**：① 那种写法没有最终 `else`，而 `inputContext` 是入参、循环体内从不被重新赋值，一旦有未列举的 code 走进来两个分支都不执行 → 循环体空转、100% CPU（今天 `Exit` 到不了那里只是因为 `showMsgAndExit` 末尾的 `select{}` 永久阻塞，是个脆弱前提）；② 兜底分支是"等用户输入"，比"自动构造 prompt 再打一次 API"安全得多——将来新增 `turnCode` 忘记登记，后果是多等一次用户输入，而不是无上限烧 API。重试预算判定刻意**内联**、不抽 `retriesExhausted` 中间变量：内联与循环外算一次等价（`errorStreak` 在本循环内从不变化——归零点都在 `agentRunOnce` 的 Ctx.Done / Response 事件分支与 `AgentStart` 的 New/else 分支）。
- **每类事件只在源头打印一次** — 错误在 `agentRunOnce` 的两个 return 分支各打一次（`RunError` 与 `TerminalError`，留消息日志以便回溯），中断在 `agentRunOnce` 的 `Ctx.Done` 分支打一次（`setNotice(NoticeCancelled, "")`，去通知栏）。`agentRunIteratively` 循环顶部**只保留** `New` 的提示语（`setNotice(NoticeNewConversation, "")`，同样去通知栏）。反面记录（改前的实际现象）：TerminalError 会打两条，第二条是三层嵌套的 `对话发生错误: 对话过程中发生错误: Event发生TerminalError: <原始错误>`，同一个错误说三遍；ESC 中断会打两条不同文案（`会话已取消` + `输入已打断`）；且 `RunError` 只打一次、`TerminalError` 打两次，两条错误路径行为不一致。新增错误/中断类输出前先确认源头有没有打过。
- **不要把 if/else-if 链改成 switch/case** — 用户明确的风格要求。`AgentStart`、`agentRunIteratively` 等多处用 if/else-if 链处理 `turnCode`，看起来"很适合 switch"，**不要重构**。
- **`PartialOutput` 不可删** — `turnResult` / `AgentError` 的字段（原名 `OutputPart`，语义含糊已改），承载失败那一轮已累积的部分 assistant 输出，由 `gatherPartialOutput`（原名 `gatherContentMessage`）在事件循环里累积，唯一的读取点是 `agentRunIteratively` 的自动重试 prompt（`inputContext.PartialOutput != ""` 时拼进"之前的输出内容是: %s"）。**不能靠框架 session 代替**，证据链：① `runner.attachSessionAppender`（`runner.go:836`）确实逐个 event 落盘，但闸门 `shouldPersistEvent`（`runner.go:2818`）是 `len(StateDelta) > 0 || (Response != nil && !IsPartial && IsValidContent())` —— **流式 delta 全部被过滤**，中途失败时那个"完整最终 event"根本没产生，这一轮 assistant 文本在 session 里一个字都没有（**屏幕上看得见 ≠ session 里有**）；② 框架的补救机制 `WithPersistInterruptedAssistant` 默认 false，本项目 `init.go` 只设了 `WithSessionService` / `WithMemoryService`，未开启；③ 且 `persistInterruptedAssistant`（`runner.go:2383`）第一行是 `if ctx.Err() == nil || ... { return }` —— **只在 ctx 被取消时触发，TerminalError 时 ctx 健康，不触发**；④ 而取消那条路本项目自己的代码本来就丢弃部分输出（`agentRunOnce` 的 `Ctx.Done` 分支 `return nil`）。合起来：`PartialOutput` 只在 TerminalError 时携带数据，而这恰好是框架不覆盖的场景。两个附带认识：把它拼进一条 **user** 消息，角色语义是错位的（模型看到"用户告诉我我说过 X"），这是没有别的口子时的务实做法；Int 路径若要保留上下文，正确机制是 `WithPersistInterruptedAssistant`（落盘为 assistant 角色），代价是被打断的半句话永久进入历史并影响后续所有轮次，本项目未采用。
- **`AgentError.ErrorType` 是死字段** — 定义并赋值为 `"RunError"` / `"TerminalError"`，**全仓零读取点**。将来若要区分"可重试 vs 不可重试"错误（鉴权失败重试无意义），这是入口。注意它区分的是"哪一层报的错"，不是"有没有干活"；后者更好的代理是"本轮是否收到过任何 response event"，但 **`PartialOutput` 不能充当该代理**——`gatherPartialOutput` 只累积 `Choice.Delta.Content` / `Choice.Message.Content`，不含 `ReasoningContent` 也不含 `ToolCalls`，所以"只输出了思考内容"或"只发了 tool call 并跑完了工具"的轮次 `PartialOutput` 是空串。
- **系统消息不带装饰符号** — 语义完全由颜色承载（红=错误、黄=警告、绿=成功、青=信息）。样式 helpers 现全部在 `service/tui/styles.go`（charmtone 调色板）：`errText`（ERROR 徽章 + 弱化正文）/`successText`/`warnText`（状态消息）与 `noticeXxx`（通知栏）**不带符号**；`userBlock` 的左竖线、`toolHeader` 的 `▸/▾`、`thinkingQuote` 的弱化竖线**是对话内容的视觉标记**（crush 同款），不算装饰符号。新增样式 helper 时必须遵守。语义命名（`errText` 等）比裸的 `colorText` 有价值，**刻意不合并**。状态消息与正文同签"**compose 阶段排完版、viewport 零改写**"契约（viewport SoftWrap=false 只横向裁切不换行）：`errText`/`warnText`/`summaryText`/`successText`/`renderFatal` 宽度作参数（error/warn/summary 扣 `msgIndentW`，fatal 整行宽），经 `wrapStatusText` 清洗（剥 ANSI、\r 归一、tab 展开——tab 测宽为 0 而终端展开到制表位，含 tab 行会"测量达标、实际超宽"越界）后按 `ansi.Wrap` 词级折行、超长无空格词回退按列硬折；`errText` 徽章只出首行、续行悬挂缩进 8 列；多行文本经 `colorLines` 逐行独立 SGR（成对 reset，防跨行串色）。
- **`(*e).Field` 风格** — 项目从包级全局变量重构为 `Engine`/`Tui` struct 时保留了 `(*e).Agentname` 这类指针解引用写法（init.go 里大量存在）。可以直接写 `e.Agentname`；看到新代码沿用此风格是历史原因，不必模仿。配置是例外：已改为 `configStore`，读写统一走 `replace` / `snapshot`，不再有 `Config_p` 字段。

## Auto-Extraction Memory (SQLite)

Persistent long-term memory using SQLite, with background LLM-based extraction after each turn. Agent can also manually use memory tools as a supplement.

### Architecture
- `service/engine/memory/sqlite.go` — factory: creates `memorysqlite.Service` with `extractor.NewExtractor(model)` + `WithExtractor(ext)`. Exposes `memory_search`, `memory_load`, `memory_add`, `memory_update` via `WithAutoMemoryExposedTools`. `memory_delete` and `memory_clear` are not exposed to agent (extractor handles delete internally).
- `service/engine/engineCore.go` — `SqliteMemoryService *memorysqlite.Service` field on Engine struct
- `service/engine/init.go` — `initSqliteMemoryService()` creates extractor model from config (via `models.Openai()` / `models.Anthropic()`), passes to `NewSQLiteMemoryService(config.Model, dbPath)`. Called after `loadConfig()`, before `newRunner()`.
- `service/engine/init.go` — the agent factory (`newRunner`) appends `SqliteMemoryService.Tools()` to agent tools and sets `WithPreloadMemory(10)` + `runner.WithMemoryService()`
- The framework runner auto-calls `EnqueueAutoMemoryJob()` after each turn — no manual trigger needed
- `service/engine/prompt/systemprompt.md` — brief `# Memory` section: states nothing is written automatically (no extractor; the memory tools are the only write path) and lists the tools

### Key behaviors
- **Auto-extraction**: extractor runs after each turn via `EnqueueAutoMemoryJob`. Uses the same model as the main agent. Determines what to store/update/delete through a dedicated LLM call with its own system prompt (`extractor/defaultPrompt`).
- **Agent supplement**: agent has `memory_search`, `memory_load`, `memory_add`, `memory_update` exposed. Can manually store or correct when it notices something the extractor missed.
- **Preload**: `WithPreloadMemory(10)` adaptively loads all memories (≤10) or searches top-10 by user query. Injected into system prompt.
- **Search**: keyword-based (BM25 + CJK gse segmentation). No embedder needed.
- **Reconcile**: extractor's `reconcileOps` checks new Add ops against existing memories for near-duplicates (BM25 score ≥0.90 or Jaccard ≥0.70 → skip; ≥0.60 or ≥0.40 → rewrite as update).

### Known tolerable issues
- Extractor's BM25 dedup may miss semantically-similar but lexically-different duplicates → occasional near-duplicate memories. Impact is negligible since retrieval is also BM25-based (fuzzy).
- Agent and extractor can both write (dual-writer). Extractor runs async after turn; agent writes inline. Minor race potential but practically harmless — fuzzy retrieval masks any duplicates.
- `UpdateMemory` changes memory ID (content-hash based) → extractor referencing old ID falls back to Add → may create duplicate. Again, fuzzy retrieval makes this invisible in practice.

### Gotchas
- `initSqliteMemoryService()` MUST be called before `newRunner()` — agent factory reads `SqliteMemoryService.Tools()`, nil service → panic → black screen
- `NewSQLiteMemoryService` imports `config`, `models`, `extractor`, and `model` — needs full config to create extractor model
- Default memory limit: 100000 (`service/engine/memory/sqlite.go:WithMemoryLimit`)
- Extractor model is the same as main model (same API endpoint/credentials)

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
- If summaries fail silently (check `hyperbot.log` for "summary worker failed"), session continues uncompressed → context grows unbounded → API errors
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
- **Check**: `hyperbot.log` for "summary worker failed" — if present, summaries are failing
- **Verify**: `contextwindow` in config MUST be ≤ actual model limit (not larger, or threshold triggers too late)
- **Note**: tiktoken `cl100k_base` vs DeepSeek API token count differs ~4-7% (empirically verified) — not enough to explain large discrepancies
- **Root cause pattern**: first summary attempt fails → delta grows unbounded → all subsequent attempts also fail (cascade failure)
- **Fix**: keep Context Compaction enabled + lower `CheckTokenThresholdPercent` if needed

## Documentation Style

- README.md and README_en.md should be feature-focused and user-facing — highlight what the project does, not internal architecture or code organization
- Keep both language versions in sync when updating either one
