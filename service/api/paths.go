package api

import (
	"fmt"
	"regexp"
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
