package engine

import (
	"embed"
	"fmt"
	iofs "io/fs"
	"path"
	"sort"
	"strings"

	"gopkg.in/yaml.v2"
	"trpc.group/trpc-go/trpc-agent-go/skill"
)

//go:embed builtinskills
var builtinSkillsFS embed.FS

// embedSkillRepo 基于只读 fs.FS（如 embed.FS）在内存中提供技能定义。
type embedSkillRepo struct {
	skills map[string]*skill.Skill
}

var (
	_ skill.Repository       = (*embedSkillRepo)(nil)
	_ skill.Repository       = (*compositeSkillRepo)(nil)
	_ skill.RootedRepository = (*compositeSkillRepo)(nil)
)

func mustLoadBuiltinSkills() skill.Repository {
	repo, err := newEmbedSkillRepo(builtinSkillsFS, "builtinskills")
	if err != nil {
		panic(fmt.Sprintf("load builtin skills: %v", err))
	}
	return repo
}

func newEmbedSkillRepo(fsys iofs.FS, root string) (*embedSkillRepo, error) {
	if fsys == nil {
		return nil, fmt.Errorf("skill fs is nil")
	}
	cleanRoot := path.Clean(strings.TrimSpace(root))
	if cleanRoot == "" {
		cleanRoot = "."
	}

	skillsMap := make(map[string]*skill.Skill)
	err := iofs.WalkDir(fsys, cleanRoot, func(p string, d iofs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			return nil
		}
		skillPath := path.Join(p, skill.SkillFile)
		info, statErr := iofs.Stat(fsys, skillPath)
		if statErr != nil || info.IsDir() {
			return nil
		}

		raw, readErr := iofs.ReadFile(fsys, skillPath)
		if readErr != nil {
			return fmt.Errorf("read %s: %w", skillPath, readErr)
		}
		sum, body, parseErr := parseEmbeddedSkill(p, string(raw))
		if parseErr != nil {
			return fmt.Errorf("parse %s: %w", skillPath, parseErr)
		}
		if _, dup := skillsMap[sum.Name]; dup {
			return fmt.Errorf("duplicate builtin skill %q", sum.Name)
		}
		docs, docsErr := readEmbedSkillDocs(fsys, p)
		if docsErr != nil {
			return fmt.Errorf("read docs for %q: %w", sum.Name, docsErr)
		}
		skillsMap[sum.Name] = &skill.Skill{
			Summary: sum,
			Body:    body,
			Docs:    docs,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &embedSkillRepo{skills: skillsMap}, nil
}

func parseEmbeddedSkill(skillDir, text string) (skill.Summary, string, error) {
	fm, body, hasFM := splitSkillFrontMatter(text)
	var meta struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	if hasFM {
		if err := yaml.Unmarshal([]byte(fm), &meta); err != nil {
			return skill.Summary{}, "", fmt.Errorf("invalid yaml front matter: %w", err)
		}
	}
	name := strings.TrimSpace(meta.Name)
	if name == "" {
		name = path.Base(skillDir)
	}
	if name == "" || name == "." || name == "/" {
		return skill.Summary{}, "", fmt.Errorf("skill name is required")
	}
	return skill.Summary{
		Name:        name,
		Description: strings.TrimSpace(meta.Description),
	}, body, nil
}

func splitSkillFrontMatter(text string) (frontMatter, body string, hasFM bool) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		return "", text, false
	}
	rest := text[4:]
	if strings.HasPrefix(rest, "---\n") {
		return "", rest[4:], true
	}
	if rest == "---" {
		return "", "", true
	}
	if idx := strings.Index(rest, "\n---\n"); idx >= 0 {
		return rest[:idx], rest[idx+5:], true
	}
	if strings.HasSuffix(rest, "\n---") {
		return rest[:len(rest)-4], "", true
	}
	return "", text, false
}

func readEmbedSkillDocs(fsys iofs.FS, dir string) ([]skill.Doc, error) {
	var docs []skill.Doc
	err := iofs.WalkDir(fsys, dir, func(p string, d iofs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if strings.EqualFold(d.Name(), skill.SkillFile) {
			return nil
		}
		if !isSkillDocFile(d.Name()) {
			return nil
		}
		rel := p
		if dir != "." {
			rel = strings.TrimPrefix(p, dir+"/")
		}
		b, err := iofs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		docs = append(docs, skill.Doc{
			Path:    rel,
			Content: string(b),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(docs, func(i, j int) bool {
		return docs[i].Path < docs[j].Path
	})
	return docs, nil
}

func isSkillDocFile(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".txt")
}

func (r *embedSkillRepo) Summaries() []skill.Summary {
	out := make([]skill.Summary, 0, len(r.skills))
	for _, sk := range r.skills {
		out = append(out, sk.Summary)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

func (r *embedSkillRepo) Get(name string) (*skill.Skill, error) {
	sk, ok := r.skills[name]
	if !ok {
		return nil, fmt.Errorf("skill %q not found", name)
	}
	docs := make([]skill.Doc, len(sk.Docs))
	copy(docs, sk.Docs)
	return &skill.Skill{
		Summary: sk.Summary,
		Body:    sk.Body,
		Docs:    docs,
	}, nil
}

// Path 对纯内存内置技能返回错误，避免框架将空路径清成 "." 注入错误目录提示。
func (r *embedSkillRepo) Path(name string) (string, error) {
	return "", fmt.Errorf("builtin skill %q has no filesystem path", name)
}

// compositeSkillRepo 按优先级顺序聚合多个技能仓库，同名技能由先出现的仓库覆盖。
type compositeSkillRepo struct {
	repos []skill.Repository
}

func newCompositeSkillRepo(repos ...skill.Repository) skill.Repository {
	filtered := make([]skill.Repository, 0, len(repos))
	for _, repo := range repos {
		if repo != nil {
			filtered = append(filtered, repo)
		}
	}
	switch len(filtered) {
	case 0:
		return nil
	case 1:
		return filtered[0]
	default:
		return &compositeSkillRepo{repos: filtered}
	}
}

func (c *compositeSkillRepo) Summaries() []skill.Summary {
	seen := make(map[string]struct{})
	var out []skill.Summary
	for _, repo := range c.repos {
		if repo == nil {
			continue
		}
		for _, s := range repo.Summaries() {
			if _, dup := seen[s.Name]; dup {
				continue
			}
			seen[s.Name] = struct{}{}
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

func (c *compositeSkillRepo) Get(name string) (*skill.Skill, error) {
	for _, repo := range c.repos {
		if repo == nil {
			continue
		}
		if sk, err := repo.Get(name); err == nil && sk != nil {
			return sk, nil
		}
	}
	return nil, fmt.Errorf("skill %q not found", name)
}

func (c *compositeSkillRepo) Path(name string) (string, error) {
	for _, repo := range c.repos {
		if repo == nil {
			continue
		}
		// 仅由首个拥有该技能的仓库提供路径，避免高优先级内置技能落回低优先级磁盘路径。
		if _, err := repo.Get(name); err == nil {
			return repo.Path(name)
		}
	}
	return "", fmt.Errorf("skill %q not found", name)
}

func (c *compositeSkillRepo) Roots() []string {
	var roots []string
	seen := make(map[string]struct{})
	for _, repo := range c.repos {
		rr, ok := repo.(skill.RootedRepository)
		if !ok || rr == nil {
			continue
		}
		for _, root := range rr.Roots() {
			if root == "" {
				continue
			}
			if _, dup := seen[root]; dup {
				continue
			}
			seen[root] = struct{}{}
			roots = append(roots, root)
		}
	}
	return roots
}
