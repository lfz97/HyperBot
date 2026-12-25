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
	PersonaWorkerFile = "WORKER.md"

	// 单文件与总长度预算，防止人设文件膨胀挤占上下文窗口
	personaFileMaxRunes     = 16000
	agentPromptMaxRunes     = 32000
	personaTruncateMarker   = "\n…[truncated]"
	personaBootstrapHeading = "# Persona Setup (Uninitialized)"
)

// agentPaths 是单个 Agent 按约定解析后的目录基准，供配置解析与人设拼装共用。
type agentPaths struct {
	homeDir   string
	workDir   string
	dataDir   string
	skillDirs []string
}

// resolveAgentPaths 按约定解析根目录、共享工作目录、Agent 私有数据目录与叠加技能目录。
func resolveAgentPaths(agentID string, opts StoreOptions) agentPaths {
	homeDir := strings.TrimSpace(opts.HomeDir)
	if homeDir == "" && opts.ConfigPath != "" {
		homeDir = filepath.Dir(opts.ConfigPath)
	}

	workDir := strings.TrimSpace(opts.WorkDir)
	var dataDir string
	if homeDir != "" {
		dataDir = agentDataDir(homeDir, agentID)
	}

	// 私有技能目录优先于全局共享技能目录
	var skillDirs []string
	if dataDir != "" {
		skillDirs = appendUniquePath(skillDirs, filepath.Join(dataDir, DefaultSkillsFolder))
	}
	if homeDir != "" {
		skillDirs = appendUniquePath(skillDirs, filepath.Join(homeDir, DefaultSkillsFolder))
	}

	return agentPaths{homeDir: homeDir, workDir: workDir, dataDir: dataDir, skillDirs: skillDirs}
}

// defaultPersona 是未提供 SOUL.md 时的兜底人设。
func defaultPersona(name string) string {
	return "# Agent\nYou are " + name + ", an autonomous agent. You own the outcome."
}

