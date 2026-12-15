package config

// Config 为 Gateway 注入给单个 Engine 实例的纯内存只读运行时配置快照。
// Engine 不读写配置文件、不执行配置校验。
// AgentID 是稳定配置主键（会话/记忆/待办的存储键），AgentName 仅用于提示词自称与 UI 展示。
type Config struct {
	AgentID             string
	AgentName           string
	IncludeBuiltinGuide bool
	DefaultUserID       string
	Workspace           string
	DataDir             string
	SkillDirs           []string
	OutputDir           string
	AgentPrompt         string
	Model               Model
	HttpMcp             []HttpMCP
	StdinMcp            []StdinMCP
}

// Clone 返回 Config 的深拷贝，防止调用方后续修改底层切片/map/指针影响已发布的快照。
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	cp := *c
	if len(c.SkillDirs) > 0 {
		cp.SkillDirs = append([]string(nil), c.SkillDirs...)
	} else if c.SkillDirs != nil {
		cp.SkillDirs = []string{}
	}
	if c.Model.MaxViewImages != nil {
		limit := *c.Model.MaxViewImages
		cp.Model.MaxViewImages = &limit
	}
	if len(c.HttpMcp) > 0 {
		cp.HttpMcp = make([]HttpMCP, len(c.HttpMcp))
		for i, h := range c.HttpMcp {
			cp.HttpMcp[i] = h
			if len(h.Headers) > 0 {
				hdrs := make(map[string]string, len(h.Headers))
				for k, v := range h.Headers {
					hdrs[k] = v
				}
				cp.HttpMcp[i].Headers = hdrs
			}
		}
	} else if c.HttpMcp != nil {
		cp.HttpMcp = []HttpMCP{}
	}
	if len(c.StdinMcp) > 0 {
		cp.StdinMcp = make([]StdinMCP, len(c.StdinMcp))
		for i, s := range c.StdinMcp {
			cp.StdinMcp[i] = s
			if len(s.Args) > 0 {
				cp.StdinMcp[i].Args = append([]string(nil), s.Args...)
			} else if s.Args != nil {
				cp.StdinMcp[i].Args = []string{}
			}
		}
	} else if c.StdinMcp != nil {
		cp.StdinMcp = []StdinMCP{}
	}
	return &cp
}
