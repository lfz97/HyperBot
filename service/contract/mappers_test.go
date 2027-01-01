package contract_test

// 展示字段映射（TUI）与真实工具声明（engine tools）之间的契约测试：
// mapper 里写的 In/Out 字段必须真的存在于工具的 JSON Schema 里，否则界面会静默
// 少显示一列 —— 这类漂移此前只在运行时肉眼可见。

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/engine/config"
	"HyperBot/service/engine/taskrun"
	"HyperBot/service/engine/tools/functions"
	"HyperBot/service/engine/tools/toolsets"
	"HyperBot/service/engine/tools/toolsets/localexec"
	"HyperBot/service/gateway"
	"HyperBot/service/layout"
	"HyperBot/service/tui"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

// taskrun 工具依赖进程内 runner 且包含包装层动态注入字段（如 wait_task_run 的 elapsed/note），契约测试校验名称存在性并跳过 schema。
var schemaExempt = map[string]bool{
	taskrun.StartTaskRunToolName:          true,
	taskrun.ListTaskRunsToolName:          true,
	taskrun.GetTaskRunToolName:            true,
	taskrun.CancelTaskRunToolName:         true,
	taskrun.WaitTaskRunToolName:           true,
	taskrun.ReadTaskRunTranscriptToolName: true,
}

// exportedToolNames 汇总各层导出的全部内置与宿主工具名常量，用于校验与 tui.ParamMappers 双向对齐。
var exportedToolNames = []string{
	// functions (文件操作 / 文件系统 / Todo / 图片查看)
	functions.WriteFileToolName,
	functions.ReadFileToolName,
	functions.EditFileToolName,
	functions.GrepToolName,
	functions.DeleteFileToolName,
	functions.FileStatToolName,
	functions.DiffFilesToolName,
	functions.ListDirToolName,
	functions.MakeDirToolName,
	functions.CopyPathToolName,
	functions.MovePathToolName,
	functions.GlobToolName,
	functions.TodoWriteToolName,
	functions.ViewImageToolName,

	// localexec (本地命令)
	localexec.CommandRunToolName,
	localexec.CommandStatusToolName,
	localexec.CommandOutputToolName,
	localexec.CommandInterveneToolName,
	localexec.CommandKillToolName,

	// taskrun (后台任务)
	taskrun.StartTaskRunToolName,
	taskrun.ListTaskRunsToolName,
	taskrun.GetTaskRunToolName,
	taskrun.CancelTaskRunToolName,
	taskrun.WaitTaskRunToolName,
	taskrun.ReadTaskRunTranscriptToolName,

	// api (出站消息与定时任务)
	api.SendMessageToolName,
	api.ScheduleUpsertToolName,
	api.ScheduleListToolName,
	api.ScheduleDeleteToolName,

	// gateway (宿主管理)
	gateway.GatewayListAgentsToolName,
	gateway.GatewayAddAgentToolName,
	gateway.GatewayUpdateAgentToolName,
	gateway.GatewayListIMChannelsToolName,
	gateway.MCPListToolName,
	gateway.MCPUpsertToolName,
	gateway.MCPRemoveToolName,

	// toolsets (按需 MCP Broker)
	toolsets.MCPListServersToolName,
	toolsets.MCPListToolsToolName,
	toolsets.MCPInspectToolsToolName,
	toolsets.MCPCallToolName,
}

type noopScheduleService struct{}

func (noopScheduleService) List(string) []api.ScheduleJob { return nil }
func (noopScheduleService) Upsert(api.SchedulePatch) (api.ScheduleJob, error) {
	return api.ScheduleJob{}, nil
}
func (noopScheduleService) Delete(string, string) error { return nil }

type stubContractEngine struct{}

