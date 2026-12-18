package tui

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"HyperBot/service/api"
	"charm.land/glamour/v2"
	"github.com/alecthomas/chroma/v2/formatters"
	"github.com/alecthomas/chroma/v2/lexers"
)

type fakeSaveModelCall struct {
	agentID string
	preset  string
	vals    map[string]string
	isNew   bool
}

// fakeView 提供单测与基准使用的假网关实现。
type fakeView struct {
	records             []api.Record
	todos               []api.TodoItem
	queued              []string
	popCalls            int
	drainCalls          int
	interruptCalls      int
	config              *api.ConfigState
	models              []api.ModelPreset
	modelPresets        map[string]map[string]string
	bootstrap           *api.BootstrapState
	resumeItems         []api.ResumeItem
	updateConfig        func(vals map[string]string) error
	switchModelCalls    [][2]string
	switchModelErr      error
	saveModelCalls      []fakeSaveModelCall
	saveModelErr        error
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
}

var _ api.Client = (*fakeView)(nil)

func (f *fakeView) key(k api.SessionKey) api.SessionKey {
	f.lastKey = k
	return k
}
func (f *fakeView) Bootstrap() api.BootstrapState {
	if f.bootstrap == nil {
		return api.BootstrapState{
			State:  api.BootReady,
			Agents: []api.AgentSummary{{ID: "main", Name: "HyperBot", Model: "default"}},
		}
	}
	return *f.bootstrap
}
func (f *fakeView) Version(key api.SessionKey) uint64 {
	f.key(key)
	return 1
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
func (f *fakeView) ConfigState(agentID string) api.ConfigState {
	if f.config == nil {
		return api.ConfigState{State: api.BootReady}
	}
	return *f.config
}
func (f *fakeView) UpdateConfig(agentID string, vals map[string]string) error {
	if f.updateConfig != nil {
		return f.updateConfig(vals)
	}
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
	}
	return map[string]string{
		"model":            "deepseek-reasoner",
		"baseurl":          "https://api.deepseek.com",
		"apikey":           "sk-test",
		"apitype":          "openai",
		"contextwindow":    "1000000",
		"reasoning_effort": "",
		"vision":           "false",
	}, true
}
func (f *fakeView) SwitchModel(agentID, preset string) error {
	f.switchModelCalls = append(f.switchModelCalls, [2]string{agentID, preset})
	return f.switchModelErr
}
func (f *fakeView) SaveModelPreset(agentID, preset string, vals map[string]string, isNew bool) error {
	cp := make(map[string]string, len(vals))
	for k, v := range vals {
		cp[k] = v
	}
	f.saveModelCalls = append(f.saveModelCalls, fakeSaveModelCall{
		agentID: agentID,
		preset:  preset,
		vals:    cp,
		isNew:   isNew,
	})
	return f.saveModelErr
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

// buildSession 构造用于基准测试的模拟多轮对话记录。
func buildSession() []api.Record {
	var recs []api.Record
	msg := func(typ string, m api.Message) api.Record {
		return api.Record{Type: typ, Msg: &m}
	}
	typed := func(typ, text string) api.Record {
		return api.Record{Type: typ, Text: text}
	}

	tableRow := func(i int) string {
		return fmt.Sprintf("| 检查项%d Some Item | 状态 | 结果列放中英文混合长文本 Linux / amd64 用户 lfz 当前目录 /home/lfz/hyperbot 第 %d 行 |", i, i)
	}
	var table strings.Builder
	table.WriteString("| 检查项 | 状态 | 结果 |\n|---|---|---|\n")
	for i := 0; i < 10; i++ {
		table.WriteString(tableRow(i) + "\n")
	}

	diff := "--- a/x.go\n+++ b/x.go\n@@ -10,4 +10,6 @@\n ctx line here\n-old code one\n-old code two\n+new code one\n+new code two\n+new code three\n ctx line tail\n"
	code := strings.Repeat("func handler(n int) error {\n\tif n == 0 {\n\t\treturn nil\n\t}\n\treturn handler(n - 1)\n}\n\n", 12)
	output := ""
	for i := 0; i < 60; i++ {
		output += fmt.Sprintf("2026-10-13T12:21:%02d+08:00    DEBUG    processor/functioncall.go:2748    Executing tool write_file with args: {\"Path\": \"/home/lfz/hyperbot/x.go\"}\n", i%60)
	}
	thinking := strings.Repeat("用户要求自检。我需要逐项验证：环境、文件系统、记忆、定时任务。先并行调用 list_dir 与 glob 获取基线，再依次测试文件读写与编辑，最后清理测试产物。\n", 30)

	for turn := 0; turn < 20; turn++ {
		recs = append(recs, typed(api.RecUser, fmt.Sprintf("第 %d 轮：请做一次完整自检，包括环境、文件、记忆与定时任务", turn)))
		recs = append(recs, msg(api.RecMessage, api.Message{
			Role:             "assistant",
			ReasoningContent: thinking,
			ToolCalls: []api.ToolCallSpec{
				{ID: fmt.Sprintf("t%d-a", turn), Function: api.ToolFunction{Name: "edit_file", Arguments: fmt.Sprintf(`{"Path":"/home/lfz/hyperbot/service/main.go","Old":"x%d","New":"y%d"}`, turn, turn)}},
				{ID: fmt.Sprintf("t%d-b", turn), Function: api.ToolFunction{Name: "write_file", Arguments: fmt.Sprintf(`{"Path":"/tmp/x%d.go","Content":%s}`, turn, strconv.Quote(code))}},
				{ID: fmt.Sprintf("t%d-c", turn), Function: api.ToolFunction{Name: "command_run", Arguments: fmt.Sprintf(`{"Process":"bash","Args":["-c","tail -n 50 log%d.log"]}`, turn)}},
			},
		}))
		recs = append(recs, msg(api.RecMessage, api.Message{Role: "tool", ToolID: fmt.Sprintf("t%d-a", turn), Content: `{"Diff":` + strconv.Quote(diff) + `}`}))
		recs = append(recs, msg(api.RecMessage, api.Message{Role: "tool", ToolID: fmt.Sprintf("t%d-b", turn), Content: fmt.Sprintf(`{"BytesWritten":%d}`, len(code))}))
		recs = append(recs, msg(api.RecMessage, api.Message{Role: "tool", ToolID: fmt.Sprintf("t%d-c", turn), Content: fmt.Sprintf(`{"Status":"done","ExitCode":0,"Id":"p%d","Output":%s}`, turn, strconv.Quote(output))}))
		recs = append(recs, msg(api.RecMessage, api.Message{Role: "assistant", Content: "# 自检报告\n\n" + table.String() + "\n结论：全部正常。" + strings.Repeat(" 详细说明段落，包含中英文混合内容与 markdown 强调。", 20)}))
	}
	return recs
}

func newBenchTUI() *TUI {
	t := NewTui(&fakeView{records: buildSession()})
	t.width = 124
	t.height = 40
	return t
}

// BenchmarkComposeWarm 测量稳定状态下 composeView 的全量重放耗时。
func BenchmarkComposeWarm(b *testing.B) {
	t := newBenchTUI()
	st := newPullState()
	st.width = 120
	_, _ = t.composeView(st)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = t.composeView(st)
	}
}

