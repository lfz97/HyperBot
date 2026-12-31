package engine

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"HyperBot/service/engine/config"
	hyperbotsession "HyperBot/service/engine/session"
	"HyperBot/service/engine/taskrun"
	"HyperBot/service/engine/tools/functions"
	"HyperBot/service/engine/tools/toolsets"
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
	e := New()
	r := e.runtime
	r.agentID = "main"
	r.agentName = "HyperBot"
	r.mainSystemPrompt = "MAIN PROMPT"
	r.workerSystemPrompt = "WORKER PROMPT"
	r.config.Store(&config.Config{Model: m})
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
	r.mainToolSets = []tool.ToolSet{localexec.LocalExec()}
	r.workerToolSets = []tool.ToolSet{localexec.LocalExec()}
	r.builtinTools = append(
		[]tool.Tool{},
		functions.GetFileOperationsTools()...,
	)
	r.builtinTools = append(
		r.builtinTools,
		functions.GetFileSystemTools()...,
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

	main, err := e.runtime.initMainAgentWith(e.runtime.config.Load().Model, newTokenCounter(e.runtime.config.Load().Model.Model))
	if err != nil {
		t.Fatalf("initMainAgent: %v", err)
	}
	worker, err := e.runtime.initWorkerWith(e.runtime.config.Load().Model, newTokenCounter(e.runtime.config.Load().Model.Model))
	if err != nil {
		t.Fatalf("initWorker: %v", err)
	}

	// 框架层 agent 名用稳定主键 agentID（决定 session/todo 存储键），展示名只进提示词与描述
	if got := main.Info().Name; got != "main" {
		t.Fatalf("main agent name=%q, want %q", got, "main")
	}
	if !strings.Contains(main.Info().Description, "HyperBot") {
		t.Fatalf("main description must carry display name, got %q", main.Info().Description)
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

// TestMainAndWorkerUseIsolatedLocalExecJobTables 锁定 localexec 按角色分离：两边的 command_* 作业表互不可见，且 Worker 不得混入主 agent 的 localexec。
func TestMainAndWorkerUseIsolatedLocalExecJobTables(t *testing.T) {
	e := newAgentTopologyEngine(t)
	pool := toolsets.NewPool()
	t.Cleanup(pool.Close)
	leased, err := pool.Acquire(1, "main", t.TempDir(), t.TempDir(), nil)
	if err != nil {
		t.Fatalf("pool.Acquire: %v", err)
	}
	e.runtime.borrowedTools = leased
	e.runtime.buildBuiltinAssets()
	if len(e.runtime.mainToolSets) != 1 || len(e.runtime.workerToolSets) != 1 {
		t.Fatalf("toolsets main=%d worker=%d, want 1/1", len(e.runtime.mainToolSets), len(e.runtime.workerToolSets))
	}
	if e.runtime.mainToolSets[0] == e.runtime.workerToolSets[0] {
		t.Fatal("main and worker must not share a localexec toolset instance")
	}

	m := e.runtime.config.Load().Model
	main, err := e.runtime.initMainAgentWith(m, newTokenCounter(m.Model))
	if err != nil {
		t.Fatalf("initMainAgentWith: %v", err)
	}
	worker, err := e.runtime.initWorkerWith(m, newTokenCounter(m.Model))
	if err != nil {
		t.Fatalf("initWorkerWith: %v", err)
	}
	countTool := func(tools []tool.Tool, name string) int {
		n := 0
		for _, tl := range tools {
			if d := tl.Declaration(); d != nil && d.Name == name {
				n++
			}
		}
		return n
	}
	if got := countTool(main.Tools(), "command_run"); got != 1 {
		t.Fatalf("main command_run count = %d, want 1", got)
	}
	if got := countTool(worker.Tools(), "command_run"); got != 1 {
		t.Fatalf("worker command_run count = %d, want 1 (must not inherit main's localexec)", got)
	}
}

func TestViewToolOnlyForMainAgentWhenVisionEnabled(t *testing.T) {
	e := newAgentTopologyEngine(t)

	main, err := e.runtime.initMainAgentWith(e.runtime.config.Load().Model, newTokenCounter(e.runtime.config.Load().Model.Model))
	if err != nil {
		t.Fatalf("initMainAgent: %v", err)
	}
	worker, err := e.runtime.initWorkerWith(e.runtime.config.Load().Model, newTokenCounter(e.runtime.config.Load().Model.Model))
	if err != nil {
		t.Fatalf("initWorker: %v", err)
	}
	if toolNameSet(main.Tools())["view_image"] {
		t.Fatal("view_image must stay hidden while model.vision is off")
	}
	if toolNameSet(worker.Tools())["view_image"] {
		t.Fatal("worker must never see the view_image tool")
	}

	e.runtime.config.Store(&config.Config{Model: config.Model{
		APIType:       "openai",
		Model:         "test-model",
		MaxTokens:     1024,
		ContextWindow: 8192,
		Vision:        true,
	}})
	main, err = e.runtime.initMainAgentWith(e.runtime.config.Load().Model, newTokenCounter(e.runtime.config.Load().Model.Model))
	if err != nil {
		t.Fatalf("initMainAgent (vision): %v", err)
	}
	worker, err = e.runtime.initWorkerWith(e.runtime.config.Load().Model, newTokenCounter(e.runtime.config.Load().Model.Model))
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
	e.runtime.config.Store(&config.Config{Model: config.Model{
		APIType:       "openai",
		Model:         "test-model",
		MaxTokens:     1024,
		ContextWindow: 8192,
		Vision:        true,
	}})
	main, err := e.runtime.initMainAgentWith(e.runtime.config.Load().Model, newTokenCounter(e.runtime.config.Load().Model.Model))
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
	e.runtime.config.Store(&config.Config{Model: config.Model{
		APIType:       "openai",
		Model:         "test-model",
		MaxTokens:     1024,
		ContextWindow: 8192,
		Vision:        true,
	}})
	main, err := e.runtime.initMainAgentWith(e.runtime.config.Load().Model, newTokenCounter(e.runtime.config.Load().Model.Model))
	if err != nil {
		t.Fatalf("initMainAgent: %v", err)
	}

	var view tool.Tool
	for _, tl := range main.Tools() {
		if d := tl.Declaration(); d != nil && d.Name == functions.ViewImageToolName {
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
	e.runtime.outputDir = "/tmp/hyperbot-test/output"
	e.runtime.mainExtraPrompt = "# Agent\nYou are HyperBot, an autonomous agent."

	e.runtime.buildSystemPrompt()
	e.runtime.buildWorkerPrompt()

	sysPrompt, wkPrompt := e.runtime.mainSystemPrompt, e.runtime.workerSystemPrompt
	for name, prompt := range map[string]string{
		"runtime_protocol.md": sysPrompt,
		"workerprompt.md":     wkPrompt,
	} {
		if strings.Contains(prompt, "{{") {
			t.Errorf("%s still contains an unresolved placeholder", name)
		}
	}
	if !strings.Contains(wkPrompt, "HyperBot") {
		t.Error("workerprompt.md: {{NAME}} was not substituted with the display name")
	}
	// 人设由 Gateway 注入并置于最前，引擎协议段紧随其后
	if !strings.HasPrefix(sysPrompt, "# Agent\nYou are HyperBot") {
		t.Errorf("system prompt must lead with the injected AgentPrompt, got %q", sysPrompt[:min(60, len(sysPrompt))])
	}
	if !strings.Contains(sysPrompt, "# Status Block") || !strings.Contains(sysPrompt, "[IN-FLIGHT]") {
		t.Error("system prompt must still carry the engine runtime protocol")
	}
	// 宿主配置概念已整体上移到 Gateway，引擎提示词不得再出现
	for _, hostConcept := range []string{"gateway.json", "gateway.db", "hyperbot.log", "Config Directory"} {
		if strings.Contains(sysPrompt, hostConcept) {
			t.Errorf("engine system prompt must not mention host concept %q", hostConcept)
		}
	}
}

func TestHostToolsMountedOnMainAgentOnly(t *testing.T) {
	hostTool := functions.GetTodoTools()[0]
	e := New(WithHostTools(hostTool))
	e.runtime.agentID = "main"
	e.runtime.config.Store(&config.Config{Model: config.Model{
		APIType: "openai", Model: "test-model", MaxTokens: 1024, ContextWindow: 8192,
	}})
	repo, err := skill.NewFSRepository(t.TempDir())
	if err != nil {
		t.Fatalf("skill repo: %v", err)
	}
	e.runtime.skillRepo = repo
	e.runtime.mainToolSets = []tool.ToolSet{localexec.LocalExec()}
	e.runtime.workerToolSets = []tool.ToolSet{localexec.LocalExec()}

	main, err := e.runtime.initMainAgentWith(e.runtime.config.Load().Model, newTokenCounter(e.runtime.config.Load().Model.Model))
	if err != nil {
		t.Fatalf("initMainAgent: %v", err)
	}
	worker, err := e.runtime.initWorkerWith(e.runtime.config.Load().Model, newTokenCounter(e.runtime.config.Load().Model.Model))
	if err != nil {
		t.Fatalf("initWorker: %v", err)
	}
	name := hostTool.Declaration().Name
	if !toolNameSet(main.Tools())[name] {
		t.Errorf("main agent must have host tool %q", name)
	}
	if toolNameSet(worker.Tools())[name] {
		t.Errorf("worker must not have host tool %q", name)
	}
}

func TestBuiltinSkillsOnlyVisibleWhenInjected(t *testing.T) {
	builtin, err := NewEmbedSkillRepo(fstest.MapFS{
		"b/host-guide/SKILL.md": {Data: []byte("---\nname: host-guide\ndescription: injected\n---\nbody\n")},
	}, "b")
	if err != nil {
		t.Fatalf("NewEmbedSkillRepo: %v", err)
	}

	for _, tc := range []struct {
		name    string
		opts    []Option
		wantHas bool
	}{
		{name: "without WithBuiltinSkills", opts: nil, wantHas: false},
		{name: "with WithBuiltinSkills", opts: []Option{WithBuiltinSkills(builtin)}, wantHas: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := New(tc.opts...)
			repo := e.runtime.mainSkillRepo()
			hasGuide := false
			if repo != nil {
				for _, s := range repo.Summaries() {
					if s.Name == "host-guide" {
						hasGuide = true
					}
				}
			}
			if hasGuide != tc.wantHas {
				t.Errorf("mainSkillRepo has host-guide=%v, want %v", hasGuide, tc.wantHas)
			}
			if workerRepo := e.runtime.skillRepo; workerRepo != nil {
				for _, s := range workerRepo.Summaries() {
					if s.Name == "host-guide" {
						t.Errorf("worker skillRepo must never expose injected builtin skill")
					}
				}
			}
		})
	}
}