func (*stubContractEngine) SetSink(engine.EngineSink) {}
func (*stubContractEngine) Start(context.Context, *config.Config) (engine.RuntimeInfo, []engine.Notice, error) {
	return engine.RuntimeInfo{}, nil, nil
}
func (*stubContractEngine) RunTurn(context.Context, engine.TurnRequest) engine.TurnOutcome {
	return engine.TurnOutcomeCompleted
}
func (*stubContractEngine) Cancel(string) bool                                      { return false }
func (*stubContractEngine) StartGoal(context.Context, string, string, string) error { return nil }
func (*stubContractEngine) ListSessions(context.Context, string) ([]engine.SessionMeta, error) {
	return nil, nil
}
func (*stubContractEngine) LoadSession(context.Context, string, string) (*engine.SessionSnapshot, error) {
	return nil, nil
}
func (*stubContractEngine) SkillItems() []engine.SkillItem { return nil }
func (*stubContractEngine) ActiveTaskRuns(context.Context, string, string) []engine.TaskRunActive {
	return nil
}
func (*stubContractEngine) ActiveGoal(context.Context, string, string) string { return "" }
func (*stubContractEngine) Shutdown()                                         {}

func gatewayHostTools(t *testing.T) []tool.Tool {
	t.Helper()
	root := t.TempDir()
	homeDir := filepath.Join(root, layout.HomeFolder)
	home := layout.NewHome(homeDir)
	store := gateway.NewConfigStore(gateway.StoreOptions{
		DBPath:    home.GatewayDB(),
		HomeDir:   homeDir,
		WorkDir:   root,
		OutputDir: home.CacheDir(),
	})
	t.Cleanup(func() { _ = store.Close() })
	cfg := gateway.DefaultGatewayConfig()
	m := cfg.Models[gateway.DefaultModelPreset]
	m.APIKey = "sk-contract-test"
	if _, err := store.SaveModel(gateway.DefaultModelPreset, m); err != nil {
		t.Fatalf("SaveModel: %v", err)
	}
	if _, err := store.CreateAgent(gateway.DefaultAgentID, gateway.AgentConfig{Name: "Main", Model: gateway.DefaultModelPreset}, "", "", ""); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	var captured []tool.Tool
	gw := gateway.New(gateway.Options{
		Store:      store,
		Schedule:   noopScheduleService{},
		IMChannels: func(string) []api.IMChannelSummary { return nil },
		EngineFactory: func(_ string, opts gateway.EngineOptions) gateway.Engine {
			captured = append([]tool.Tool(nil), opts.HostTools...)
			return &stubContractEngine{}
		},
	})
	t.Cleanup(gw.Close)
	if err := gw.Init(); err != nil {
		t.Fatalf("gateway Init: %v", err)
	}
	if _, err := gw.ListSessionsFor(context.Background(), gateway.DefaultAgentID, "contract-test", ""); err != nil {
		t.Fatalf("gateway ListSessionsFor: %v", err)
	}
	if len(captured) == 0 {
		t.Fatal("expected non-empty gateway host tools")
	}
	return captured
}

func realTools(t *testing.T) []tool.Tool {
	t.Helper()
	tools := functions.GetFileOperationsTools()
	tools = append(tools, functions.GetFileSystemTools()...)
	tools = append(tools, functions.GetTodoTools()...)
	tools = append(tools, functions.GetViewImageTools()...)
	tools = append(tools, localexec.LocalExec().Tools(context.Background())...)
	tools = append(tools, toolsets.MCPBrokerTools([]toolsets.NamedMCP{{
		ID: "contract_mcp",
		Config: config.MCPServer{
			Enabled:  true,
			Type:     config.MCPTypeStreamableHTTP,
			Endpoint: "http://127.0.0.1:1/mcp",
		},
	}})...)
	tools = append(tools, gatewayHostTools(t)...)
	return tools
}

func TestParamMappersMatchRealToolSchemas(t *testing.T) {
	byName := make(map[string]tool.Tool)
	for _, tl := range realTools(t) {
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

	known := make(map[string]bool, len(exportedToolNames))
	for _, name := range exportedToolNames {
		known[name] = true
		if !seen[name] {
			t.Errorf("exported tool %q missing from tui.ParamMappers()", name)
		}
	}
	for name := range seen {
		if !known[name] {
			t.Errorf("tui.ParamMappers() contains unexported/unknown tool %q", name)
		}
	}
}
