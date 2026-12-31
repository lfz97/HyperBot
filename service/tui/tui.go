package tui

import (
	"strings"
	"sync/atomic"
	"time"

	"HyperBot/service/api"
	"charm.land/bubbles/v2/cursor"
	sp "charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"github.com/google/uuid"
)

// Option 配置 TUI 初始化参数。
type Option func(*TUI)

// WithUserID 为 TUI 显式注入用户标识（未传或为空时回退内存生成 UUID）。
func WithUserID(userID string) Option {
	return func(t *TUI) {
		t.userID = strings.TrimSpace(userID)
	}
}

// WithLastAgent 为 TUI 注入上次使用的 AgentID（来自 tui.json），启动时优先直接进入该 Agent。
func WithLastAgent(agentID string) Option {
	return func(t *TUI) {
		id := strings.TrimSpace(agentID)
		t.preferredAgent = id
		t.lastSavedAgent = id
	}
}

// WithOnAgentChange 注册当前 Agent 变更时的回调（用于将 last_agent 持久化回 tui.json）。
func WithOnAgentChange(fn func(agentID string)) Option {
	return func(t *TUI) {
		t.onAgentChange = fn
	}
}

// TUI 实现 bubbletea Model，事件循环只消费渲染帧与终端事件，重组渲染在 pullCmd goroutine 执行。
type TUI struct {
	client api.Client

	vp viewport.Model
	ta textarea.Model

	width  int
	height int

	leftPadding  int
	rightPadding int

	slashPopup  *slashPopup
	bottom      *bottom
	resume      *resumeList
	agentList   *agentList
	agentCreate *agentCreatePage
	modelList   *modelList
	imList      *imList
	imPage      *imPage
	imRouteList *imRouteList
	imRoutePage *imRoutePage
	modelPage   *modelPage
	statusModal *statusModal
	modals      []modalOverlay

	// target 是 TUI 持有的视图三元组：事件循环整体替换指针，pull goroutine 每帧原子读一次快照。
	target atomic.Pointer[api.SessionKey]
	// bannerGen 由配置应用等事件循环动作递增，pull goroutine 据此刷新横幅缓存。
	bannerGen atomic.Uint64
	// localNotice 保存纯客户端交互触发的短时通知，按时间戳与网关通知比较新旧。
	localNotice atomic.Pointer[api.Notice]
	// agentLabel 缓存当前 Agent 展示名：事件循环写，pull goroutine 无锁读以扣减提示宽度。
	agentLabel atomic.Pointer[string]
	// userID / preferredAgent 在启动期初始化后只读；cursor / agents / lastSavedAgent 仅事件循环读写。
	userID         string
	preferredAgent string
	lastSavedAgent string
	onAgentChange  func(agentID string)
	cursor         map[string]string
	agents         []api.AgentSummary

	// expand 跨事件循环与 pull goroutine 并发访问（互斥锁保护），spans/anchor 仅在事件循环读写。
	expand       *expandState
	spans        []blockSpan
	anchor       *scrollAnchor
	forceCompose atomic.Bool // 绕过 compose 节流以即时反馈点击或重置

	pull *pullState

	toolRenderer *toolRenderer

	// 以下状态仅在事件循环内读写。
	viewText       string
	todoText       string
	queuedText     string
	running        bool
	sel            vpSelection
	clipboardWrite func(string)
}

// NewTUI 组装主界面与子组件，并注入客户端状态源。
func NewTUI(client api.Client, opts ...Option) *TUI {
	t := &TUI{
		leftPadding:  2,
		rightPadding: 2,
		vp:           newViewport(0, 1),
		slashPopup:   newSlashPopup(),
		bottom: &bottom{
			spinner: newSpinner(defaultDynamicSpinner, defaultStaticSpinner,
				60*time.Millisecond),
		},
		client:         client,
		resume:         newResumeList(),
		agentList:      newAgentList(),
		agentCreate:    newAgentCreatePage(),
		modelList:      newModelList(),
		imList:         newIMList(),
		imPage:         newIMPage(),
		imRouteList:    newIMRouteList(),
		imRoutePage:    newIMRoutePage(),
		modelPage:      newModelPage(),
		statusModal:    newStatusModal(),
		pull:           newPullState(),
		expand:         newExpandState(),
		toolRenderer:   newToolRenderer(paramMappers),
		clipboardWrite: writeLocalClipboard,
	}
	t.modals = []modalOverlay{t.modelPage, t.imPage, t.imRoutePage, t.imRouteList, t.agentCreate, t.modelList, t.imList, t.agentList, t.statusModal, t.slashPopup, t.resume}
	for _, opt := range opts {
		if opt != nil {
			opt(t)
		}
	}
	if strings.TrimSpace(t.userID) == "" {
		t.userID = uuid.NewString()
	}
	return t
}

