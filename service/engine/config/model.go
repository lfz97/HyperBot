package config

import (
	"fmt"
	"strings"
)

const (
	// DefaultMaxViewImages 单轮最多投递的图片消息数默认值。
	DefaultMaxViewImages = 100
	// DefaultMaxTokens 模型单次生成最大 token 默认值。
	DefaultMaxTokens = 25600

	APITypeOpenAI    = "openai"
	APITypeAnthropic = "anthropic"
)

type Model struct {
	Model           string `yaml:"model"`
	BaseURL         string `yaml:"baseurl"`
	APIKey          string `yaml:"apikey"`
	APIType         string `yaml:"apitype"`     // "openai" or "anthropic"
	AuthHeader      string `yaml:"auth_header"` // 自定义认证请求头名（如 "Authorization" / "X-Api-Key"）；留空按 apitype 默认处理
	// LegacyAnthropicAuthHeaderTransfer 兼容旧配置读取，Normalize 时折算为 AuthHeader="Authorization"，写出时省略。
	LegacyAnthropicAuthHeaderTransfer bool   `yaml:"anthropicAuthHeaderTransfer,omitempty"`
	Stream                            bool   `yaml:"stream"`
	ContextWindow                     int    `yaml:"contextwindow"`
	MaxTokens                         int    `yaml:"maxtokens"`        // 默认 25600
	ReasoningEffort                   string `yaml:"reasoning_effort"` // 思考强度档位（low/medium/high/max 等），留空不下发该参数
	Vision                            bool   `yaml:"vision"`           // 为 true 时主 Agent 注册 view_image 工具（仅多模态模型开启）
	MaxViewImages                     *int   `yaml:"max_view_images"`  // 单轮最多投递的图片消息数，默认 100，0 表示不限制
	HttpTimeout                       int    `yaml:"httptimeout"`
}

// ValidateAPIType 校验 APIType 是否为受支持的协议类型。
func ValidateAPIType(apiType string) error {
	switch strings.ToLower(strings.TrimSpace(apiType)) {
	case APITypeOpenAI, APITypeAnthropic:
		return nil
	default:
		return fmt.Errorf("apitype must be %s or %s, got %q", APITypeOpenAI, APITypeAnthropic, apiType)
	}
}

// Normalize 规范化模型配置空白与大小写并填充默认值。
func (m *Model) Normalize() {
	m.Model = strings.TrimSpace(m.Model)
	m.BaseURL = strings.TrimSpace(m.BaseURL)
	m.APIKey = strings.TrimSpace(m.APIKey)
	m.AuthHeader = strings.TrimSpace(m.AuthHeader)
	m.ReasoningEffort = strings.TrimSpace(m.ReasoningEffort)
	if m.AuthHeader == "" && m.LegacyAnthropicAuthHeaderTransfer {
		m.AuthHeader = "Authorization"
	}
	m.LegacyAnthropicAuthHeaderTransfer = false
	if m.APIType != "" {
		m.APIType = strings.ToLower(strings.TrimSpace(m.APIType))
	}
	if m.MaxTokens == 0 {
		m.MaxTokens = DefaultMaxTokens
	}
	if m.MaxViewImages == nil {
		limit := DefaultMaxViewImages
		m.MaxViewImages = &limit
	}
}

// Validate 校验运行期必需的模型配置字段。
func (m Model) Validate() error {
	if strings.TrimSpace(m.Model) == "" {
		return fmt.Errorf("model.model is required")
	}
	if err := ValidateAPIType(m.APIType); err != nil {
		return err
	}
	if m.MaxTokens < 0 {
		return fmt.Errorf("model.maxtokens must be >= 0, got %d", m.MaxTokens)
	}
	if m.ContextWindow < 0 {
		return fmt.Errorf("model.contextwindow must be >= 0, got %d", m.ContextWindow)
	}
	if m.MaxViewImages != nil && *m.MaxViewImages < 0 {
		return fmt.Errorf("model.max_view_images must be >= 0, got %d", *m.MaxViewImages)
	}
	return nil
}

// MaxViewImagesLimit 返回单轮图片投递上限；未配置默认 100，0 表示不限制。
func (m *Model) MaxViewImagesLimit() int {
	if m.MaxViewImages == nil {
		return DefaultMaxViewImages
	}
	return *m.MaxViewImages
}
