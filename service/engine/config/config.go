package config

import "slices"

// Config 为 Gateway 注入给单个 Engine 实例的纯内存只读运行时配置快照。
// Engine 不读写配置文件、不执行配置校验。
// AgentID 是稳定配置主键（会话/记忆/待办的存储键），AgentName 仅用于提示词自称与 UI 展示。
type Config struct {
	AgentID      string
	AgentName    string
	Workspace    string
	DataDir      string
	SkillDirs    []string
	OutputDir    string
	AgentPrompt  string
	WorkerPrompt string
	Model        Model
	HttpMcp      []HttpMCP
	StdinMcp     []StdinMCP
}

// Clone 返回 Config 的深拷贝，防止调用方后续修改底层切片/map/指针影响已发布的快照。
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	cp := *c
	cp.SkillDirs = slices.Clone(c.SkillDirs)
	cp.Model = c.Model.Clone()
	cp.HttpMcp = CloneHttpMCPs(c.HttpMcp)
	cp.StdinMcp = CloneStdinMCPs(c.StdinMcp)
	return &cp
}

type Observability struct {
	Service  string `json:"service"`
	Host     string `json:"host"`
	Public   string `json:"public"`
	Secret   string `json:"secret"`
	Insecure bool   `json:"insecure"`
	Enabled  bool   `json:"enabled"`
}