// Init 初始化输入框并启动 pull 状态拉取链。
func (t *TUI) Init() tea.Cmd {
	ta, tacmd := newMainTextArea(0, 1, 0)
	t.ta = ta
	return tea.Batch(tacmd, t.pullCmd())
}

// Update 分发帧消息与终端事件并透传子命令。
func (t *TUI) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch m := msg.(type) {
	case frameMsg:
		return t.applyFrame(m)

	case cursor.BlinkMsg:
		t.ta, cmd = t.ta.Update(m)
		return t, cmd

	case tea.KeyPressMsg: // 仅处理按下事件，避免 kitty 协议的 release 事件重复触发提交
		return t.keyMsgHandler(m)

	case tea.PasteMsg:
		if modal := t.activeModal(); modal != nil {
			return modal.handlePaste(t, m)
		}
		return t.updateMainInput(m)

	case tea.WindowSizeMsg:
		t.width = m.Width
		t.height = m.Height
		t.sel.clear()
		t.applyViewText(t.viewText)
		t.recalcComponentSize()
		return t, nil

	case tea.MouseWheelMsg:
		t.vp, cmd = t.vp.Update(m)
		if t.sel.pressed && !t.hasVisibleModal() {
			t.updateSelectionFocus(m.X, m.Y)
		}
		t.recalcComponentSize()
		return t, cmd

	case tea.MouseClickMsg:
		return t.mouseClickHandler(m)

	case tea.MouseMotionMsg:
		return t.mouseMotionHandler(m)

	case tea.MouseReleaseMsg:
		return t.mouseReleaseHandler(m)

	case sp.TickMsg:
		cmd := t.bottom.spinner.Update(m)
		t.recalcComponentSize()
		return t, cmd

	case resumeLoadedMsg:
		t.resume.busy = false
		if len(m.items) > 0 || m.fromToggle {
			t.resume.setItems(m.items, m.allWorkspaces)
			t.resume.visible = true
		}
		return t, nil

	case sessionCheckedOutMsg:
		t.resume.busy = false
		t.resume.visible = false
		if m.err == nil && m.target.Valid() {
			t.setTarget(m.target)
			t.resetExpand() // 换会话后历史已替换，须同步作废展开态并强制重组
		}
		t.vp.GotoBottom()
		t.recalcComponentSize()
		return t, nil

	case modelSavedMsg:
		page := t.modelPage
		page.busy = false
		if m.err != nil {
			page.errText = m.err.Error()
			return t, nil
		}
		page.visible = false
		page.returnToModels = false
		bs := t.syncBootstrapMeta()
		if !t.currentTarget().Valid() && len(bs.Agents) > 0 {
			t.enterAgent(selectInitialAgentFrom(bs.Agents, t.preferredAgent))
		}
		t.refreshAfterMutation(false)
		return t, nil

	case modelSwitchedMsg:
		ml := t.modelList
		ml.busy = false
		if m.err != nil {
			if ml.isVisible() {
				ml.errText = m.err.Error()
			}
			return t, nil
		}
		ml.visible = false
		ml.errText = ""
		t.refreshAfterMutation(true)
		return t, nil

	case modelDeletedMsg:
		ml := t.modelList
		ml.busy = false
		if m.err != nil {
			if ml.isVisible() {
				ml.errText = m.err.Error()
			}
			return t, nil
		}
		ml.errText = ""
		ml.setItems(t.client.Models(t.currentTarget().AgentID))
		t.recalcComponentSize()
		return t, nil

	case imSavedMsg:
		p := t.imPage
		p.busy = false
		if m.err != nil {
			if p.isVisible() {
				p.errText = m.err.Error()
			}
			return t, nil
		}
		p.visible = false
		p.returnToList = false
		p.errText = ""
		t.recalcComponentSize()
		return t, nil

	case imListActionMsg:
		il := t.imList
		il.busy = false
		if m.err != nil {
			if il.isVisible() {
				il.errText = m.err.Error()
			}
			return t, nil
		}
		il.errText = ""
		if m.keepOpen && il.isVisible() {
			il.setItems(t.client.IMChannels(il.agentID))
		} else {
			il.visible = false
		}
		t.recalcComponentSize()
		return t, nil

	case imRouteSavedMsg:
		p := t.imRoutePage
		p.busy = false
		if m.err != nil {
			if p.isVisible() {
				p.errText = m.err.Error()
			}
			return t, nil
		}
		p.visible = false
		p.errText = ""
		t.openIMRoutes(p.returnAgentID, p.defaultChannel)
		t.recalcComponentSize()
		return t, nil

	case imRouteDeletedMsg:
		rl := t.imRouteList
		rl.busy = false
		if m.err != nil {
			if rl.isVisible() {
				rl.errText = m.err.Error()
			}
			return t, nil
		}
		rl.errText = ""
		rl.setItems(t.client.IMRoutes())
		t.recalcComponentSize()
		return t, nil

	case reloadDoneMsg:
		if m.err == nil {
			cur := t.currentTarget().AgentID
			if bs := t.syncBootstrapMeta(); cur != "" && !t.hasAgent(cur) && len(bs.Agents) > 0 {
				t.enterAgent(bs.Agents[0].ID)
			}
			t.refreshAfterMutation(false)
		}
		return t, nil

	case agentCreatedMsg:
		p := t.agentCreate
		wasModal := p.isVisible()
		p.busy = false
		if m.err != nil {
			if wasModal {
				p.errText = m.err.Error()
			} else {
				t.setLocalNotice(api.NoticeWarning, api.NoticeCodeAgentCreateFailed, map[string]string{"err": m.err.Error()})
			}
			return t, nil
		}
		p.visible = false
		p.returnToAgents = false
		p.errText = ""
		p.input.Blur()
		t.syncBootstrapMeta()
		t.enterAgent(m.agentID)
		t.setLocalNotice(api.NoticeSuccess, api.NoticeCodeAgentCreated, map[string]string{api.NoticeParamAgentID: m.agentID})
		t.refreshAfterMutation(false)
		return t, nil

	case agentDeletedMsg:
		al := t.agentList
		al.busy = false
		al.confirmDeleteID = ""
		if m.err != nil {
			if al.isVisible() {
				al.errText = m.err.Error()
			}
			return t, nil
		}
		al.errText = ""
		bs := t.syncBootstrapMeta()
		if t.currentTarget().AgentID == m.agentID && len(bs.Agents) > 0 {
			t.enterAgent(bs.Agents[0].ID)
		}
		t.setLocalNotice(api.NoticeSuccess, api.NoticeCodeAgentDeleted, map[string]string{api.NoticeParamAgentID: m.agentID})
		al.currentID = t.currentTarget().AgentID
		al.updateItems(bs.Agents)
		t.refreshAfterMutation(false)
		return t, nil

	case roomStatusLoadedMsg:
		t.statusModal.busy = false
		if m.target == t.currentTarget() {
			if m.auto && !t.statusModal.visible {
				return t, nil
			}
			if !t.statusModal.visible {
				t.statusModal.vp.GotoTop()
			}
			t.statusModal.status = m.status
			t.statusModal.lastRefresh = time.Now()
			t.statusModal.visible = true
		}
		t.recalcComponentSize()
		return t, nil

	case pullSkipMsg: // 坏帧保活，仅续拉取链
		return t, t.pullCmd()

	}
	return t, nil
}

// View 构建并配置全屏终端视图。
func (t *TUI) View() tea.View {
	v := tea.NewView(t.draw())
	v.MouseMode = tea.MouseModeCellMotion
	v.AltScreen = true
	return v
}

func (t *TUI) refreshAfterMutation(syncMeta bool) {
	if syncMeta {
		t.syncBootstrapMeta()
	}
	t.bannerGen.Add(1)
	t.forceCompose.Store(true)
	t.vp.GotoBottom()
	t.recalcComponentSize()
}

// Run 启动 bubbletea 事件循环并阻塞至退出。
func (t *TUI) Run() {
	if _, err := tea.NewProgram(t).Run(); err != nil {
		panic("Error running application: " + err.Error())
	}
}
