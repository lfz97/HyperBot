package gateway

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"HyperBot/service/api"
	"HyperBot/service/engine"
)

type imPlatformSpec struct {
	platform    string
	displayName string
}

var supportedIMPlatforms = []imPlatformSpec{
	{platform: api.IMPlatformQQ, displayName: "QQ Bot"},
}

func isSupportedIMPlatform(platform string) bool {
	for _, spec := range supportedIMPlatforms {
		if spec.platform == platform {
			return true
		}
	}
	return false
}

func parseIMAllowUsersInput(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '，' || r == ';' || r == '；' || unicode.IsSpace(r)
	})
	if len(parts) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func formatQQChannelFields(ch *QQChannelConfig) map[string]string {
	if ch == nil {
		return map[string]string{
			api.IMFieldEnabled:    "true",
			api.IMFieldAppID:      "",
			api.IMFieldAppSecret:  "",
			api.IMFieldAllowUsers: "",
		}
	}
	return map[string]string{
		api.IMFieldEnabled:    strconv.FormatBool(ch.Enabled),
		api.IMFieldAppID:      ch.AppID,
		api.IMFieldAppSecret:  ch.AppSecret,
		api.IMFieldAllowUsers: strings.Join(ch.AllowUsers, ", "),
	}
}

func parseQQChannelFieldMap(agentID string, vals map[string]string) (QQChannelConfig, error) {
	enabled := true
	if raw, ok := vals[api.IMFieldEnabled]; ok {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "", "true":
			enabled = true
		case "false":
			enabled = false
		default:
			return QQChannelConfig{}, fmt.Errorf("im enabled must be \"true\" or \"false\", got %q", raw)
		}
	}

	appID := strings.TrimSpace(vals[api.IMFieldAppID])
	if appID == "" {
		return QQChannelConfig{}, fmt.Errorf("im app_id is required")
	}
	if strings.ContainsAny(appID, " \t\r\n") {
		return QQChannelConfig{}, fmt.Errorf("im app_id must not contain whitespace")
	}

	appSecret := strings.TrimSpace(vals[api.IMFieldAppSecret])
	if appSecret == "" {
		return QQChannelConfig{}, fmt.Errorf("im app_secret is required")
	}

	return QQChannelConfig{
		Enabled:    enabled,
		AppID:      appID,
		AppSecret:  appSecret,
		Agent:      agentID,
		AllowUsers: parseIMAllowUsersInput(vals[api.IMFieldAllowUsers]),
	}, nil
}

// IMChannelFields 返回指定 Agent 在某 IM 平台的可编辑表单字段；平台不受支持时返回 (nil, false)。
func (s *ConfigStore) IMChannelFields(agentID, platform string) (map[string]string, bool) {
	platform = strings.ToLower(strings.TrimSpace(platform))
	if !isSupportedIMPlatform(platform) {
		return nil, false
	}
	agentID = strings.TrimSpace(agentID)
	cfg := s.snapshotOrLoadRaw()
	if cfg != nil && platform == api.IMPlatformQQ {
		for i := range cfg.Channels.QQ {
			if strings.TrimSpace(cfg.Channels.QQ[i].Agent) == agentID {
				return formatQQChannelFields(&cfg.Channels.QQ[i]), true
			}
		}
	}
	return formatQQChannelFields(nil), true
}

func (s *ConfigStore) saveIMChannel(agentID, platform string, vals map[string]string) (*GatewayConfig, bool, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, false, fmt.Errorf("gateway config path is not configured")
	}
	agentID = strings.TrimSpace(agentID)
	if !agentIDPattern.MatchString(agentID) {
		return nil, false, fmt.Errorf("invalid agent id %q (must match %s)", agentID, agentIDPattern.String())
	}
	platform = strings.ToLower(strings.TrimSpace(platform))
	if platform != api.IMPlatformQQ {
		return nil, false, fmt.Errorf("unsupported IM platform %q", platform)
	}
	next, err := parseQQChannelFieldMap(agentID, vals)
	if err != nil {
		return nil, false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadGatewayFileLocked(true)
	if err != nil {
		return nil, false, err
	}
	agents, warnings := scanAgentsDir(s.configDir(), cfg.Models)
	if _, ok := agents[agentID]; !ok {
		return nil, false, fmt.Errorf("agent %q not found", agentID)
	}

	for _, other := range cfg.Channels.QQ {
		if other.Agent == agentID {
			continue
		}
		if other.AppID == next.AppID {
			if other.Agent != "" {
				return nil, false, fmt.Errorf("app_id %q is already bound to agent %q", next.AppID, other.Agent)
			}
			return nil, false, fmt.Errorf("duplicate app_id %q", next.AppID)
		}
	}

	updatedQQ := make([]QQChannelConfig, 0, len(cfg.Channels.QQ)+1)
	replaced := false
	for _, ch := range cfg.Channels.QQ {
		if ch.Agent == agentID {
			if !replaced {
				updatedQQ = append(updatedQQ, next)
				replaced = true
			}
			continue
		}
		updatedQQ = append(updatedQQ, ch)
	}
	if !replaced {
		updatedQQ = append(updatedQQ, next)
	}
	cfg.Channels.QQ = updatedQQ

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, false, err
	}
	cfg.Agents = agents

	persisted, err := s.persistLocked(cfg, warnings)
	if err != nil {
		return nil, false, err
	}
	return persisted, next.Enabled, nil
}

