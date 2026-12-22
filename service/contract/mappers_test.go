package contract_test

// 展示字段映射（TUI）与真实工具声明（engine tools）之间的契约测试：
// mapper 里写的 In/Out 字段必须真的存在于工具的 JSON Schema 里，否则界面会静默
// 少显示一列 —— 这类漂移此前只在运行时肉眼可见。

import (
	"context"
	"strings"
	"testing"

	"HyperBot/service/engine/tools/functions"
	"HyperBot/service/engine/tools/toolsets/localexec"
	"HyperBot/service/tui"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// taskrun 与 gateway 运行时宿主工具（send_message / schedule_* / gateway_* / mcp_*）需要运行时实例才能构造，契约测试只校验名称存在性，跳过 schema。
var schemaExempt = map[string]bool{
	"start_task_run": true, "list_task_runs": true, "get_task_run": true,
	"cancel_task_run": true, "wait_task_run": true, "read_task_run_transcript": true,
	"send_message":    true,
	"schedule_upsert": true, "schedule_list": true, "schedule_delete": true,
	"gateway_list_agents": true, "gateway_add_agent": true, "gateway_update_agent": true,
	"gateway_list_im_channels": true,
	"mcp_list":                 true, "mcp_upsert": true, "mcp_remove": true,
}

func realTools() []tool.Tool {
	tools := functions.GetFileOperationsTools()
	tools = append(tools, functions.GetFileSystemTools()...)
	tools = append(tools, functions.GetTodoTools()...)
	tools = append(tools, functions.GetViewImageTools()...)
	tools = append(tools, localexec.LocalExec().Tools(context.Background())...)
	return tools
}

func TestParamMappersMatchRealToolSchemas(t *testing.T) {
	byName := make(map[string]tool.Tool)
	for _, tl := range realTools() {
		if decl := tl.Declaration(); decl != nil {
			byName[decl.Name] = tl
		}
	}

	for _, m := range tui.ParamMappers() {
		tl, ok := byName[m.Name]
		if !ok {
			if schemaExempt[m.Name] {
				continue
			}
			t.Errorf("mapper %q has no matching tool declaration", m.Name)
			continue
		}
		decl := tl.Declaration()
		for _, key := range m.In {
			if decl.InputSchema == nil {
				continue
			}
			if _, ok := decl.InputSchema.Properties[key]; !ok {
				t.Errorf("%s: input field %q missing from schema", m.Name, key)
			}
		}
		for _, key := range m.Out {
			if decl.OutputSchema == nil {
				continue
			}
			if _, ok := decl.OutputSchema.Properties[key]; !ok {
				// map[string]string 结果的 output schema 可能把字段放在 additionalProperties，
				// 此时退化为"JSON 键由工具运行时决定"，不视为契约破坏。
				if decl.OutputSchema.AdditionalProperties != nil || len(decl.OutputSchema.Properties) == 0 {
					continue
				}
				t.Errorf("%s: output field %q missing from schema", m.Name, key)
			}
		}
	}
}

func TestParamMapperNamesAreUnique(t *testing.T) {
	seen := make(map[string]bool)
	for _, m := range tui.ParamMappers() {
		if seen[m.Name] {
			t.Errorf("duplicate mapper for tool %q", m.Name)
		}
		seen[m.Name] = true
		if strings.TrimSpace(m.Name) == "" {
			t.Error("mapper with empty tool name")
		}
	}
}
