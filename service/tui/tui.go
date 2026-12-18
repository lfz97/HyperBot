package tui

import (
	"strings"
	"sync/atomic"
	"time"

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

// TUI 实现 bubbletea Model，事件循环只消费渲染帧与终端事件，重组渲染在 pullCmd goroutine 执行。
type TUI struct {
	engine EngineView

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
	cfgPage     *configPage

	// target 是 TUI 持有的视图三元组：事件循环整体替换指针，pull goroutine 每帧原子读一次快照。
	target atomic.Pointer[sessionTarget]
	// bannerGen 由配置应用等事件循环动作递增，pull goroutine 据此刷新横幅缓存。
	bannerGen atomic.Uint64
	// localNotice 保存纯客户端交互触发的短时通知，按时间戳与网关通知比较新旧。
	localNotice atomic.Pointer[wireNotice]
	// agentLabel 缓存当前 Agent 展示名：事件循环写，pull goroutine 无锁读以扣减提示宽度。
	agentLabel atomic.Pointer[string]
	// userID 在启动时初始化并作为默认用户标识；cursor/agents 仅在事件循环内读写。
	userID string
	cursor map[string]string
	agents []wireAgent

	// expand 跨事件循环与 pull goroutine 并发访问（互斥锁保护），spans/anchor 仅在事件循环读写。
	expand       *expandState
	spans        []blockSpan
	anchor       *scrollAnchor
	forceCompose atomic.Bool // 绕过 compose 节流以即时反馈点击或重置

	pull *pullState

	toolRender *toolRenderer

	// 以下状态仅在事件循环内读写。
	viewText     string
	todoText     string
	queuedText   string
	running      bool
	fatalHandled bool
	waitingKey   bool
}

// NewTui 组装主界面与子组件，并注入引擎状态源。
func NewTui(view EngineView, opts ...Option) *TUI {
	t := &TUI{
		leftPadding:  2,
		rightPadding: 2,
		vp:           NewPrettyViewport(0, 1),
		slashPopup:   newSlashPopup(),
		bottom: &bottom{
			spinner: NewSpinner(defaultDynamicSpinner, defaultStaticSpinner,
				60*time.Millisecond),
		},
		engine:      view,
		resume:      newResumeList(),
		agentList:   newAgentList(),
		agentCreate: newAgentCreatePage(),
		modelList:   newModelList(),
		cfgPage:     newConfigPage(),
		pull:        newPullState(),
		expand:      newExpandState(),
		toolRender:  newToolRenderer(paramMappers),
	}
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
	ta, tacmd := NewPrettyTextArea(0, 1, 0)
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
		if t.cfgPage.isVisible() {
			// 配置页粘贴时清空预填值再覆盖，二选一项无输入框直接忽略。
			if f := t.cfgPage.fields[t.cfgPage.focus]; !f.isChoice() {
				f.input.Reset()
				f.input, cmd = f.input.Update(m)
			}
			return t, cmd
		}
		if t.agentCreate != nil && t.agentCreate.isVisible() {
			if !t.agentCreate.busy {
				t.agentCreate.input.Reset()
				t.agentCreate.input, cmd = t.agentCreate.input.Update(m)
			}
			return t, cmd
		}
		t.ta, cmd = t.ta.Update(m)
		t.recalcComponentSize()
		return t, cmd

	case tea.WindowSizeMsg:
		t.width = m.Width
		t.height = m.Height
		t.applyViewText(t.viewText)
		t.recalcComponentSize()
		return t, nil

	case tea.MouseWheelMsg:
		t.vp, cmd = t.vp.Update(m)
		t.recalcComponentSize()
		return t, cmd

	case tea.MouseClickMsg:
		return t.mouseClickHandler(m)

	case sp.TickMsg:
		cmd := t.bottom.spinner.Update(m)
		t.recalcComponentSize()
		return t, cmd

	case resumeLoadedMsg:
		t.resume.busy = false
		if m.err == nil && (len(m.items) > 0 || m.fromToggle) {
			t.resume.setItems(m.items, m.allWorkspaces)
			t.resume.visible = true
		}
		return t, nil

	case sessionCheckedOutMsg:
		t.resume.busy = false
		t.resume.visible = false
		if m.err == nil && m.target.valid() {
			t.setTarget(m.target)
			t.resetExpand() // 换会话后历史已替换，须同步作废展开态并强制重组
		}
		t.vp.GotoBottom()
		t.recalcComponentSize()
		return t, nil

	case configAppliedMsg:
		page := t.cfgPage
		page.busy = false
		if m.err != nil {
			page.errText = m.err.Error()
			return t, nil
		}
		page.visible = false
		page.returnToModels = false
		t.syncBootstrapMeta()
		t.bannerGen.Add(1)
		t.forceCompose.Store(true)
		t.vp.GotoBottom()
		t.recalcComponentSize()
		return t, nil

	case modelSwitchedMsg:
		if ml := t.modelList; ml != nil {
			ml.busy = false
			if m.err != nil {
				if ml.isVisible() {
					ml.errText = m.err.Error()
				}
				return t, nil
			}
			ml.visible = false
			ml.errText = ""
		} else if m.err != nil {
			return t, nil
		}
		t.syncBootstrapMeta()
		t.bannerGen.Add(1)
		t.forceCompose.Store(true)
		t.vp.GotoBottom()
		t.recalcComponentSize()
		return t, nil

	case modelSavedMsg:
		page := t.cfgPage
		page.busy = false
		if m.err != nil {
			page.errText = m.err.Error()
			return t, nil
		}
		page.visible = false
		page.returnToModels = false
		t.syncBootstrapMeta()
		t.bannerGen.Add(1)
		t.forceCompose.Store(true)
		t.vp.GotoBottom()
		t.recalcComponentSize()
		return t, nil

	case reloadDoneMsg:
		if m.err == nil {
			cur := t.currentTarget().agentID
			if bs, ok := t.syncBootstrapMeta(); ok && cur != "" && !t.hasAgent(cur) && len(bs.Agents) > 0 {
				t.enterAgent(bs.Agents[0].ID)
			}
			t.bannerGen.Add(1)
			t.forceCompose.Store(true)
			t.vp.GotoBottom()
			t.recalcComponentSize()
		}
		return t, nil

	case agentCreatedMsg:
		wasModal := false
		if p := t.agentCreate; p != nil {
			wasModal = p.isVisible()
			p.busy = false
			if m.err != nil {
				if wasModal {
					p.errText = m.err.Error()
				} else {
					t.setLocalNotice("warning", "agent_create_failed", map[string]string{"err": m.err.Error()})
				}
				return t, nil
			}
			p.visible = false
			p.errText = ""
			p.input.Blur()
		} else if m.err != nil {
			t.setLocalNotice("warning", "agent_create_failed", map[string]string{"err": m.err.Error()})
			return t, nil
		}
		t.syncBootstrapMeta()
		t.enterAgent(m.agentID)
		t.setLocalNotice("success", "agent_created", map[string]string{"id": m.agentID})
		t.bannerGen.Add(1)
		t.forceCompose.Store(true)
		t.vp.GotoBottom()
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

// Run 启动 bubbletea 事件循环并阻塞至退出。
func (t *TUI) Run() {
	if _, err := tea.NewProgram(t).Run(); err != nil {
		panic("Error running application: " + err.Error())
	}
}
