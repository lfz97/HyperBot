package gateway

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 人设文件槽位：职责单一，便于人改、Git 管，也便于 Agent 自己修订。
const (
	PersonaSoulFile   = "SOUL.md"
	PersonaAgentsFile = "AGENTS.md"
	PersonaUserFile   = "USER.md"

	// 单文件与总长度预算，防止人设文件膨胀挤占上下文窗口
	personaFileMaxRunes   = 16000
	agentPromptMaxRunes   = 32000
	personaTruncateMarker = "\n…[truncated]"
)

// agentPaths 是单个 Agent 解析后的目录基准，供配置解析与人设拼装满共用。
type agentPaths struct {
	configDir string
	workspace string
	dataDir   string
	skillDirs []string
}

// resolveAgentPaths 解析配置目录、工作目录、数据目录与按优先级叠加的技能目录。
func resolveAgentPaths(agentID string, ag AgentConfig, opts StoreOptions) agentPaths {
	configDir := strings.TrimSpace(opts.ConfigDir)
	if configDir == "" && opts.ConfigPath != "" {
		configDir = filepath.Dir(opts.ConfigPath)
	}
	resolveDir := func(p string) string {
		if p != "" && !filepath.IsAbs(p) && configDir != "" {
			return filepath.Join(configDir, p)
		}
		return p
	}

	workspace := resolveDir(strings.TrimSpace(ag.Workspace))
	if workspace == "" {
		workspace = strings.TrimSpace(opts.WorkDir)
	}
	dataDir := resolveDir(strings.TrimSpace(ag.DataDir))
	if dataDir == "" && configDir != "" {
		dataDir = filepath.Join(configDir, "agents", agentID)
	}

	// 私有技能覆盖全局共享技能；显式 skills_dir 优先于默认全局目录
	globalSkills := resolveDir(strings.TrimSpace(ag.SkillsDir))
	if globalSkills == "" && configDir != "" {
		globalSkills = filepath.Join(configDir, DefaultSkillsFolder)
	}
	var skillDirs []string
	if dataDir != "" {
		skillDirs = appendUniquePath(skillDirs, filepath.Join(dataDir, DefaultSkillsFolder))
	}
	skillDirs = appendUniquePath(skillDirs, globalSkills)

	return agentPaths{configDir: configDir, workspace: workspace, dataDir: dataDir, skillDirs: skillDirs}
}

// personaPaths 返回参与人设拼装的全部文件路径，含尚不存在的路径——
// 热重载靠指纹表探测「文件从无到有」，只登记已存在的文件会漏掉新建人设。
func personaPaths(agentID string, ag AgentConfig, opts StoreOptions) []string {
	p := resolveAgentPaths(agentID, ag, opts)
	var paths []string
	if p.dataDir != "" {
		paths = append(paths,
			filepath.Join(p.dataDir, PersonaSoulFile),
			filepath.Join(p.dataDir, PersonaAgentsFile),
			filepath.Join(p.dataDir, PersonaUserFile),
		)
	}
	if p.configDir != "" {
		paths = append(paths, filepath.Join(p.configDir, PersonaUserFile))
	}
	if pf := strings.TrimSpace(ag.PromptFile); pf != "" {
		if !filepath.IsAbs(pf) && p.configDir != "" {
			pf = filepath.Join(p.configDir, pf)
		}
		paths = append(paths, pf)
	}
	return paths
}

// defaultPersona 是未提供 SOUL.md 时的兜底人设。
func defaultPersona(name string) string {
	return "# Agent\nYou are " + name + ", an autonomous agent. You own the outcome."
}

