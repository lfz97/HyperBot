package tui

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"bytes"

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
	records             []string
	todoJSON            string
	queuedJSON          string
	queued              []string
	popCalls            int
	drainCalls          int
	interruptCalls      int
	configJSON          string
	modelsJSON          string
	modelPresetJSON     map[string]string
	bootstrapJSON       string
	resumeJSON          string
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
	lastKey             sessionTarget
	openedKeys          []sessionTarget
	resumeAllWorkspaces bool
	reloadCalls         []string
	reloadErr           error
	createAgentCalls    []string
	createAgent         func(name string) (string, error)
}

func (f *fakeView) key(agentID, userID, sessionID string) sessionTarget {
	k := sessionTarget{agentID: agentID, userID: userID, sessionID: sessionID}
	f.lastKey = k
	return k
}
func (f *fakeView) BootstrapJSON() string {
	if f.bootstrapJSON == "" {
		return `{"state":"ready","agents":[{"id":"main","name":"HyperBot","model":"default"}]}`
	}
	return f.bootstrapJSON
}
func (f *fakeView) Version(agentID, userID, sessionID string) uint64 {
	f.key(agentID, userID, sessionID)
	return 1
}
func (f *fakeView) Records(agentID, userID, sessionID string) []string {
	f.key(agentID, userID, sessionID)
	return f.records
}
func (f *fakeView) RunStateJSON(agentID, userID, sessionID string) string {
	f.key(agentID, userID, sessionID)
	return `{"running":false}`
}
func (f *fakeView) NoticeJSON(agentID, userID, sessionID string) string {
	f.key(agentID, userID, sessionID)
	return `{"kind":"none"}`
}
func (f *fakeView) StartupInfoJSON(agentID, sessionID string) (string, bool) { return "", false }
func (f *fakeView) TodoJSON(agentID, userID, sessionID string) string {
	f.key(agentID, userID, sessionID)
	if f.todoJSON == "" {
		return "[]"
	}
	return f.todoJSON
}
func (f *fakeView) QueuedJSON(agentID, userID, sessionID string) string {
	f.key(agentID, userID, sessionID)
	if f.queuedJSON != "" {
		return f.queuedJSON
	}
	if len(f.queued) == 0 {
		return "[]"
	}
	b, err := json.Marshal(f.queued)
	if err != nil {
		return "[]"
	}
	return string(b)
}
func (f *fakeView) SkillItemsJSON(agentID string) string { return "[]" }
func (f *fakeView) SubmitInput(agentID, userID, sessionID, line string) bool {
	f.key(agentID, userID, sessionID)
	return true
}
func (f *fakeView) Interrupt(agentID, userID, sessionID string) bool {
	f.key(agentID, userID, sessionID)
	f.interruptCalls++
	return true
}
func (f *fakeView) PopLastQueued(agentID, userID, sessionID string) (string, bool) {
	f.key(agentID, userID, sessionID)
	f.popCalls++
	if len(f.queued) == 0 {
		return "", false
	}
	last := f.queued[len(f.queued)-1]
	f.queued = f.queued[:len(f.queued)-1]
	return last, true
}
func (f *fakeView) DrainQueued(agentID, userID, sessionID string) []string {
	f.key(agentID, userID, sessionID)
	f.drainCalls++
	if len(f.queued) == 0 {
		return nil
	}
	out := append([]string(nil), f.queued...)
	f.queued = nil
	return out
}
func (f *fakeView) InterruptAndDrainQueued(agentID, userID, sessionID string) ([]string, bool) {
	f.key(agentID, userID, sessionID)
	f.interruptCalls++
	if len(f.queued) == 0 {
		return nil, true
	}
	out := append([]string(nil), f.queued...)
	f.queued = nil
	return out, true
}
func (f *fakeView) NewSession(agentID, userID, sessionID string) bool {
	f.key(agentID, userID, sessionID)
	f.newCalls++
	return !f.denyNew
}
func (f *fakeView) ClearRecords(agentID, userID, sessionID string) bool {
	f.key(agentID, userID, sessionID)
	f.clearCalls++
	return !f.denyClear
}
func (f *fakeView) ListResumeItems(agentID, userID, currentSessionID string, allWorkspaces bool) string {
	f.key(agentID, userID, currentSessionID)
	f.resumeAllWorkspaces = allWorkspaces
	if f.resumeJSON == "" {
		return "[]"
	}
	return f.resumeJSON
}
func (f *fakeView) CheckoutSession(agentID, userID, sessionID string) error {
	k := f.key(agentID, userID, sessionID)
	f.openedKeys = append(f.openedKeys, k)
	return f.openErr
}
func (f *fakeView) StartGoal(agentID, userID, sessionID, objective string) error {
	f.key(agentID, userID, sessionID)
	return nil
}
func (f *fakeView) ConfigJSON(agentID string) string {
	if f.configJSON == "" {
		return `{"state":"ready"}`
	}
	return f.configJSON
}
func (f *fakeView) UpdateConfig(agentID string, vals map[string]string) error {
	if f.updateConfig != nil {
		return f.updateConfig(vals)
	}
	return nil
}
func (f *fakeView) ModelsJSON(agentID string) string {
	if f.modelsJSON == "" {
		return `[{"preset":"default","model":"deepseek-reasoner","apitype":"openai","contextWindow":1000000,"vision":false,"current":true}]`
	}
	return f.modelsJSON
}
func (f *fakeView) ModelPresetJSON(preset string) string {
	if f.modelPresetJSON != nil {
		if raw, ok := f.modelPresetJSON[preset]; ok {
			return raw
		}
	}
	return fmt.Sprintf(`{"preset":%q,"fields":{"model":"deepseek-reasoner","baseurl":"https://api.deepseek.com","apikey":"sk-test","apitype":"openai","contextwindow":"1000000","reasoning_effort":"","vision":"false"}}`, preset)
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
func buildSession() []string {
	var recs []string
	wire := func(typ string, m wireMessage) string {
		b, _ := json.Marshal(struct {
			Type string       `json:"type"`
			Msg  *wireMessage `json:"msg,omitempty"`
		}{typ, &m})
		return string(b)
	}
	typed := func(typ, text string) string {
		b, _ := json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text,omitempty"`
		}{typ, text})
		return string(b)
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
		recs = append(recs, typed("user", fmt.Sprintf("第 %d 轮：请做一次完整自检，包括环境、文件、记忆与定时任务", turn)))
		recs = append(recs, wire("message", wireMessage{
			Role:             "assistant",
			ReasoningContent: thinking,
			ToolCalls: []wireToolCallSpec{
				{ID: fmt.Sprintf("t%d-a", turn), Function: wireToolFunction{Name: "edit_file", Arguments: fmt.Sprintf(`{"Path":"/home/lfz/hyperbot/service/main.go","Old":"x%d","New":"y%d"}`, turn, turn)}},
				{ID: fmt.Sprintf("t%d-b", turn), Function: wireToolFunction{Name: "write_file", Arguments: fmt.Sprintf(`{"Path":"/tmp/x%d.go","Content":%s}`, turn, strconv.Quote(code))}},
				{ID: fmt.Sprintf("t%d-c", turn), Function: wireToolFunction{Name: "command_run", Arguments: fmt.Sprintf(`{"Process":"bash","Args":["-c","tail -n 50 log%d.log"]}`, turn)}},
			},
		}))
		recs = append(recs, wire("message", wireMessage{Role: "tool", ToolID: fmt.Sprintf("t%d-a", turn), Content: `{"Diff":` + strconv.Quote(diff) + `}`}))
		recs = append(recs, wire("message", wireMessage{Role: "tool", ToolID: fmt.Sprintf("t%d-b", turn), Content: fmt.Sprintf(`{"BytesWritten":%d}`, len(code))}))
		recs = append(recs, wire("message", wireMessage{Role: "tool", ToolID: fmt.Sprintf("t%d-c", turn), Content: fmt.Sprintf(`{"Status":"done","ExitCode":0,"Id":"p%d","Output":%s}`, turn, strconv.Quote(output))}))
		recs = append(recs, wire("message", wireMessage{Role: "assistant", Content: "# 自检报告\n\n" + table.String() + "\n结论：全部正常。" + strings.Repeat(" 详细说明段落，包含中英文混合内容与 markdown 强调。", 20)}))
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