// BenchmarkGlamourRendererBuild 测量单次构建 glamour 渲染器的开销。
func BenchmarkGlamourRendererBuild(b *testing.B) {
	for i := 0; i < b.N; i++ {
		r, err := glamour.NewTermRenderer(
			glamour.WithStyles(markdownStyle()),
			glamour.WithWordWrap(120),
		)
		if err != nil {
			b.Fatal(err)
		}
		_ = r
	}
}

// BenchmarkChromaLexerCreate 测量 chroma lexer 匹配与分析开销。
func BenchmarkChromaLexerCreate(b *testing.B) {
	for i := 0; i < b.N; i++ {
		l := lexers.Match("x.go")
		if l == nil {
			l = lexers.Analyse("func x() error { return nil }")
		}
		_ = l
	}
}

// BenchmarkChromaHighlightCold 测量单代码块冷高亮开销。
func BenchmarkChromaHighlightCold(b *testing.B) {
	code := strings.Repeat("func handler(n int) error {\n\tif n == 0 {\n\t\treturn nil\n\t}\n\treturn handler(n - 1)\n}\n\n", 6)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l := lexerFor("x.go", code)
		it, err := l.Tokenise(nil, code)
		if err != nil {
			b.Fatal(err)
		}
		f := formatters.Get("terminal16m")
		var buf bytes.Buffer
		if err := f.Format(&buf, codeStyle(), it); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkGlamourRenderBody 测量单条典型正文的 glamour 渲染开销。
func BenchmarkGlamourRenderBody(b *testing.B) {
	var body strings.Builder
	body.WriteString("# 自检报告\n\n| 检查项 | 状态 | 结果 |\n|---|---|---|\n")
	for i := 0; i < 10; i++ {
		body.WriteString("| 检查项 Some Item | 状态 | 中英文混合长文本 Linux / amd64 用户 lfz 目录 /home/lfz/hyperbot |\n")
	}
	body.WriteString("\n结论：全部正常。" + strings.Repeat(" 详细说明段落，中英文混合与强调。", 20))
	content := body.String()
	r, err := glamour.NewTermRenderer(glamour.WithStyles(markdownStyle()), glamour.WithWordWrap(120))
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := r.Render(content); err != nil {
			b.Fatal(err)
		}
	}
}
