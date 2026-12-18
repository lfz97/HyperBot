package gateway

import (
	"fmt"
	"strconv"
	"strings"

	"HyperBot/service/api"
	"HyperBot/service/engine/config"
)

func defaultModelTemplate() config.Model {
	return DefaultGatewayConfig().Models[DefaultModelPreset]
}

func formatModelFields(m config.Model) map[string]string {
	def := defaultModelTemplate()
	if m.Model == "" {
		m.Model = def.Model
	}
	if m.BaseURL == "" {
		m.BaseURL = def.BaseURL
	}
	if strings.TrimSpace(m.APIKey) == PlaceholderAPIKey {
		m.APIKey = ""
	}
	if m.APIType == "" {
		m.APIType = def.APIType
	}
	if m.ContextWindow <= 0 {
		m.ContextWindow = def.ContextWindow
	}

	return map[string]string{
		api.ModelFieldModel:           m.Model,
		api.ModelFieldBaseURL:         m.BaseURL,
		api.ModelFieldAPIKey:          m.APIKey,
		api.ModelFieldAPIType:         m.APIType,
		api.ModelFieldContextWindow:   strconv.Itoa(m.ContextWindow),
		api.ModelFieldReasoningEffort: m.ReasoningEffort,
		api.ModelFieldVision:          strconv.FormatBool(m.Vision),
	}
}

// ModelPresetFields 返回指定模型预设名的 7 项可编辑表单字段；预设不存在时返回 (nil, false)。
func (s *ConfigStore) ModelPresetFields(preset string) (map[string]string, bool) {
	preset = strings.TrimSpace(preset)
	if preset == "" {
		return nil, false
	}
	cfg := s.snapshotOrLoadRaw()
	if cfg == nil {
		return nil, false
	}
	m, ok := cfg.Models[preset]
	if !ok {
		return nil, false
	}
	return formatModelFields(m), true
}

// ModelFields 返回指定 Agent 所属模型预设的 7 项表单字段；无缓存或文件时回退默认模板且不触盘写文件。
func (s *ConfigStore) ModelFields(agentID string) map[string]string {
	cfg := s.snapshotOrLoadRaw()
	if cfg == nil {
		cfg = DefaultGatewayConfig()
	}

	preset := defaultModelPresetFor(cfg.Models)
	if targetID := strings.TrimSpace(agentID); targetID != "" {
		if ag, ok := cfg.Agents[targetID]; ok && strings.TrimSpace(ag.Model) != "" {
			preset = strings.TrimSpace(ag.Model)
		}
	}

	m, ok := cfg.Models[preset]
	if !ok && len(cfg.Models) > 0 {
		m, ok = cfg.Models[defaultModelPresetFor(cfg.Models)]
	}
	if !ok {
		m = defaultModelTemplate()
	}
	return formatModelFields(m)
}

type parsedModelFields struct {
	model           string
	baseURL         string
	apiKey          string
	apiType         string
	ctxWindow       *int
	hasReasoning    bool
	reasoningEffort string
	vision          *bool
	hasAuthHeader   bool
	authHeader      string
}

func parseModelFieldMap(vals map[string]string) (parsedModelFields, error) {
	for _, k := range []string{api.ModelFieldModel, api.ModelFieldBaseURL, api.ModelFieldAPIKey, api.ModelFieldAPIType} {
		if strings.TrimSpace(vals[k]) == "" {
			return parsedModelFields{}, fmt.Errorf("model config field %q is required", k)
		}
	}
	if strings.TrimSpace(vals[api.ModelFieldAPIKey]) == PlaceholderAPIKey {
		return parsedModelFields{}, fmt.Errorf("model config field %q must not use placeholder %q", api.ModelFieldAPIKey, PlaceholderAPIKey)
	}
	if err := ValidateAPIType(vals[api.ModelFieldAPIType]); err != nil {
		return parsedModelFields{}, err
	}

	out := parsedModelFields{
		model:   vals[api.ModelFieldModel],
		baseURL: vals[api.ModelFieldBaseURL],
		apiKey:  vals[api.ModelFieldAPIKey],
		apiType: vals[api.ModelFieldAPIType],
	}
	if raw, ok := vals[api.ModelFieldContextWindow]; ok {
		raw = strings.TrimSpace(raw)
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return parsedModelFields{}, fmt.Errorf("model.contextwindow must be a positive integer, got %q", raw)
		}
		out.ctxWindow = &n
	}
	if raw, ok := vals[api.ModelFieldReasoningEffort]; ok {
		out.hasReasoning = true
		out.reasoningEffort = strings.TrimSpace(raw)
	}
	if raw, ok := vals[api.ModelFieldVision]; ok {
		raw = strings.ToLower(strings.TrimSpace(raw))
		switch raw {
		case "":
		case "true":
			v := true
			out.vision = &v
		case "false":
			v := false
			out.vision = &v
		default:
			return parsedModelFields{}, fmt.Errorf("model.vision must be \"true\" or \"false\", got %q", vals[api.ModelFieldVision])
		}
	}
	if raw, ok := vals[api.ModelFieldAuthHeader]; ok {
		out.hasAuthHeader = true
		out.authHeader = strings.TrimSpace(raw)
	}
	return out, nil
}

func applyParsedModelFields(m *config.Model, parsed parsedModelFields) {
	m.Model = parsed.model
	m.BaseURL = parsed.baseURL
	m.APIKey = parsed.apiKey
	m.APIType = parsed.apiType
	if parsed.ctxWindow != nil {
		m.ContextWindow = *parsed.ctxWindow
	}
	if parsed.hasReasoning {
		m.ReasoningEffort = parsed.reasoningEffort
	}
	if parsed.vision != nil {
		m.Vision = *parsed.vision
	}
	if parsed.hasAuthHeader {
		m.AuthHeader = parsed.authHeader
	}
}
