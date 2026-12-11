package engine

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"HyperBot/service/engine/config"
	hyperbotsession "HyperBot/service/engine/session"
	"HyperBot/service/engine/taskrun"
	functionTools "HyperBot/service/engine/tools/functions"
	"HyperBot/service/engine/tools/toolsets/localexec"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func newAgentTopologyEngine(t *testing.T) *Engine {
	m := config.Model{
		APIType:       "openai",
		Model:         "test-model",
		MaxTokens:     1024,
		ContextWindow: 8192,
	}
	e := GetEngineService("HyperBot")
	r := e.runtime
	r.agentName = "HyperBot"
	r.systemPrompt = "MAIN PROMPT"
	r.workerPrompt = "WORKER PROMPT"
	r.config.replace(&config.Config{Model: m})
	// 使用空临时目录构造 SkillRepo，避免 WithSkills 在 nil repo 时触发 panic
	repo, err := skill.NewFSRepository(t.TempDir())
	if err != nil {
		t.Fatalf("skill repo: %v", err)
	}
	r.skillRepo = repo
	// 注入 SessionService 以暴露 read_task_run_transcript，与生产装配保持一致
	tasks, err := taskrun.NewWithController(
		nil,
		workerAgentName,
		hyperbotsession.NewMemorySessionService(hyperbotsession.NewSummarizer(m, nil)),
	)
	if err != nil {
		t.Fatalf("NewWithController: %v", err)
	}
	r.tasks = tasks
	r.builtinToolsets = []tool.ToolSet{localexec.LocalExec()}
	r.workerToolsets = []tool.ToolSet{localexec.LocalExec()}
	r.builtinTools = append(
		[]tool.Tool{},
		functionTools.GetFileOperationsTools()...,
	)
	r.builtinTools = append(
		r.builtinTools,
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

func TestMainAndWorkerShareExecutionToolNames(t *testing.T) {
	e := newAgentTopologyEngine(t)

	main, err := e.runtime.initMainAgent()
	if err != nil {
		t.Fatalf("initMainAgent: %v", err)
	}
	worker, err := e.runtime.initWorker()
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

	for name := range wkTools {
		if !mainTools[name] {
			t.Errorf("worker has tool %q that main agent does not", name)
		}
	}
}

// TestMainAndWorkerUseIsolatedLocalExecJobTables 锁定 localexec 按角色分离：两边的 command_* 作业表互不可见。
func TestMainAndWorkerUseIsolatedLocalExecJobTables(t *testing.T) {
	e := newAgentTopologyEngine(t)
	if err := e.runtime.buildBuiltinAssets(); err != nil {
		t.Fatalf("buildBuiltinAssets: %v", err)
	}
	if len(e.runtime.builtinToolsets) != 1 || len(e.runtime.workerToolsets) != 1 {
		t.Fatalf("toolsets main=%d worker=%d, want 1/1", len(e.runtime.builtinToolsets), len(e.runtime.workerToolsets))
	}
	if e.runtime.builtinToolsets[0] == e.runtime.workerToolsets[0] {
		t.Fatal("main and worker must not share a localexec toolset instance")
	}
}

func TestViewToolOnlyForMainAgentWhenVisionEnabled(t *testing.T) {
	e := newAgentTopologyEngine(t)

	main, err := e.runtime.initMainAgent()
	if err != nil {
		t.Fatalf("initMainAgent: %v", err)
	}
	worker, err := e.runtime.initWorker()
	if err != nil {
		t.Fatalf("initWorker: %v", err)
	}
	if toolNameSet(main.Tools())["view_image"] {
		t.Fatal("view_image must stay hidden while model.vision is off")
	}
	if toolNameSet(worker.Tools())["view_image"] {
		t.Fatal("worker must never see the view_image tool")
	}

	e.runtime.config.replace(&config.Config{Model: config.Model{
		APIType:       "openai",
		Model:         "test-model",
		MaxTokens:     1024,
		ContextWindow: 8192,
		Vision:        true,
	}})
	main, err = e.runtime.initMainAgent()
	if err != nil {
		t.Fatalf("initMainAgent (vision): %v", err)
	}
	worker, err = e.runtime.initWorker()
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
	e.runtime.config.replace(&config.Config{Model: config.Model{
		APIType:       "openai",
		Model:         "test-model",
		MaxTokens:     1024,
		ContextWindow: 8192,
		Vision:        true,
	}})
	main, err := e.runtime.initMainAgent()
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

func TestViewToolIsCallableThroughFramework(t *testing.T) {
	e := newAgentTopologyEngine(t)
	e.runtime.config.replace(&config.Config{Model: config.Model{
		APIType:       "openai",
		Model:         "test-model",
		MaxTokens:     1024,
		ContextWindow: 8192,
		Vision:        true,
	}})
	main, err := e.runtime.initMainAgent()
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
	if _, err := callable.Call(context.Background(), []byte(`{"Path":""}`)); err == nil ||
		!strings.Contains(err.Error(), "`Path` cannot be empty") {
		t.Fatalf("Call must reach ViewImage's own validation, got err=%v", err)
	}
}

func TestAgentPromptsResolveAllPlaceholders(t *testing.T) {
	e := newAgentTopologyEngine(t)
	e.runtime.configFolderPath = ".hyperbot"
	e.runtime.exeDir = "/tmp/hyperbot-test"

	e.runtime.buildSystemPrompt()
	e.runtime.buildWorkerPrompt()

	for name, prompt := range map[string]string{
		"systemprompt.md": e.runtime.systemPrompt,
		"workerprompt.md": e.runtime.workerPrompt,
	} {
		if strings.Contains(prompt, "{{") {
			t.Errorf("%s still contains an unresolved placeholder", name)
		}
		if !strings.Contains(prompt, "HyperBot") {
			t.Errorf("%s: {{NAME}} was not substituted", name)
		}
	}
}
