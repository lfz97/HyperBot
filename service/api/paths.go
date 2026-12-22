package api

import (
	"fmt"
	"regexp"
)

// 单根目录（默认 ~/.hyperbot/）共享目录布局常量，供 boot、gateway 与测试统一引用。
const (
	DefaultConfigFolder = ".hyperbot"
	DefaultAgentsFolder = "agents"
	DefaultSkillsFolder = "skills"
	DefaultStateFolder  = "state"
	DefaultCacheFolder  = "cache"
	DefaultLogsFolder   = "logs"
)

// AgentIDPattern 约束目录式 Agent 的主键：小写字母开头，仅字母/数字/下划线/短横，最长 32。
// 同时充当路径护栏（agentID 直接作为 agents/<id> 目录名，排除分隔符与 ".."）。
const AgentIDPattern = `^[a-z][a-z0-9_-]{0,31}$`

var agentIDRegexp = regexp.MustCompile(AgentIDPattern)

// IsValidAgentID 判断给定 agentID 是否符合目录式 Agent 命名规范。
func IsValidAgentID(id string) bool {
	return agentIDRegexp.MatchString(id)
}

// ValidateAgentID 校验 agentID 命名规范，不合法时返回带规则说明的错误。
func ValidateAgentID(id string) error {
	if !agentIDRegexp.MatchString(id) {
		return fmt.Errorf("invalid agent id %q (must match %s)", id, AgentIDPattern)
	}
	return nil
}