// assembleAgentPrompt 按固定顺序拼装注入给 Engine 的 AgentPrompt：
// 人设 → 作业规范 → 用户画像 → 内联 prompt/prompt_file → 宿主管理段（仅 admin）。
// 人设在最前确立基调，其后是客观规范；与代码守卫强绑定的运行时协议仍由 Engine 内置。
func assembleAgentPrompt(agentID, name string, ag AgentConfig, admin bool, p agentPaths) (string, error) {
	var sections []string

	soul, err := readPersonaFile(filepath.Join(p.dataDir, PersonaSoulFile))
	if err != nil {
		return "", fmt.Errorf("agent %q read %s: %w", agentID, PersonaSoulFile, err)
	}
	if soul == "" {
		soul = defaultPersona(name)
	}
	sections = append(sections, soul)

	rules, err := readPersonaFile(filepath.Join(p.dataDir, PersonaAgentsFile))
	if err != nil {
		return "", fmt.Errorf("agent %q read %s: %w", agentID, PersonaAgentsFile, err)
	}
	if rules != "" {
		sections = append(sections, rules)
	}

	// 用户画像：Agent 私有优先，否则回落全局
	user, err := readPersonaFile(filepath.Join(p.dataDir, PersonaUserFile))
	if err != nil {
		return "", fmt.Errorf("agent %q read private %s: %w", agentID, PersonaUserFile, err)
	}
	if user == "" && p.configDir != "" {
		user, err = readPersonaFile(filepath.Join(p.configDir, PersonaUserFile))
		if err != nil {
			return "", fmt.Errorf("read global %s: %w", PersonaUserFile, err)
		}
	}
	if user != "" {
		sections = append(sections, user)
	}

	if inline := strings.TrimSpace(ag.Prompt); inline != "" {
		sections = append(sections, inline)
	}
	if pf := strings.TrimSpace(ag.PromptFile); pf != "" {
		if !filepath.IsAbs(pf) && p.configDir != "" {
			pf = filepath.Join(p.configDir, pf)
		}
		raw, err := os.ReadFile(pf)
		if err != nil {
			return "", fmt.Errorf("agent %q read prompt_file %s: %w", agentID, pf, err)
		}
		if text := strings.TrimSpace(string(raw)); text != "" {
			sections = append(sections, text)
		}
	}
	if admin {
		sections = append(sections, hostAdminContext(p))
	}

	var sb strings.Builder
	for _, sec := range sections {
		sec = capRunes(sec, personaFileMaxRunes)
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(sec)
	}
	return capRunes(sb.String(), agentPromptMaxRunes), nil
}

// readPersonaFile 读取人设文件；不存在或空白返回空串（属正常可选槽位）。
func readPersonaFile(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func capRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimRight(string(r[:max]), " \t\n") + personaTruncateMarker
}

// hostAdminContext 是仅注入管理型 Agent 的宿主语境：只给解析路径、红线约束与 hyperbot-guide 加载提示，
// 不在系统提示词重复工具清单（由工具 schema 与 hyperbot-guide 按需承载）。
func hostAdminContext(p agentPaths) string {
	var sb strings.Builder
	sb.WriteString("# Host Management Context\n\n")
	sb.WriteString("You are a management agent for this HyperBot host. Load the `hyperbot-guide` skill via `skill_load` before managing agents or MCP servers, authoring skills or persona files, troubleshooting logs, or answering HyperBot usage questions.\n\n")
	if p.configDir != "" {
		sb.WriteString("- Config directory: `" + p.configDir + "` (`" + DefaultConfigFile + "`, shared `" + DefaultSkillsFolder + "/`, global `" + PersonaUserFile + "`, `" + DefaultLogFile + "`, `agents/<agent-id>/`).\n")
	} else {
		sb.WriteString("- Host files: `" + DefaultConfigFile + "`, shared `" + DefaultSkillsFolder + "/`, global `" + PersonaUserFile + "`, `" + DefaultLogFile + "`, `agents/<agent-id>/`.\n")
	}
	if p.dataDir != "" {
		sb.WriteString("- Your data directory: `" + p.dataDir + "` (`" + PersonaSoulFile + "`, `" + PersonaAgentsFile + "`, `" + PersonaUserFile + "`, private `" + DefaultSkillsFolder + "/`).\n")
	}
	sb.WriteString("\nNever edit `" + DefaultConfigFile + "` directly with file or shell tools. Use the provided host tools for allowed changes, and direct the user to `/config` or manual editing for human-only settings (models, API keys, `observability`, deleting agents, or changing `workspace` / `data_dir` / `admin`).\n")
	return sb.String()
}
