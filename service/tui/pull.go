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
	seenVersion   uint64
	pending       bool
	lastCompose   time.Time
	composedWidth int             // 0 表示尚未排版，宽度变化时强制重组
	bannerInfo    wireStartupInfo // 保留结构化数据以便 resize 时重排
	banner        string
	bannerDone    bool
	bootDone      bool // 离开 booting 态后停拉首次启动状态
	lastFatal     *wireFatal
	view          string
	spans         []blockSpan
	todo          string
	expandVer     uint64 // 本次重组起点的展开版本
	width         int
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

// pullOnce 拉取引擎状态并按需重组视图，返回组装好的帧及是否成功。
func (t *TUI) pullOnce(w int) (frameMsg, bool) {
	st := t.pull
	st.width = w

	if t.forceCompose.CompareAndSwap(true, false) { // 点击或重置后绕过节流立即重组
		st.pending = true
		st.lastCompose = time.Time{}
	}

	rs, ok := t.fetchRunState()
	if !ok {
		return frameMsg{}, false
	}

	if !st.bannerDone && w > 0 {
		if info, ok := t.fetchStartupInfo(); ok {
			st.bannerDone = true
			st.bannerInfo = info
			st.banner = composeBanner(info, w)
			st.pending = true
		}
	}

	if ver := t.fetchVersion(); ver != st.seenVersion {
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

	notice := t.fetchNotice(rs.Running, w)

	// 启动后轮询配置阶段状态，离开 booting 态即停止；config 态由 bootField 触发首次配置页。
	var bootField map[string]string
	if !st.bootDone {
		if cs, ok := t.fetchConfigState(); ok && cs.State != "booting" {
			st.bootDone = true
			if cs.State == "config" {
				bootField = cs.Fields
			}
		}
	}

	return frameMsg{
		view:      st.view,
		spans:     st.spans,
		expandVer: st.expandVer,
		todo:      st.todo,
		notice:    notice,
		running:   rs.Running,
		fatal:     rs.Fatal,
		bootField: bootField,
	}, true
}