// assembleAgentPrompt 按固定顺序拼装注入给 Engine 的 AgentPrompt：
// 人设 → 作业规范 → 用户画像 → 宿主管理段。
// 人设在最前确立基调，其后是客观规范与宿主上下文；与代码守卫强绑定的运行时协议仍由 Engine 内置。
func assembleAgentPrompt(agentID, name string, p agentPaths) (string, error) {
	var sections []string

	var soul, rules, user string
	var hasSoul bool
	var err error
	if p.dataDir != "" {
		soul, err = readPersonaFile(filepath.Join(p.dataDir, PersonaSoulFile))
		if err != nil {
			return "", fmt.Errorf("agent %q read %s: %w", agentID, PersonaSoulFile, err)
		}
		hasSoul = soul != ""
	}
	if !hasSoul {
		soul = defaultPersona(name)
	}
	sections = append(sections, soul)

	if p.dataDir != "" {
		rules, err = readPersonaFile(filepath.Join(p.dataDir, PersonaAgentsFile))
		if err != nil {
			return "", fmt.Errorf("agent %q read %s: %w", agentID, PersonaAgentsFile, err)
		}
		if rules != "" {
			sections = append(sections, rules)
		}

		// 用户画像：Agent 私有优先，否则回落全局
		user, err = readPersonaFile(filepath.Join(p.dataDir, PersonaUserFile))
		if err != nil {
			return "", fmt.Errorf("agent %q read private %s: %w", agentID, PersonaUserFile, err)
		}
	}
	if user == "" && p.homeDir != "" {
		user, err = readPersonaFile(filepath.Join(p.homeDir, PersonaUserFile))
		if err != nil {
			return "", fmt.Errorf("read global %s: %w", PersonaUserFile, err)
		}
	}
	if user != "" {
		sections = append(sections, user)
	}

	if p.dataDir != "" && !hasSoul && rules == "" {
		sections = append(sections, personaBootstrapSignal(p, user == ""))
	}

	sections = append(sections, hostContext(agentID, name, p))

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

// assembleWorkerPrompt 读取该 Agent 可选的 WORKER.md，作为后台 Worker 的领域补充提示词。
func assembleWorkerPrompt(agentID string, p agentPaths) (string, error) {
	if strings.TrimSpace(p.dataDir) == "" {
		return "", nil
	}
	worker, err := readPersonaFile(filepath.Join(p.dataDir, PersonaWorkerFile))
	if err != nil {
		return "", fmt.Errorf("agent %q read %s: %w", agentID, PersonaWorkerFile, err)
	}
	if worker == "" {
		return "", nil
	}
	return capRunes(worker, personaFileMaxRunes), nil
}

// readPersonaFile 读取人设文件；不存在或空白返回空串（属正常可选槽位）。
func readPersonaFile(path string) (string, error) {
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

// personaBootstrapSignal 在新 Agent 尚未创建 SOUL.md 与 AGENTS.md 时注入简短引导信号，
// 引导用户描述人设与规范并在写盘后提示 /reload；任一文件就绪并重载后自动消失。
func personaBootstrapSignal(p agentPaths, missingUser bool) string {
	soulPath := filepath.Join(p.dataDir, PersonaSoulFile)
	rulesPath := filepath.Join(p.dataDir, PersonaAgentsFile)

	var sb strings.Builder
	sb.WriteString(personaBootstrapHeading + "\n\n")
	sb.WriteString("This agent is newly created and does not have `" + PersonaSoulFile + "` or `" + PersonaAgentsFile + "` yet.\n")
	sb.WriteString("- If the user opens with a greeting or asks to set you up, warmly invite them to describe your role, tone/personality (`" + PersonaSoulFile + "`), and operating rules/boundaries (`" + PersonaAgentsFile + "`) in 2-3 brief questions.")
	if missingUser {
		sb.WriteString(" You may also optionally ask about their stable preferences (`" + PersonaUserFile + "`).")
	}
	sb.WriteString("\n")
	sb.WriteString("- If the user starts with a concrete task, fulfill the task first and add only a brief note at the end offering to customize your persona. If they decline or prefer defaults, stop asking.\n")
	sb.WriteString("- Once they describe what they want, save persona/tone to `" + soulPath + "` and rules/boundaries to `" + rulesPath + "`")
	if missingUser {
		privateUser := filepath.Join(p.dataDir, PersonaUserFile)
		if p.homeDir != "" {
			sb.WriteString(" (and optional user preferences to `" + privateUser + "` or shared `" + filepath.Join(p.homeDir, PersonaUserFile) + "`)")
		} else {
			sb.WriteString(" (and optional user preferences to `" + privateUser + "`)")
		}
	}
	sb.WriteString(", then tell the user to run `/reload` so the new persona takes effect.\n")
	return sb.String()
}

// hostContext 是注入全部主 Agent 的宿主语境：携带当前展示名与稳定 ID、解析路径、红线约束与 hyperbot-guide 加载提示，
// 不在系统提示词重复工具清单（由工具 schema 与 hyperbot-guide 按需承载）。
func hostContext(agentID, name string, p agentPaths) string {
	var sb strings.Builder
	sb.WriteString("# Host Management Context\n\n")
	sb.WriteString("You are running on this HyperBot host. Load the `hyperbot-guide` skill via `skill_load` before managing agents or MCP servers, authoring skills or persona files, troubleshooting logs, or answering HyperBot usage questions.\n\n")
	if name != "" && agentID != "" {
		sb.WriteString("- Agent identity: `" + name + "` (id: `" + agentID + "`).\n")
	} else if name != "" {
		sb.WriteString("- Agent identity: `" + name + "`.\n")
	} else if agentID != "" {
		sb.WriteString("- Agent identity: id `" + agentID + "`.\n")
	}
	if p.homeDir != "" {
		sb.WriteString("- Config directory: `" + p.homeDir + "` (`" + DefaultConfigFile + "`, `" + DefaultMCPFile + "`, `" + DefaultAdaptersFile + "`, `" + DefaultTUIFile + "`, shared `" + DefaultSkillsFolder + "/`, global `" + PersonaUserFile + "`, `" + DefaultStateFolder + "/`, `" + DefaultCacheFolder + "/`, `" + DefaultLogsFolder + "/` (`daemon.log`, `adapter.log`, `tui.log`, `agents/<agent-id>.log`), `" + DefaultAgentsFolder + "/<agent-id>/" + DefaultAgentFile + "`).\n")
	} else {
		sb.WriteString("- Host files: `" + DefaultConfigFile + "`, `" + DefaultMCPFile + "`, `" + DefaultAdaptersFile + "`, `" + DefaultTUIFile + "`, shared `" + DefaultSkillsFolder + "/`, global `" + PersonaUserFile + "`, `" + DefaultStateFolder + "/`, `" + DefaultCacheFolder + "/`, `" + DefaultLogsFolder + "/` (`daemon.log`, `adapter.log`, `tui.log`, `agents/<agent-id>.log`), `" + DefaultAgentsFolder + "/<agent-id>/" + DefaultAgentFile + "`.\n")
	}
	if p.dataDir != "" {
		sb.WriteString("- Your data directory: `" + p.dataDir + "` (`" + DefaultAgentFile + "`, `" + PersonaSoulFile + "`, `" + PersonaAgentsFile + "`, `" + PersonaUserFile + "`, `" + PersonaWorkerFile + "`, private `" + DefaultSkillsFolder + "/`).\n")
	}
	sb.WriteString("\nNew or self-authored skills belong in your private `" + DefaultSkillsFolder + "/` directory; do not create, modify, or delete skills in the shared directory unless the user explicitly asks to share them across all agents. Never edit `" + DefaultConfigFile + "`, `" + DefaultMCPFile + "`, or `" + DefaultAdaptersFile + "` directly with file or shell tools. Use the provided host tools for adding/updating agents and managing MCP servers, and direct the user to `/model`, `/im`, or manual editing for human-only settings (models, API keys, HTTP/IM adapter settings, `observability`, or deleting agents).\n")
	return sb.String()
}
