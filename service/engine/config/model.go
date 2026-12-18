package config

import "strings"

const (
	// DefaultMaxViewImages 单轮最多投递的图片消息数默认值。
	DefaultMaxViewImages = 100
	// DefaultMaxTokens 模型单次生成最大 token 默认值。
	DefaultMaxTokens = 25600

	APITypeOpenAI    = "openai"
	APITypeAnthropic = "anthropic"
)

type Model struct {
	Model           string `json:"model"`
	BaseURL         string `json:"baseurl"`
	APIKey          string `json:"apikey"`
	APIType         string `json:"apitype"`               // "openai" or "anthropic"
	AuthHeader      string `json:"auth_header,omitempty"` // 自定义认证请求头名（如 "Authorization" / "X-Api-Key"）；留空按 apitype 默认处理
	Stream          bool   `json:"stream"`
	ContextWindow   int    `json:"contextwindow"`
	MaxTokens       int    `json:"maxtokens"`                  // 默认 25600
	ReasoningEffort string `json:"reasoning_effort,omitempty"` // 思考强度档位（low/medium/high/max 等），留空不下发该参数
	Vision          bool   `json:"vision"`                     // 为 true 时主 Agent 注册 view_image 工具（仅多模态模型开启）
	MaxViewImages   *int   `json:"max_view_images,omitempty"`  // 单轮最多投递的图片消息数，默认 100，0 表示不限制
	HttpTimeout     int    `json:"httptimeout"`
}

// ReasoningEffortPtr 未配置（空串）返回 nil：框架对 nil 不下发 reasoning_effort 字段。
func (m *Model) ReasoningEffortPtr() *string {
	if m == nil || strings.TrimSpace(m.ReasoningEffort) == "" {
		return nil
	}
	v := strings.TrimSpace(m.ReasoningEffort)
	return &v
}

// MaxViewImagesLimit 返回单轮图片投递上限；未配置默认 100，0 表示不限制。
func (m *Model) MaxViewImagesLimit() int {
	if m == nil || m.MaxViewImages == nil {
		return DefaultMaxViewImages
	}
	return *m.MaxViewImages
}

// Clone 返回 Model 的深拷贝，隔离可选指针字段。
func (m Model) Clone() Model {
	cp := m
	if m.MaxViewImages != nil {
		limit := *m.MaxViewImages
		cp.MaxViewImages = &limit
	}
	return cp
}