func (s *ConfigStore) removeIMChannel(agentID string) (*GatewayConfig, bool, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, false, fmt.Errorf("gateway config path is not configured")
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return nil, false, fmt.Errorf("agent id is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadGatewayFileLocked(true)
	if err != nil {
		return nil, false, err
	}

	filtered := make([]QQChannelConfig, 0, len(cfg.Channels.QQ))
	removed := false
	for _, ch := range cfg.Channels.QQ {
		if ch.Agent == agentID {
			removed = true
			continue
		}
		filtered = append(filtered, ch)
	}
	if !removed {
		return s.current.Clone(), false, nil
	}
	if len(filtered) == 0 {
		cfg.Channels.QQ = nil
	} else {
		cfg.Channels.QQ = filtered
	}

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, false, err
	}
	agents, warnings := scanAgentsDir(s.configDir(), cfg.Models)
	cfg.Agents = agents

	persisted, err := s.persistLocked(cfg, warnings)
	if err != nil {
		return nil, false, err
	}
	return persisted, true, nil
}

// IMChannels 返回受支持 IM 平台列表，并标注指定 Agent 当前唯一绑定的脱敏渠道摘要。
func (g *Gateway) IMChannels(agentID string) []api.IMChannelSummary {
	agentID = strings.TrimSpace(agentID)
	g.mu.Lock()
	cfg := g.catalog
	g.mu.Unlock()
	if cfg == nil && g.store != nil {
		cfg = g.store.Snapshot()
	}

	out := make([]api.IMChannelSummary, 0, len(supportedIMPlatforms))
	for _, spec := range supportedIMPlatforms {
		summary := api.IMChannelSummary{
			Platform:    spec.platform,
			DisplayName: spec.displayName,
		}
		if cfg != nil && spec.platform == api.IMPlatformQQ {
			for i := range cfg.Channels.QQ {
				ch := cfg.Channels.QQ[i]
				if strings.TrimSpace(ch.Agent) != agentID {
					continue
				}
				allow, allowAll := parseAllowUsers(ch.AllowUsers)
				summary.Configured = true
				summary.Enabled = ch.Enabled
				summary.Account = ch.AppID
				summary.AllowUsersCount = len(allow)
				summary.AllowAll = allowAll
				break
			}
		}
		out = append(out, summary)
	}
	return out
}

// IMChannelFields 返回指定 Agent 在某 IM 平台的可编辑表单字段（供 /im 配置或编辑浮层预填）。
func (g *Gateway) IMChannelFields(agentID, platform string) (map[string]string, bool) {
	if g.store == nil {
		return nil, false
	}
	return g.store.IMChannelFields(agentID, platform)
}

// SaveIMChannel 校验并原子保存指定 Agent 的唯一 IM 渠道配置到 gateway.json（不重启运行中的 TUI 引擎）。
func (g *Gateway) SaveIMChannel(agentID, platform string, vals map[string]string) error {
	agentID = strings.TrimSpace(agentID)
	normalizedPlatform := strings.ToLower(strings.TrimSpace(platform))
	if err := g.requireReady("im config", false); err != nil {
		return err
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	g.mu.Lock()
	cfg := g.catalog
	g.mu.Unlock()
	if cfg == nil {
		return fmt.Errorf("gateway config is not loaded")
	}
	if _, ok := cfg.Agents[agentID]; !ok {
		return fmt.Errorf("agent %q not found", agentID)
	}

	updated, enabled, err := g.store.saveIMChannel(agentID, normalizedPlatform, vals)
	if err != nil {
		return err
	}
	if err := g.setCatalogLocked(updated); err != nil {
		return err
	}
	g.setGlobalNotice(engine.Notice{
		Kind: engine.NoticeSuccess,
		Code: api.NoticeCodeIMSaved,
		Params: map[string]string{
			"agent":    agentID,
			"platform": normalizedPlatform,
			"enabled":  strconv.FormatBool(enabled),
		},
	})
	return nil
}

// RemoveIMChannel 移除指定 Agent 在 gateway.json 中的 IM 渠道绑定（幂等，不重启运行中的 TUI 引擎）。
func (g *Gateway) RemoveIMChannel(agentID string) error {
	agentID = strings.TrimSpace(agentID)
	if err := g.requireReady("im config", false); err != nil {
		return err
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	updated, removed, err := g.store.removeIMChannel(agentID)
	if err != nil {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   api.NoticeCodeIMSaveFailed,
			Params: map[string]string{"err": err.Error()},
		})
		return err
	}
	if removed {
		if err := g.setCatalogLocked(updated); err != nil {
			return err
		}
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeSuccess,
			Code:   api.NoticeCodeIMRemoved,
			Params: map[string]string{"agent": agentID},
		})
	}
	return nil
}
