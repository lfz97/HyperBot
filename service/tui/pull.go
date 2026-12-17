package tui

import (
	"time"

	tea "charm.land/bubbletea/v2"
)

const (
	pullInterval    = 30 * time.Millisecond
	composeInterval = 100 * time.Millisecond // 高频 delta 到达时的视图重组节流间隔
)

// pullState 保存 pull 链私有状态，仅在串行执行的 pullCmd goroutine 中读写。
type pullState struct {
	seenVersion    uint64
	pending        bool
	lastCompose    time.Time
	composedWidth  int             // 0 表示尚未排版，宽度变化时强制重组
	target         sessionTarget   // 本帧起始的目标快照，整帧共用避免混会话
	lastTarget     sessionTarget   // 上一帧目标，变化时作废横幅
	bannerInfo     wireStartupInfo // 保留结构化数据以便 resize 时重排
	banner         string
	bannerDone     bool
	bootDone       bool   // 离开 booting 态后停拉首次启动状态
	bootConfigSent bool   // 首次配置页只开一次：bootField 是命令而非幂等状态，重发会重置用户输入
	bootPickSent   bool   // 启动多 Agent 选择只触发一次，避免后续帧覆盖光标
	bootCreateSent bool   // 0-Agent 引导创建页只触发一次，避免后续帧重置用户输入
	lastRunning    bool   // 上一帧运行态，用于运行结束（running -> idle）时刷新横幅
	seenBannerGen  uint64 // 已应用的横幅代次（如 /config 保存后触发刷新）
	lastFatal      *wireFatal
	view           string
	spans          []blockSpan
	todo           string
	expandVer      uint64 // 本次重组起点的展开版本
	width          int
}

func newPullState() *pullState {
	return &pullState{}
}

// pullCmd 按固定周期在后台 goroutine 拉取引擎状态并续接帧链。
func (t *TUI) pullCmd() tea.Cmd {
	w := max(0, t.componentWidth())
	return tea.Tick(pullInterval, func(time.Time) tea.Msg {
		if frame, ok := t.pullOnce(w); ok {
			return frameMsg(frame)
		}
		return pullSkipMsg{} // 不可返回 nil，否则会静默中断 tea.Tick 续链
	})
}

// pullOnce 拉取网关状态并按需重组视图，返回组装好的帧及是否成功。
func (t *TUI) pullOnce(w int) (frameMsg, bool) {
	st := t.pull
	st.width = w
	// 整帧共用一份目标快照：事件循环可能在帧中途切换会话，逐方法读取会混进两个会话的数据
	st.target = t.currentTarget()

	if t.forceCompose.CompareAndSwap(true, false) { // 点击或重置后绕过节流立即重组
		st.pending = true
		st.lastCompose = time.Time{}
	}

	rs, ok := t.fetchRunState(st.target)
	if !ok {
		return frameMsg{}, false
	}

	// 切换 Agent / 会话后作废旧帧缓存与版本号，保证新目标即使版本相同也会立刻重排
	if st.target != st.lastTarget {
		st.lastTarget = st.target
		st.bannerDone = false
		st.seenVersion = 0
		st.banner = ""
		st.lastCompose = time.Time{}
		st.lastFatal = nil
		st.lastRunning = false
		st.pending = true
	}
	if gen := t.bannerGen.Load(); gen != st.seenBannerGen {
		st.seenBannerGen = gen
		st.bannerDone = false
		st.pending = true
		st.lastCompose = time.Time{}
	}
	if st.lastRunning && !rs.Running {
		st.bannerDone = false
		st.pending = true
		st.lastCompose = time.Time{}
	}
	st.lastRunning = rs.Running
	if !st.bannerDone && w > 0 && st.target.valid() {
		if info, ok := t.fetchStartupInfo(st.target); ok {
			st.bannerDone = true
			st.bannerInfo = info
			st.banner = composeBanner(info, w)
			st.pending = true
		}
	}

	if ver := t.fetchVersion(st.target); ver != st.seenVersion {
		st.seenVersion = ver
		st.pending = true
	}
	// fatal 不会递增记录版本，须显式触发重组。
	if rs.Fatal != nil && (st.lastFatal == nil || *rs.Fatal != *st.lastFatal) {
		st.lastFatal = rs.Fatal
		st.pending = true
	}
	widthChanged := st.composedWidth != w && w > 0
	if widthChanged && st.bannerDone {
		st.banner = composeBanner(st.bannerInfo, w)
	}
	if (st.pending && time.Since(st.lastCompose) >= composeInterval) || widthChanged {
		st.pending = false
		st.lastCompose = time.Now()
		st.composedWidth = w
		st.expandVer = t.expand.version() // 在重组起点采样版本，供 applyFrame 识别旧帧
		st.view, st.spans = t.composeView(st)
	}

	notice := t.fetchNotice(st.target, rs.Running, w)
	queued := renderQueuedBar(t.fetchQueued(st.target), w)

	// 启动后轮询网关启动态，离开 booting 态且本地目标已建立即停止；config 态触发首次配置页，
	// ready 态把默认 Agent 交给事件循环建立首个视图目标，UserID 由 TUI 自身持有（首次配置保存后同样走这条路）。
	var bootField map[string]string
	var bootAgent string
	var bootNeedsPick bool
	var bootCreateAgent bool
	var agents []wireAgent
	if !st.bootDone || !st.target.valid() {
		if bs, ok := t.fetchBootstrap(); ok && bs.State != "booting" {
			st.bootDone = true
			agents = bs.Agents
			switch bs.State {
			case "config":
				// 只发一次：applyFrame 收到 bootField 会调 cfgPage.open()，
				// 每帧重发会把焦点与已输入内容重置回预填值（用户无法打字/选择）。
				if !st.bootConfigSent {
					if cs, ok := t.fetchConfigState(""); ok {
						bootField = cs.Fields
						st.bootConfigSent = true
					}
				}
			case "ready":
				switch len(bs.Agents) {
				case 0:
					if !st.bootCreateSent {
						bootCreateAgent = true
						st.bootCreateSent = true
					}
				case 1:
					bootAgent = bs.Agents[0].ID
				default:
					if !st.bootPickSent {
						bootNeedsPick = true
						st.bootPickSent = true
					}
				}
			}
		}
	} else if t.agentList != nil && t.agentList.isVisibleAtomic() {
		if bs, ok := t.fetchBootstrap(); ok && len(bs.Agents) > 0 {
			agents = bs.Agents
		}
	}

	return frameMsg{
		view:            st.view,
		spans:           st.spans,
		expandVer:       st.expandVer,
		todo:            st.todo,
		queued:          queued,
		notice:          notice,
		running:         rs.Running,
		fatal:           rs.Fatal,
		bootField:       bootField,
		bootAgent:       bootAgent,
		bootNeedsPick:   bootNeedsPick,
		bootCreateAgent: bootCreateAgent,
		agents:          agents,
	}, true
}
