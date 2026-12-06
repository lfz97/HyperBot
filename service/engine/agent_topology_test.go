package engine

// 主 agent 与 Worker 的同源关系：两者必须挂同一套执行工具，Worker 只少掉
// 记忆 / todo / 调度这类"状态与权限"，不能少掉干活的能力。

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"HyperBot/service/engine/config"
	hyperbotsession "HyperBot/service/engine/session"
	functionTools "HyperBot/service/engine/tools/functions"
	"HyperBot/service/engine/tools/toolsets/localexec"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/taskrun"
)

func newAgentTopologyEngine(t *testing.T) *Engine {
	m := config.Model{
		APIType:       "openai",
		Model:         "test-model",
		MaxTokens:     1024,
		ContextWindow: 8192,
	}
	e := &Engine{
		Agentname:    "HyperBot",
		Systemprompt: "MAIN PROMPT",
		WorkerPrompt: "WORKER PROMPT",
	}
	e.config.replace(&config.Config{Model: m})
	// SkillRepo 用空临时目录：装配路径对非 nil repo 走真实分支（WithSkills 挂载
	// 的 skill 工具在 Declaration 时会读 repo，nil 会 panic——生产路径由
	// buildAgent 的判空守卫兜底，这里不测那个分支）。
	repo, err := skill.NewFSRepository(t.TempDir())
	if err != nil {
		t.Fatalf("skill repo: %v", err)
	}
	e.SkillRepo = repo
	// 框架只在配置了 session service 时才暴露 read_task_run_transcript，
	// 与生产装配（newRunner 里 WithSessionService）保持同构。
	taskTools := taskrun.NewTools(
		nil,
		taskrun.WithDefaultAgentName(workerAgentName),
		taskrun.WithSessionService(hyperbotsession.NewMemorySessionService(hyperbotsession.NewSummarizer(m, nil))),
	)
	e.taskTools = &taskTools
	e.builtinToolsets = []tool.ToolSet{localexec.LocalExec()}
	e.builtinTools = append(
		[]tool.Tool{},
		functionTools.GetFileOperationsTools()...,
	)
	e.builtinTools = append(
		e.builtinTools,
		functionTools.GetFileSystemTools()...,
	)
	return e
}

func toolNameSet(tools []tool.Tool) map[string]bool {
	names := make(map[string]bool, len(tools))
	for _, t := range tools {
		if decl := t.Declaration(); decl != nil {
			names[decl.Name] = true
		}
	}
	return names
}

func TestMainAndWorkerShareExecutionTools(t *testing.T) {
	e := newAgentTopologyEngine(t)

	main, err := e.initMainAgent()
	if err != nil {
		t.Fatalf("initMainAgent: %v", err)
	}
	worker, err := e.initWorker()
	if err != nil {
		t.Fatalf("initWorker: %v", err)
	}

	if got := main.Info().Name; got != "HyperBot" {
		t.Fatalf("main agent name=%q, want %q", got, "HyperBot")
	}
	if got := worker.Info().Name; got != workerAgentName {
		t.Fatalf("worker name=%q, want %q", got, workerAgentName)
	}

	mainTools := toolNameSet(main.Tools())
	wkTools := toolNameSet(worker.Tools())

	// 干活的能力：两者都有
	for _, name := range []string{
		"write_file", "read_file", "edit_file", "grep", "delete_file", "file_stat", "diff_files",
		"list_dir", "make_dir", "copy_path", "move_path", "glob",
		"command_run", "command_status", "command_output", "command_intervene", "command_kill",
	} {
		if !mainTools[name] {
			t.Errorf("main agent missing execution tool %q", name)
		}
		if !wkTools[name] {
			t.Errorf("worker missing execution tool %q", name)
		}
	}

	// 状态与权限：只有主 agent 有
	for _, name := range []string{
		"todo_write", "start_task_run", "list_task_runs", "get_task_run",
		"wait_task_run", "cancel_task_run", "read_task_run_transcript",
	} {
		if !mainTools[name] {
			t.Errorf("main agent missing %q", name)
		}
		if wkTools[name] {
			t.Errorf("worker must not have %q", name)
		}
	}

	// Worker 多出来的工具 = 0：它是主 agent 去掉状态与调度后的同一份能力
	for name := range wkTools {
		if !mainTools[name] {
			t.Errorf("worker has tool %q that main agent does not", name)
		}
	}
}

