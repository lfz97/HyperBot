package tui

import (
	"maps"
	"strings"
	"testing"

	"HyperBot/service/api"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

type fakeSaveModelCall struct {
	agentID string
	preset  string
	fields  map[string]string
	isNew   bool
}

// fakeView 提供单测与基准使用的假网关实现。
type fakeView struct {
	records             []api.Record
	todos               []api.TodoItem
	queued              []string
	deferred            int
	roomStatus          *api.RoomBufferStatus
	popCalls            int
	drainCalls          int
	interruptCalls      int
	models              []api.ModelPreset
	modelPresets        map[string]map[string]string
	bootstrap           *api.BootstrapState
	resumeItems         []api.ResumeItem
	switchModelCalls    [][2]string
	switchModelErr      error
	saveModelCalls      []fakeSaveModelCall
	saveModelErr        error
	deleteModelCalls    []string
	deleteModelErr      error
	imTypes             []api.IMTypeSpec
	imChannels          []api.IMChannelSummary
	imFields            map[string]map[string]string
	bindIMCalls         [][2]string
	bindIMErr           error
	unbindIMCalls       []string
	unbindIMErr         error
	saveIMCalls         []fakeSaveIMCall
	saveIMErr           error
	deleteIMCalls       []string
	deleteIMErr         error
	imRoutes            []api.IMRoute
	saveIMRouteCalls    []api.IMRoute
	saveIMRouteErr      error
	deleteIMRouteCalls  [][3]string
	deleteIMRouteErr    error
	denyNew             bool
	denyClear           bool
	newCalls            int
	clearCalls          int
	openErr             error
	lastKey             api.SessionKey
	openedKeys          []api.SessionKey
	resumeAllWorkspaces bool
	reloadCalls         []string
	reloadErr           error
	createAgentCalls    []string
	createAgent         func(name string) (string, error)
	deleteAgentCalls    []string
	deleteAgentErr      error
}

var _ api.Client = (*fakeView)(nil)

func (f *fakeView) key(k api.SessionKey) api.SessionKey {
	f.lastKey = k
	return k
}
func (f *fakeView) Bootstrap() api.BootstrapState {
	if f.bootstrap == nil {
		return api.BootstrapState{
			Ready:     true,
			HasModels: true,
			Agents:    []api.AgentSummary{{ID: "main", Name: "HyperBot", Model: "default"}},
		}
	}
	return *f.bootstrap
}
func (f *fakeView) Records(key api.SessionKey) []api.Record {
	f.key(key)
	return f.records
}
func (f *fakeView) RunState(key api.SessionKey) api.RunState {
	f.key(key)
	return api.RunState{Running: false}
}
func (f *fakeView) Notice(key api.SessionKey) api.Notice {
	f.key(key)
	return api.Notice{Kind: api.NoticeNone}
}
func (f *fakeView) StartupInfo(agentID, sessionID string) (api.StartupInfo, bool) {
	return api.StartupInfo{}, false
}
func (f *fakeView) Todo(key api.SessionKey) []api.TodoItem {
	f.key(key)
	return f.todos
}
func (f *fakeView) Queued(key api.SessionKey) []string {
	f.key(key)
	if len(f.queued) == 0 {
		return nil
	}
	return append([]string(nil), f.queued...)
}
func (f *fakeView) DeferredCount(key api.SessionKey) int {
	f.key(key)
	return f.deferred
}
func (f *fakeView) RoomStatus(key api.SessionKey) api.RoomBufferStatus {
	f.key(key)
	if f.roomStatus != nil {
		return *f.roomStatus
	}
	return api.RoomBufferStatus{
		SessionKey:  key,
		Queued:      append([]string(nil), f.queued...),
		QueuedMax:   3,
		WorkerMax:   16,
		DeferredMax: 16,
	}
}
func (f *fakeView) SkillItems(agentID string) []api.SkillItem { return nil }
func (f *fakeView) SubmitInput(key api.SessionKey, line string) bool {
	f.key(key)
	return true
}
func (f *fakeView) PopLastQueued(key api.SessionKey) (string, bool) {
	f.key(key)
	f.popCalls++
	if len(f.queued) == 0 {
		return "", false
	}
	last := f.queued[len(f.queued)-1]
	f.queued = f.queued[:len(f.queued)-1]
	return last, true
}
func (f *fakeView) DrainQueued(key api.SessionKey) []string {
	f.key(key)
	f.drainCalls++
	if len(f.queued) == 0 {
		return nil
	}
	out := append([]string(nil), f.queued...)
	f.queued = nil
	return out
}
func (f *fakeView) InterruptAndDrainQueued(key api.SessionKey) ([]string, bool) {
	f.key(key)
	f.interruptCalls++
	if len(f.queued) == 0 {
		return nil, true
	}
	out := append([]string(nil), f.queued...)
	f.queued = nil
	return out, true
}
func (f *fakeView) NewSession(key api.SessionKey) bool {
	f.key(key)
	f.newCalls++
	return !f.denyNew
}
func (f *fakeView) ClearRecords(key api.SessionKey) bool {
	f.key(key)
	f.clearCalls++
	return !f.denyClear
}
func (f *fakeView) ListResumeItems(key api.SessionKey, allWorkspaces bool) []api.ResumeItem {
	f.key(key)
	f.resumeAllWorkspaces = allWorkspaces
	return f.resumeItems
}
func (f *fakeView) CheckoutSession(key api.SessionKey) error {
	k := f.key(key)
	f.openedKeys = append(f.openedKeys, k)
	return f.openErr
}
func (f *fakeView) StartGoal(key api.SessionKey, objective string) error {
	f.key(key)
	return nil
}
func (f *fakeView) Models(agentID string) []api.ModelPreset {
	if f.models == nil {
		return []api.ModelPreset{{
			Preset:        "default",
			Model:         "deepseek-reasoner",
			APIType:       "openai",
			ContextWindow: 1000000,
			Vision:        false,
			Current:       true,
		}}
	}
	return f.models
}
func (f *fakeView) ModelPresetFields(preset string) (map[string]string, bool) {
	if f.modelPresets != nil {
		if fields, ok := f.modelPresets[preset]; ok {
			return fields, true
		}
		return nil, false
	}
	return defaultTestModelFields("sk-test", ""), true
}
func (f *fakeView) SwitchModel(agentID, preset string) error {
	f.switchModelCalls = append(f.switchModelCalls, [2]string{agentID, preset})
	return f.switchModelErr
}
func (f *fakeView) SaveModelPreset(agentID, preset string, fields map[string]string, isNew bool) error {
	f.saveModelCalls = append(f.saveModelCalls, fakeSaveModelCall{
		agentID: agentID,
		preset:  preset,
		fields:  maps.Clone(fields),
		isNew:   isNew,
	})
	return f.saveModelErr
}
func (f *fakeView) DeleteModelPreset(preset string) error {
	f.deleteModelCalls = append(f.deleteModelCalls, preset)
	return f.deleteModelErr
}

type fakeSaveIMCall struct {
	agentID string
	name    string
	fields  map[string]string
	isNew   bool
}

func defaultTestQQIMTypeSpec() api.IMTypeSpec {
	return api.IMTypeSpec{
		Type:               api.IMPlatformQQ,
		DisplayName:        "QQ Bot",
		SenderIDLabel:      "user_openid",
		SupportedChatTypes: []string{"c2c"},
		Fields: []api.IMFieldSpec{
			{
				Key:         api.IMFieldAppID,
				Label:       "App ID",
				Placeholder: "e.g. 102000001",
				Prompt:      "QQ App ID",
				Required:    true,
			},
			{
				Key:         api.IMFieldAppSecret,
				Label:       "App Secret",
				Placeholder: "secret or ${QQBOT_APP_SECRET}",
				Prompt:      "QQ App Secret (literal or ${ENV_VAR})",
				Required:    true,
				Secret:      true,
			},
			{
				Key:         api.IMFieldAllowUsers,
				Label:       "Allow Users",
				Placeholder: "openid1, openid2 (empty=reply openid, *=all)",
				Prompt:      "Allow users (comma-separated IDs, or * for all)",
				Default:     "*",
				AppendPaste: true,
			},
			{
				Key:     api.IMFieldEnabled,
				Label:   "Enabled",
				Choices: []string{"true", "false"},
				Default: "true",
			},
		},
	}
}

func defaultTestTelegramIMTypeSpec() api.IMTypeSpec {
	return api.IMTypeSpec{
		Type:               api.IMPlatformTelegram,
		DisplayName:        "Telegram",
		SenderIDLabel:      "user_id",
		SupportedChatTypes: []string{"c2c"},
		Fields: []api.IMFieldSpec{
			{
				Key:         api.IMFieldBotToken,
				Label:       "Bot Token",
				Placeholder: "123456:ABC... or ${TELEGRAM_BOT_TOKEN}",
				Prompt:      "Telegram Bot Token (<bot_id>:<secret> or ${ENV_VAR})",
				Required:    true,
				Secret:      true,
			},
			{
				Key:         api.IMFieldProxy,
				Label:       "Proxy",
				Placeholder: "optional: http:// or socks5:// (empty=env)",
				Prompt:      "Proxy URL (optional, e.g. http://127.0.0.1:7890)",
			},
			{
				Key:         api.IMFieldAllowUsers,
				Label:       "Allow Users",
				Placeholder: "user_id1, user_id2 (empty=reply id, *=all)",
				Prompt:      "Allow users (comma-separated IDs, or * for all)",
				Default:     "*",
				AppendPaste: true,
			},
			{
				Key:     api.IMFieldEnabled,
				Label:   "Enabled",
				Choices: []string{"true", "false"},
				Default: "true",
			},
		},
	}
}

func defaultTestDingTalkIMTypeSpec() api.IMTypeSpec {
	return api.IMTypeSpec{
		Type:               api.IMPlatformDingTalk,
		DisplayName:        "DingTalk",
		SenderIDLabel:      "staff_id",
		SupportedChatTypes: []string{"c2c", "group"},
		Fields: []api.IMFieldSpec{
			{
				Key:         api.IMFieldClientID,
				Label:       "Client ID",
				Placeholder: "dingxxxx (AppKey)",
				Prompt:      "DingTalk Client ID (AppKey)",
				Required:    true,
			},
			{
				Key:         api.IMFieldClientSecret,
				Label:       "Client Secret",
				Placeholder: "secret or ${DINGTALK_CLIENT_SECRET}",
				Prompt:      "DingTalk Client Secret (literal or ${ENV_VAR})",
				Required:    true,
				Secret:      true,
			},
			{
				Key:         api.IMFieldRobotCode,
				Label:       "Robot Code",
				Placeholder: "dingxxxx (from Robot settings)",
				Prompt:      "DingTalk Robot Code",
				Required:    true,
			},
			{
				Key:         api.IMFieldAllowUsers,
				Label:       "Allow Users",
				Placeholder: "staff_id1, staff_id2 (empty=reply staff_id, *=all)",
				Prompt:      "Allow users (comma-separated IDs, or * for all)",
				Default:     "*",
				AppendPaste: true,
			},
			{
				Key:     api.IMFieldEnabled,
				Label:   "Enabled",
				Choices: []string{"true", "false"},
				Default: "true",
			},
		},
	}
}

func (f *fakeView) IMTypes() []api.IMTypeSpec {
	if f.imTypes != nil {
		return append([]api.IMTypeSpec(nil), f.imTypes...)
	}
	return []api.IMTypeSpec{defaultTestQQIMTypeSpec()}
}
func (f *fakeView) IMChannels(agentID string) []api.IMChannelSummary {
	if f.imChannels != nil {
		return append([]api.IMChannelSummary(nil), f.imChannels...)
	}
	return nil
}
func (f *fakeView) IMChannelFields(name string) (map[string]string, bool) {
	if f.imFields != nil {
		if fields, ok := f.imFields[name]; ok {
			return maps.Clone(fields), true
		}
		return nil, false
	}
	return nil, false
}
func (f *fakeView) BindIMChannel(agentID, name string) error {
	f.bindIMCalls = append(f.bindIMCalls, [2]string{agentID, name})
	return f.bindIMErr
}
func (f *fakeView) UnbindIMChannel(agentID string) error {
	f.unbindIMCalls = append(f.unbindIMCalls, agentID)
	return f.unbindIMErr
}
func (f *fakeView) SaveIMChannel(agentID, name string, fields map[string]string, isNew bool) error {
	f.saveIMCalls = append(f.saveIMCalls, fakeSaveIMCall{
		agentID: agentID,
		name:    name,
		fields:  maps.Clone(fields),
		isNew:   isNew,
	})
	return f.saveIMErr
}
func (f *fakeView) DeleteIMChannel(name string) error {
	f.deleteIMCalls = append(f.deleteIMCalls, name)
	return f.deleteIMErr
}
func (f *fakeView) IMRoutes() []api.IMRoute {
	return append([]api.IMRoute(nil), f.imRoutes...)
}
func (f *fakeView) SaveIMRoute(route api.IMRoute) error {
	f.saveIMRouteCalls = append(f.saveIMRouteCalls, route)
	return f.saveIMRouteErr
}
func (f *fakeView) DeleteIMRoute(channel, chatType, peerID string) error {
	f.deleteIMRouteCalls = append(f.deleteIMRouteCalls, [3]string{channel, chatType, peerID})
	return f.deleteIMRouteErr
}

func (f *fakeView) Reload(agentID string) error {
	f.reloadCalls = append(f.reloadCalls, agentID)
	return f.reloadErr
}
func (f *fakeView) CreateAgent(name string) (string, error) {
	f.createAgentCalls = append(f.createAgentCalls, name)
	if f.createAgent != nil {
		return f.createAgent(name)
	}
	return "agent-new", nil
}
func (f *fakeView) DeleteAgent(agentID string) error {
	f.deleteAgentCalls = append(f.deleteAgentCalls, agentID)
	return f.deleteAgentErr
}

func defaultTestModelFields(apiKey, reasoning string) map[string]string {
	return map[string]string{
		api.ModelFieldModel:           "deepseek-reasoner",
		api.ModelFieldBaseURL:         "https://api.deepseek.com",
		api.ModelFieldAPIKey:          apiKey,
		api.ModelFieldAPIType:         "openai",
		api.ModelFieldContextWindow:   "1000000",
		api.ModelFieldReasoningEffort: reasoning,
		api.ModelFieldVision:          "false",
	}
}

func specialKey(code rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: code} }

// assertNoWideLine 断言逐行显示宽度不超过 limit。
func assertNoWideLine(t *testing.T, out string, limit int) {
	t.Helper()
	for i, ln := range strings.Split(out, "\n") {
		if w := ansi.StringWidth(ln); w > limit {
			t.Fatalf("line %d overflows (width %d > %d): %q", i, w, limit, ansi.Strip(ln))
		}
	}
}

func engineWireToolRecord(_ *testing.T, typ string, m api.Message) api.Record {
	return api.Record{Type: typ, Msg: &m}
}
