// Package askuser 定义 ask_user 外部工具（external tool）的声明。
//
// 它是"只有 Declaration、没有 Call"的声明型工具：工具调用由调用方
// （TUI 弹框）执行，框架不执行它。引擎每轮把声明经 agent.WithExternalTools
// 注入主 agent 的 RunOptions，框架识别为 caller-executed 后：
//   - 调用只出现在 assistant tool_calls 事件里；
//   - 该轮 invocation 在被调用后直接结束，不产生 tool result；
//   - 调用方收集答案后用 role=tool 消息续跑。
//
// Worker 不持有该工具：taskrun 派生 Worker 时不继承父 invocation 的
// RunOptions，所以只要注入点在交互轮的 Run 上，后台任务天然看不到它。
package askuser

import "trpc.group/trpc-go/trpc-agent-go/tool"

const (
	// ToolName 是 ask_user 工具名（框架过滤与事件识别都按此名匹配）。
	ToolName = "ask_user"

	// MaxQuestions 单次调用最多展示的问题数（TUI 模态一屏放得下）。
	MaxQuestions = 6
	// MaxOptions 每题最多选项数（方向键选择 + 自定义输入）。
	MaxOptions = 5
)

// Tool 是 ask_user 的声明型实现。
type Tool struct{}

// New 构造 ask_user 工具声明。
func New() *Tool { return &Tool{} }

// Declaration 实现 tool.Tool。
func (t *Tool) Declaration() *tool.Declaration {
	return &tool.Declaration{
		Name: ToolName,
		Description: "Ask the user one or more questions and wait for an answer. " +
			"Use this only when a decision or missing fact genuinely blocks progress " +
			"and cannot be inferred from the conversation or files. The user answers " +
			"in a modal; the tool result contains their answers. Do not ask for " +
			"information the user already provided, and do not ask again after the " +
			"user cancels.",
		InputSchema: &tool.Schema{
			Type: "object",
			Properties: map[string]*tool.Schema{
				"questions": {
					Type: "array",
					Description: "Questions to show in one dialog. Put every question " +
						"of this clarification in this single call instead of calling " +
						"the tool repeatedly.",
					Items: &tool.Schema{
						Type: "object",
						Properties: map[string]*tool.Schema{
							"question": {
								Type:        "string",
								Description: "The question text, one short sentence.",
							},
							"options": {
								Type: "array",
								Description: "Selectable answers. Provide 2-5 options when " +
									"the choices are enumerable; omit for open-ended questions.",
								Items: &tool.Schema{
									Type: "object",
									Properties: map[string]*tool.Schema{
										"label": {
											Type:        "string",
											Description: "Short label shown in the list.",
										},
										"description": {
											Type:        "string",
											Description: "Optional one-line explanation.",
										},
									},
									Required: []string{"label"},
								},
							},
							"allow_free_text": {
								Type: "boolean",
								Description: "Whether the user may type a custom answer. " +
									"Defaults to true. Set false only for a strict choice.",
							},
						},
						Required: []string{"question"},
					},
				},
			},
			Required: []string{"questions"},
		},
	}
}