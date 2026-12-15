package engine

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"HyperBot/service/engine/config"
	"trpc.group/trpc-go/trpc-agent-go/skill"
	"trpc.group/trpc-go/trpc-agent-go/tool"
)

func collectConfigJSONKeys(t reflect.Type, visited map[reflect.Type]bool, out map[string]struct{}) {
	for t.Kind() == reflect.Ptr || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return
	}
	if visited[t] {
		return
	}
	visited[t] = true

	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		parts := strings.Split(tag, ",")
		name := strings.TrimSpace(parts[0])
		if name != "" {
			out[name] = struct{}{}
		}
		collectConfigJSONKeys(f.Type, visited, out)
	}
}

func TestBuiltinSkillsLoadAndCoverAllConfigFields(t *testing.T) {
	repo := mustLoadBuiltinSkills()
	sums := repo.Summaries()
	if len(sums) == 0 {
		t.Fatal("mustLoadBuiltinSkills returned no skills")
	}

	var found bool
	for _, s := range sums {
		if s.Name == "hyperbot-guide" {
			found = true
			if strings.TrimSpace(s.Description) == "" {
				t.Fatal("hyperbot-guide description must not be empty")
			}
		}
	}
	if !found {
		t.Fatalf("hyperbot-guide not found in summaries: %+v", sums)
	}

	sk, err := repo.Get("hyperbot-guide")
	if err != nil {
		t.Fatalf("Get(hyperbot-guide): %v", err)
	}
	if strings.TrimSpace(sk.Body) == "" {
		t.Fatal("hyperbot-guide body must not be empty")
	}

	if p, err := repo.Path("hyperbot-guide"); err == nil {
		t.Fatalf("Path(hyperbot-guide) = %q, want error for in-memory skill", p)
	}

	if !strings.Contains(sk.Body, "https://github.com/lfz97/HyperBot") {
		t.Fatal("hyperbot-guide must contain public GitHub repo URL")
	}
	for _, forbidden := range []string{"/mnt/", "/home/", `D:\`, `C:\`} {
		if strings.Contains(sk.Body, forbidden) {
			t.Fatalf("hyperbot-guide must not contain local checkout path %q", forbidden)
		}
	}

	keys := make(map[string]struct{})
	visited := make(map[reflect.Type]bool)
	for _, sample := range []any{config.Model{}, config.HttpMCP{}, config.StdinMCP{}, config.Observability{}} {
		collectConfigJSONKeys(reflect.TypeOf(sample), visited, keys)
	}
	if len(keys) == 0 {
		t.Fatal("failed to collect JSON keys from engine config structs")
	}
	for k := range keys {
		if !strings.Contains(sk.Body, "`"+k+"`") {
			t.Errorf("hyperbot-guide is missing documentation for config JSON field `%s`", k)
		}
	}
}

func TestEmbedSkillRepoDocsAndFrontMatter(t *testing.T) {
	fsys := fstest.MapFS{
		"root/alpha/SKILL.md": {
			Data: []byte("---\r\nname: alpha\r\ndescription: \"Alpha: line1\"\r\n---\r\nLine1\r\nLine2\r\n"),
		},
		"root/alpha/z-extra.txt":    {Data: []byte("extra txt")},
		"root/alpha/refs/a-sub.md":  {Data: []byte("# sub doc")},
		"root/alpha/scripts/run.sh": {Data: []byte("echo hi")},
		"root/alpha/meta.json":      {Data: []byte(`{"ignored":true}`)},
		"root/fallback-dir/SKILL.md": {
			Data: []byte("---\ndescription: uses dir name\n---\nFallback body\n"),
		},
		"root/plain/SKILL.md": {
			Data: []byte("# Plain skill without frontmatter\n"),
		},
	}

	repo, err := newEmbedSkillRepo(fsys, "root")
	if err != nil {
		t.Fatalf("newEmbedSkillRepo: %v", err)
	}

	sums := repo.Summaries()
	if len(sums) != 3 {
		t.Fatalf("Summaries len = %d, want 3 (%+v)", len(sums), sums)
	}
	if sums[0].Name != "alpha" || sums[1].Name != "fallback-dir" || sums[2].Name != "plain" {
		t.Fatalf("unexpected sorted summaries: %+v", sums)
	}
	if sums[0].Description != "Alpha: line1" {
		t.Fatalf("alpha description = %q, want %q", sums[0].Description, "Alpha: line1")
	}

	alpha, err := repo.Get("alpha")
	if err != nil {
		t.Fatalf("Get(alpha): %v", err)
	}
	if alpha.Body != "Line1\nLine2\n" {
		t.Fatalf("alpha body = %q, want CRLF-normalized body", alpha.Body)
	}
	if len(alpha.Docs) != 2 || alpha.Docs[0].Path != "refs/a-sub.md" || alpha.Docs[1].Path != "z-extra.txt" {
		t.Fatalf("unexpected alpha docs: %+v", alpha.Docs)
	}

	// 验证 Get 返回副本，修改 Docs 不影响仓库内部状态。
	alpha.Docs[0].Content = "mutated"
	alpha2, err := repo.Get("alpha")
	if err != nil {
		t.Fatalf("second Get(alpha): %v", err)
	}
	if alpha2.Docs[0].Content != "# sub doc" {
		t.Fatalf("mutating returned skill docs leaked into repo: %q", alpha2.Docs[0].Content)
	}

	plain, err := repo.Get("plain")
	if err != nil {
		t.Fatalf("Get(plain): %v", err)
	}
	if plain.Body != "# Plain skill without frontmatter\n" {
		t.Fatalf("plain body = %q", plain.Body)
	}

	if p, err := repo.Path("alpha"); err == nil {
		t.Fatalf("Path(alpha) = %q, want error", p)
	}
	if _, err := repo.Get("missing"); err == nil {
		t.Fatal("Get(missing) must return error")
	}

	dupFS := fstest.MapFS{
		"root/one/SKILL.md": {Data: []byte("---\nname: same\n---\na\n")},
		"root/two/SKILL.md": {Data: []byte("---\nname: same\n---\nb\n")},
	}
	if _, err := newEmbedSkillRepo(dupFS, "root"); err == nil {
		t.Fatal("duplicate skill name must return error")
	}
}

func TestCompositeSkillRepoPrecedenceAndRoots(t *testing.T) {
	userDir := t.TempDir()
	for name, content := range map[string]string{
		"shared":    "---\nname: shared\ndescription: user shared\n---\nuser body\n",
		"user-only": "---\nname: user-only\ndescription: only in fs\n---\nfs body\n",
	} {
		dir := filepath.Join(userDir, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	userFS, err := skill.NewFSRepository(userDir)
	if err != nil {
		t.Fatalf("NewFSRepository: %v", err)
	}

	builtin, err := newEmbedSkillRepo(fstest.MapFS{
		"b/shared/SKILL.md":       {Data: []byte("---\nname: shared\ndescription: builtin shared\n---\nbuiltin body\n")},
		"b/builtin-only/SKILL.md": {Data: []byte("---\nname: builtin-only\ndescription: only in embed\n---\nembed body\n")},
	}, "b")
	if err != nil {
		t.Fatalf("newEmbedSkillRepo: %v", err)
	}

	// nil 处理
	if got := newCompositeSkillRepo(nil, nil); got != nil {
		t.Fatalf("all-nil composite = %v, want nil", got)
	}
	if got := newCompositeSkillRepo(nil, builtin); got != skill.Repository(builtin) {
		t.Fatalf("single non-nil composite should unwrap directly")
	}

	// 1) 用户目录优先：shared 来自 userFS，builtin-only 来自 builtin。
	comp := newCompositeSkillRepo(userFS, builtin)
	sums := comp.Summaries()
	if len(sums) != 3 {
		t.Fatalf("Summaries len = %d, want 3 (%+v)", len(sums), sums)
	}
	if sums[0].Name != "builtin-only" || sums[1].Name != "shared" || sums[2].Name != "user-only" {
		t.Fatalf("unexpected merged summaries: %+v", sums)
	}
	if sums[1].Description != "user shared" {
		t.Fatalf("shared summary description = %q, want user override", sums[1].Description)
	}
	skShared, err := comp.Get("shared")
	if err != nil || !strings.Contains(skShared.Body, "user body") {
		t.Fatalf("Get(shared) = %+v, err=%v, want user override", skShared, err)
	}
	pShared, err := comp.Path("shared")
	if err != nil || pShared != filepath.Join(userDir, "shared") {
		t.Fatalf("Path(shared) = %q, err=%v, want user dir", pShared, err)
	}
	if pBuiltin, err := comp.Path("builtin-only"); err == nil {
		t.Fatalf("Path(builtin-only) = %q, want error", pBuiltin)
	}

	rooted, ok := comp.(skill.RootedRepository)
	if !ok {
		t.Fatal("compositeSkillRepo must implement skill.RootedRepository")
	}
	if roots := rooted.Roots(); len(roots) != 1 || roots[0] != userDir {
		t.Fatalf("Roots() = %v, want [%s]", roots, userDir)
	}

	// 2) 高优先级为内存仓库时，Path(shared) 必须返回错误，绝不能落回低优先级磁盘路径。
	reverse := newCompositeSkillRepo(builtin, userFS)
	skRev, err := reverse.Get("shared")
	if err != nil || !strings.Contains(skRev.Body, "builtin body") {
		t.Fatalf("reverse Get(shared) = %+v, err=%v, want builtin", skRev, err)
	}
	if pRev, err := reverse.Path("shared"); err == nil {
		t.Fatalf("reverse Path(shared) = %q, want error when higher-priority builtin owns skill", pRev)
	}
}

func findTool(tools []tool.Tool, name string) tool.Tool {
	for _, tl := range tools {
		if d := tl.Declaration(); d != nil && d.Name == name {
			return tl
		}
	}
	return nil
}

func skillEnumHas(tl tool.Tool, want string) bool {
	if tl == nil || tl.Declaration() == nil || tl.Declaration().InputSchema == nil {
		return false
	}
	prop, ok := tl.Declaration().InputSchema.Properties["skill"]
	if !ok || prop == nil {
		return false
	}
	for _, v := range prop.Enum {
		if s, ok := v.(string); ok && s == want {
			return true
		}
	}
	return false
}

func TestMainAndWorkerSkillVisibility(t *testing.T) {
	root := t.TempDir()
	cfgDir := filepath.Join(root, ".hyperbot")
	skillsDir := filepath.Join(cfgDir, "skills")
	dataDir := filepath.Join(cfgDir, "agents", "main")
	cwd := filepath.Join(root, "cwd")
	for _, d := range []string{cfgDir, skillsDir, dataDir, cwd} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	e := New()
	r := e.runtime
	cfg := &config.Config{
		AgentID:             "main",
		AgentName:           "HyperBot",
		IncludeBuiltinGuide: true,
		DefaultUserID:       "uid-skill-test",
		Workspace:     cwd,
		DataDir:       dataDir,
		SkillDirs:     []string{skillsDir},
		OutputDir:     filepath.Join(root, "output"),
		Model: config.Model{
			Model:         "deepseek-chat",
			BaseURL:       "https://api.deepseek.com",
			APIKey:        "sk-test",
			APIType:       config.APITypeOpenAI,
			ContextWindow: 64000,
			MaxTokens:     16384,
		},
	}
	if _, _, err := e.Start(context.Background(), cfg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(e.Shutdown)

	// 用户目录为空时：横幅与 / 列表不计入内置技能，但主 Agent 可见且可加载，Worker 不可见。
	if got := e.StartupInfo().Skills; got != 0 {
		t.Fatalf("StartupInfo().Skills = %d, want 0", got)
	}
	if items := e.SkillItems(); len(items) != 0 {
		t.Fatalf("SkillItems() = %+v, want empty", items)
	}

	mainAgent, err := r.initMainAgent()
	if err != nil {
		t.Fatalf("initMainAgent: %v", err)
	}
	mainLoad := findTool(mainAgent.Tools(), "skill_load")
	if !skillEnumHas(mainLoad, "hyperbot-guide") {
		t.Fatal("main agent skill_load schema must include hyperbot-guide")
	}
	callableMain, ok := mainLoad.(tool.CallableTool)
	if !ok {
		t.Fatalf("main skill_load is %T, want tool.CallableTool", mainLoad)
	}
	res, err := callableMain.Call(context.Background(), []byte(`{"skill":"hyperbot-guide"}`))
	if err != nil {
		t.Fatalf("main skill_load(hyperbot-guide) failed: %v", err)
	}
	if res != "loaded: hyperbot-guide" {
		t.Fatalf("main skill_load result = %v, want %q", res, "loaded: hyperbot-guide")
	}

	workerAgent, err := r.initWorker()
	if err != nil {
		t.Fatalf("initWorker: %v", err)
	}
	workerLoad := findTool(workerAgent.Tools(), "skill_load")
	if skillEnumHas(workerLoad, "hyperbot-guide") {
		t.Fatal("worker skill_load schema must not include hyperbot-guide")
	}
	callableWorker, ok := workerLoad.(tool.CallableTool)
	if !ok {
		t.Fatalf("worker skill_load is %T, want tool.CallableTool", workerLoad)
	}
	if _, err := callableWorker.Call(context.Background(), []byte(`{"skill":"hyperbot-guide"}`)); err == nil {
		t.Fatal("worker skill_load(hyperbot-guide) must return error")
	}

	// 新增用户技能 + 覆盖同名 hyperbot-guide：下轮 refresh 后两者均按预期生效。
	customDir := filepath.Join(skillsDir, "custom-tool")
	overrideDir := filepath.Join(skillsDir, "hyperbot-guide")
	for dir, body := range map[string]string{
		customDir:   "---\nname: custom-tool\ndescription: user custom\n---\ncustom body\n",
		overrideDir: "---\nname: hyperbot-guide\ndescription: user override\n---\noverridden guide body\n",
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := r.refreshSkills(context.Background()); err != nil {
		t.Fatalf("refreshSkills: %v", err)
	}

	if got := e.StartupInfo().Skills; got != 2 {
		t.Fatalf("StartupInfo().Skills = %d, want 2", got)
	}
	if items := e.SkillItems(); len(items) != 2 {
		t.Fatalf("SkillItems() len = %d, want 2 (%+v)", len(items), items)
	}

	mainAgent2, err := r.initMainAgent()
	if err != nil {
		t.Fatalf("initMainAgent after refresh: %v", err)
	}
	mainLoad2 := findTool(mainAgent2.Tools(), "skill_load")
	if !skillEnumHas(mainLoad2, "custom-tool") || !skillEnumHas(mainLoad2, "hyperbot-guide") {
		t.Fatal("main agent must see both custom-tool and hyperbot-guide after refresh")
	}
	skGuide, err := r.mainSkillRepoSnapshot().Get("hyperbot-guide")
	if err != nil || !strings.Contains(skGuide.Body, "overridden guide body") {
		t.Fatalf("user skill did not override hyperbot-guide: sk=%+v err=%v", skGuide, err)
	}

	workerAgent2, err := r.initWorker()
	if err != nil {
		t.Fatalf("initWorker after refresh: %v", err)
	}
	workerLoad2 := findTool(workerAgent2.Tools(), "skill_load")
	if !skillEnumHas(workerLoad2, "custom-tool") {
		t.Fatal("worker must see user skill custom-tool after refresh")
	}
}
