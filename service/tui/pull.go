package tui

import (
	"time"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
)

const (
	pullInterval    = 30 * time.Millisecond
	composeInterval = 100 * time.Millisecond // 高频 delta 到达时的视图重组节流间隔
)

// pullState 保存 pull 链私有状态，仅在串行执行的 pullCmd goroutine 中读写。
type pullState struct {
	lastCompose       time.Time
	composedWidth     int             // 0 表示尚未排版，宽度变化时强制重组
	target            api.SessionKey  // 本帧起始的目标快照，整帧共用避免混会话
	lastTarget        api.SessionKey  // 上一帧目标，变化时作废横幅
	bannerInfo        api.StartupInfo // 保留结构化数据以便 resize 时重排
	banner            string
	bannerDone        bool
	bootDone          bool   // 网关首次就绪后停拉全量启动态（直至目标建立）
	bootModelPrompted bool   // 无可用模型时仅自动打开一次 /model 表单，避免每帧重发覆盖输入
	lastRunning       bool   // 上一帧运行态，用于运行结束（running -> idle）时刷新横幅
	seenBannerGen     uint64 // 已应用的横幅代次（如 /model 保存后触发刷新）
	view              string
	spans             []blockSpan
	todo              string
	expandVer         uint64 // 本次重组起点的展开版本
	width             int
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
		st.lastCompose = time.Time{}
	}

	rs := t.client.RunState(st.target)

	// 切换 Agent / 会话后作废旧帧缓存，保证新目标立刻重排
	if st.target != st.lastTarget {
		st.lastTarget = st.target
		st.bannerDone = false
		st.banner = ""
		st.lastCompose = time.Time{}
		st.lastRunning = false
	}
	if gen := t.bannerGen.Load(); gen != st.seenBannerGen {
		st.seenBannerGen = gen
		st.bannerDone = false
		st.lastCompose = time.Time{}
	}
	if st.lastRunning && !rs.Running {
		st.bannerDone = false
		st.lastCompose = time.Time{}
	}
	st.lastRunning = rs.Running
	if !st.bannerDone && w > 0 && st.target.Valid() {
		if info, ok := t.client.StartupInfo(st.target.AgentID, st.target.SessionID); ok {
			st.bannerDone = true
			st.bannerInfo = info
			st.banner = composeBanner(info, w)
			st.lastCompose = time.Time{}
		}
	}

	widthChanged := st.composedWidth != w && w > 0
	if widthChanged && st.bannerDone {
		st.banner = composeBanner(st.bannerInfo, w)
	}
	if time.Since(st.lastCompose) >= composeInterval || widthChanged {
		st.lastCompose = time.Now()
		st.composedWidth = w
		st.expandVer = t.expand.version() // 在重组起点采样版本，供 applyFrame 识别旧帧
		st.view, st.spans = t.composeView(st)
	}

	notice := t.fetchNotice(st.target, rs.Running, w)
	queued := renderQueuedBar(t.client.Queued(st.target), t.client.DeferredCount(st.target), w)

	// 启动后读取网关就绪态：有 Agent 直接按 last_agent -> main -> 首个建立视图目标；
	// 尚无可用模型时自动弹出一次可取消的 /model 表单引导配置。
	var bootAgent string
	var bootPromptModel bool
	var agents []api.AgentSummary
	if !st.bootDone || !st.target.Valid() {
		if bs := t.client.Bootstrap(); bs.Ready {
			st.bootDone = true
			agents = bs.Agents
			if !bs.HasModels && !st.bootModelPrompted {
				bootPromptModel = true
				st.bootModelPrompted = true
			}
			if len(bs.Agents) > 0 && !st.target.Valid() {
				bootAgent = selectInitialAgentFrom(bs.Agents, t.preferredAgent)
			}
		}
	} else if t.agentList.isVisibleAtomic() {
		if bs := t.client.Bootstrap(); len(bs.Agents) > 0 {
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
		bootAgent:       bootAgent,
		bootPromptModel: bootPromptModel,
		agents:          agents,
	}, true
}