func TestViewToolOnlyForMainAgentWhenVisionEnabled(t *testing.T) {
	e := newAgentTopologyEngine(t)

	// 默认关闭：主 agent 与 Worker 都看不到 view_image 工具。
	main, err := e.initMainAgent()
	if err != nil {
		t.Fatalf("initMainAgent: %v", err)
	}
	worker, err := e.initWorker()
	if err != nil {
		t.Fatalf("initWorker: %v", err)
	}
	if toolNameSet(main.Tools())["view_image"] {
		t.Fatal("view_image must stay hidden while model.vision is off")
	}
	if toolNameSet(worker.Tools())["view_image"] {
		t.Fatal("worker must never see the view_image tool")
	}

	// 打开 vision：只有主 agent 注册 view_image，Worker 仍然没有——它没有可延续的
	// 用户对话，图片消息对它没有归宿。
	e.config.replace(&config.Config{Model: config.Model{
		APIType:       "openai",
		Model:         "test-model",
		MaxTokens:     1024,
		ContextWindow: 8192,
		Vision:        true,
	}})
	main, err = e.initMainAgent()
	if err != nil {
		t.Fatalf("initMainAgent (vision): %v", err)
	}
	worker, err = e.initWorker()
	if err != nil {
		t.Fatalf("initWorker (vision): %v", err)
	}
	if !toolNameSet(main.Tools())["view_image"] {
		t.Fatal("main agent must expose view_image when model.vision is on")
	}
	if toolNameSet(worker.Tools())["view_image"] {
		t.Fatal("worker must not expose view_image even with model.vision on")
	}
}

func TestAllBuiltinToolsFollowSnakeCase(t *testing.T) {
	e := newAgentTopologyEngine(t)
	e.config.replace(&config.Config{Model: config.Model{
		APIType:       "openai",
		Model:         "test-model",
		MaxTokens:     1024,
		ContextWindow: 8192,
		Vision:        true,
	}})
	main, err := e.initMainAgent()
	if err != nil {
		t.Fatalf("initMainAgent: %v", err)
	}
	snakeRe := regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	for name := range toolNameSet(main.Tools()) {
		if !snakeRe.MatchString(name) {
			t.Errorf("tool %q does not follow lowercase snake_case convention", name)
		}
	}
}

// view_image 必须是框架可执行的 CallableTool。曾用嵌入 tool.Tool 接口的包装层挂
// ResultFormatter：接口嵌入不提升 Call 方法，工具在运行时被框架拒绝（unsupported
// tool type），而声明与拓扑断言全部正常——只有真正经框架接口调一次才暴露。
func TestViewToolIsCallableThroughFramework(t *testing.T) {
	e := newAgentTopologyEngine(t)
	e.config.replace(&config.Config{Model: config.Model{
		APIType:       "openai",
		Model:         "test-model",
		MaxTokens:     1024,
		ContextWindow: 8192,
		Vision:        true,
	}})
	main, err := e.initMainAgent()
	if err != nil {
		t.Fatalf("initMainAgent: %v", err)
	}

	var view tool.Tool
	for _, tl := range main.Tools() {
		if d := tl.Declaration(); d != nil && d.Name == functionTools.ViewImageToolName {
			view = tl
		}
	}
	if view == nil {
		t.Fatal("main agent must expose view_image when model.vision is on")
	}
	callable, ok := view.(tool.CallableTool)
	if !ok {
		t.Fatalf("view_image is %T, which is not tool.CallableTool", view)
	}
	// 错误必须来自工具自己的参数校验，而不是框架的类型拒绝。
	if _, err := callable.Call(context.Background(), []byte(`{"Path":""}`)); err == nil ||
		!strings.Contains(err.Error(), "`Path` cannot be empty") {
		t.Fatalf("Call must reach ViewImage's own validation, got err=%v", err)
	}
}

func TestAgentPromptsResolveAllPlaceholders(t *testing.T) {
	e := newAgentTopologyEngine(t)
	e.ConfigFolderPath = ".hyperbot"
	e.ExeDir = "/tmp/hyperbot-test"

	e.buildSystemPrompt()
	e.buildWorkerPrompt()

	for name, prompt := range map[string]string{
		"systemprompt.md": e.Systemprompt,
		"workerprompt.md": e.WorkerPrompt,
	} {
		if strings.Contains(prompt, "{{") {
			t.Errorf("%s still contains an unresolved placeholder", name)
		}
		if !strings.Contains(prompt, "HyperBot") {
			t.Errorf("%s: {{NAME}} was not substituted", name)
		}
	}
}
