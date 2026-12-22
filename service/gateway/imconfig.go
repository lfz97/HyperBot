package gateway

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"HyperBot/service/api"
	"HyperBot/service/engine"
)

var errIMChannelNotFound = errors.New("im channel not found")

var supportedIMTypes = []api.IMTypeSpec{
	{Type: api.IMPlatformQQ, DisplayName: "QQ Bot"},
	{Type: api.IMPlatformTelegram, DisplayName: "Telegram"},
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

func formatIMChannelFields(ch IMChannelConfig) map[string]string {
	fields := map[string]string{
		api.IMFieldType:       ch.Type,
		api.IMFieldEnabled:    strconv.FormatBool(ch.Enabled),
		api.IMFieldAllowUsers: strings.Join(ch.AllowUsers, ", "),
	}
	switch ch.Type {
	case api.IMPlatformQQ:
		fields[api.IMFieldAppID] = ch.AppID
		fields[api.IMFieldAppSecret] = ch.AppSecret
	case api.IMPlatformTelegram:
		fields[api.IMFieldBotToken] = ch.BotToken
		fields[api.IMFieldProxy] = ch.Proxy
	}
	return fields
}

func parseIMEnabledField(vals map[string]string) (bool, error) {
	raw, ok := vals[api.IMFieldEnabled]
	if !ok {
		return true, nil
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("im enabled must be \"true\" or \"false\", got %q", raw)
	}
}

func parseIMChannelFieldMap(vals map[string]string) (IMChannelConfig, error) {
	imType := strings.ToLower(strings.TrimSpace(vals[api.IMFieldType]))
	enabled, err := parseIMEnabledField(vals)
	if err != nil {
		return IMChannelConfig{}, err
	}
	switch imType {
	case api.IMPlatformQQ:
		appID := strings.TrimSpace(vals[api.IMFieldAppID])
		if appID == "" {
			return IMChannelConfig{}, fmt.Errorf("im app_id is required")
		}
		if strings.ContainsAny(appID, " \t\r\n") {
			return IMChannelConfig{}, fmt.Errorf("im app_id must not contain whitespace")
		}
		appSecret := strings.TrimSpace(vals[api.IMFieldAppSecret])
		if appSecret == "" {
			return IMChannelConfig{}, fmt.Errorf("im app_secret is required")
		}
		return IMChannelConfig{
			Type:       imType,
			Enabled:    enabled,
			AppID:      appID,
			AppSecret:  appSecret,
			AllowUsers: parseIMAllowUsersInput(vals[api.IMFieldAllowUsers]),
		}, nil
	case api.IMPlatformTelegram:
		botToken := strings.TrimSpace(vals[api.IMFieldBotToken])
		if botToken == "" {
			return IMChannelConfig{}, fmt.Errorf("im bot_token is required")
		}
		if strings.ContainsAny(botToken, " \t\r\n") {
			return IMChannelConfig{}, fmt.Errorf("im bot_token must not contain whitespace")
		}
		if !isSecretEnvRef(botToken) && extractTelegramBotID(botToken) == "" {
			return IMChannelConfig{}, fmt.Errorf("im bot_token must be <bot_id>:<secret> or ${ENV_VAR}")
		}
		proxy := strings.TrimSpace(vals[api.IMFieldProxy])
		if err := validateIMProxyURL(proxy); err != nil {
			return IMChannelConfig{}, err
		}
		return IMChannelConfig{
			Type:       imType,
			Enabled:    enabled,
			BotToken:   botToken,
			Proxy:      proxy,
			AllowUsers: parseIMAllowUsersInput(vals[api.IMFieldAllowUsers]),
		}, nil
	default:
		return IMChannelConfig{}, fmt.Errorf("unsupported IM type %q", imType)
	}
}

func sanitizeChannelNameSegment(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "._-")
}

func deriveIMChannelName(ch IMChannelConfig, existing map[string]IMChannelConfig) string {
	var base string
	switch ch.Type {
	case api.IMPlatformQQ:
		if seg := sanitizeChannelNameSegment(ch.AppID); seg != "" {
			base = "qq-" + seg
		} else {
			base = "qq-bot"
		}
	case api.IMPlatformTelegram:
		if seg := sanitizeChannelNameSegment(extractTelegramBotID(ResolveSecret(ch.BotToken))); seg != "" {
			base = "tg-" + seg
		} else {
			base = "tg-bot"
		}
	default:
		if seg := sanitizeChannelNameSegment(ch.Type); seg != "" {
			base = seg + "-bot"
		} else {
			base = "im-bot"
		}
	}
	if len(base) > 56 {
		base = strings.TrimRight(base[:56], "._-")
	}
	if _, exists := existing[base]; !exists {
		return base
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d", base, i)
		if _, exists := existing[candidate]; !exists {
			return candidate
		}
	}
}

// IMChannelFields 返回指定命名 IM 渠道的可编辑表单字段；渠道不存在时返回 (nil, false)。
func (s *ConfigStore) IMChannelFields(name string) (map[string]string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, false
	}
	cfg := s.snapshotOrLoadRaw()
	if cfg == nil {
		return nil, false
	}
	ch, ok := cfg.Channels[name]
	if !ok {
		return nil, false
	}
	return formatIMChannelFields(ch), true
}

// SaveIMChannel 校验并原子保存（新增或编辑）命名 IM 渠道配置，供 Gateway 与 init 命令共用。
func (s *ConfigStore) SaveIMChannel(agentID, name string, vals map[string]string, isNew bool) (*GatewayConfig, string, string, error) {
	return s.saveIMChannel(agentID, name, vals, isNew)
}

func (s *ConfigStore) saveIMChannel(agentID, name string, vals map[string]string, isNew bool) (*GatewayConfig, string, string, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, "", "", fmt.Errorf("gateway config path is not configured")
	}
	agentID = strings.TrimSpace(agentID)
	name = strings.TrimSpace(name)
	next, err := parseIMChannelFieldMap(vals)
	if err != nil {
		return nil, "", "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadGatewayFileLocked(true)
	if err != nil {
		return nil, "", "", err
	}
	agents, warnings := scanAgentsDir(s.configDir(), cfg.Models)
	if cfg.Channels == nil {
		cfg.Channels = make(map[string]IMChannelConfig)
	}

	if isNew {
		if agentID != "" {
			if _, ok := agents[agentID]; !ok {
				return nil, "", "", fmt.Errorf("agent %q not found", agentID)
			}
		}
		if name == "" {
			name = deriveIMChannelName(next, cfg.Channels)
		} else {
			if err := ValidateIMChannelName(name); err != nil {
				return nil, "", "", err
			}
			if _, exists := cfg.Channels[name]; exists {
				return nil, "", "", fmt.Errorf("IM channel %q already exists", name)
			}
		}
	} else {
		if name == "" {
			return nil, "", "", fmt.Errorf("channel name is required")
		}
		if _, exists := cfg.Channels[name]; !exists {
			return nil, "", "", fmt.Errorf("%w: %q", errIMChannelNotFound, name)
		}
	}

	if rid := next.RuntimeID(); rid != "" {
		for otherName, other := range cfg.Channels {
			if otherName == name {
				continue
			}
			if other.RuntimeID() == rid {
				if next.Type == api.IMPlatformQQ {
					return nil, "", "", fmt.Errorf("app_id %q is already used by channel %q", next.AppID, otherName)
				}
				return nil, "", "", fmt.Errorf("channel identity %q is already used by channel %q", rid, otherName)
			}
		}
	}

	cfg.Channels[name] = next
	if isNew && agentID != "" {
		if cfg.IMBindings == nil {
			cfg.IMBindings = make(map[string]string)
		}
		cfg.IMBindings[agentID] = name
	}

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, "", "", err
	}
	cfg.Agents = agents

	persisted, err := s.persistLocked(cfg, warnings)
	if err != nil {
		return nil, "", "", err
	}
	return persisted, name, next.Type, nil
}

func (s *ConfigStore) bindIMChannel(agentID, name string) (*GatewayConfig, string, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, "", fmt.Errorf("gateway config path is not configured")
	}
	agentID = strings.TrimSpace(agentID)
	name = strings.TrimSpace(name)
	if !agentIDPattern.MatchString(agentID) {
		return nil, "", fmt.Errorf("invalid agent id %q (must match %s)", agentID, agentIDPattern.String())
	}
	if name == "" {
		return nil, "", fmt.Errorf("channel name is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadGatewayFileLocked(true)
	if err != nil {
		return nil, "", err
	}
	agents, warnings := scanAgentsDir(s.configDir(), cfg.Models)
	if _, ok := agents[agentID]; !ok {
		return nil, "", fmt.Errorf("agent %q not found", agentID)
	}
	ch, ok := cfg.Channels[name]
	if !ok {
		return nil, "", fmt.Errorf("%w: %q", errIMChannelNotFound, name)
	}

	for otherAgent, boundName := range cfg.IMBindings {
		if otherAgent != agentID && boundName == name {
			return nil, "", fmt.Errorf("channel %q is already bound to agent %q", name, otherAgent)
		}
	}
	if cfg.IMBindings[agentID] == name {
		cfg.Agents = agents
		return cfg.Clone(), ch.Type, nil
	}

	if cfg.IMBindings == nil {
		cfg.IMBindings = make(map[string]string)
	}
	cfg.IMBindings[agentID] = name

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, "", err
	}
	cfg.Agents = agents

	persisted, err := s.persistLocked(cfg, warnings)
	if err != nil {
		return nil, "", err
	}
	return persisted, ch.Type, nil
}

func (s *ConfigStore) unbindIMChannel(agentID string) (*GatewayConfig, bool, error) {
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
	if _, ok := cfg.IMBindings[agentID]; !ok {
		return s.current.Clone(), false, nil
	}
	delete(cfg.IMBindings, agentID)
	if len(cfg.IMBindings) == 0 {
		cfg.IMBindings = nil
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

func (s *ConfigStore) deleteIMChannel(name string) (*GatewayConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("gateway config path is not configured")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("channel name is required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadGatewayFileLocked(true)
	if err != nil {
		return nil, err
	}
	if _, ok := cfg.Channels[name]; !ok {
		return nil, fmt.Errorf("%w: %q", errIMChannelNotFound, name)
	}
	for _, agentID := range slices.Sorted(maps.Keys(cfg.IMBindings)) {
		if cfg.IMBindings[agentID] == name {
			return nil, fmt.Errorf("channel %q is bound to agent %q; unbind it first", name, agentID)
		}
	}

	delete(cfg.Channels, name)
	if len(cfg.Channels) == 0 {
		cfg.Channels = nil
	}

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	agents, warnings := scanAgentsDir(s.configDir(), cfg.Models)
	cfg.Agents = agents

	persisted, err := s.persistLocked(cfg, warnings)
	if err != nil {
		return nil, err
	}
	return persisted, nil
}

// IMTypes 返回当前支持的 IM 渠道类型元数据列表。
func (g *Gateway) IMTypes() []api.IMTypeSpec {
	return slices.Clone(supportedIMTypes)
}

// IMChannels 返回 gateway.json 中全部命名 IM 渠道的脱敏摘要，并标注占用方及是否绑定到指定 Agent。
func (g *Gateway) IMChannels(agentID string) []api.IMChannelSummary {
	agentID = strings.TrimSpace(agentID)
	g.mu.Lock()
	cfg := g.catalog
	g.mu.Unlock()
	if cfg == nil && g.store != nil {
		cfg = g.store.Snapshot()
	}
	if cfg == nil || len(cfg.Channels) == 0 {
		return nil
	}

	owner := make(map[string]string, len(cfg.IMBindings))
	for aID, chName := range cfg.IMBindings {
		owner[strings.TrimSpace(chName)] = strings.TrimSpace(aID)
	}

	names := slices.Sorted(maps.Keys(cfg.Channels))
	out := make([]api.IMChannelSummary, 0, len(names))
	for _, name := range names {
		ch := cfg.Channels[name]
		allowCount, allowAll := countAllowUsers(ch.AllowUsers)
		boundAgent := owner[name]
		summary := api.IMChannelSummary{
			Name:            name,
			Type:            ch.Type,
			Enabled:         ch.Enabled,
			Account:         ch.DisplayAccount(),
			AllowUsersCount: allowCount,
			AllowAll:        allowAll,
			BoundAgent:      boundAgent,
			Current:         agentID != "" && boundAgent == agentID,
		}
		out = append(out, summary)
	}
	return out
}

func countAllowUsers(list []string) (int, bool) {
	seen := make(map[string]struct{}, len(list))
	allowAll := false
	for _, u := range list {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if u == "*" {
			allowAll = true
			continue
		}
		seen[u] = struct{}{}
	}
	return len(seen), allowAll
}

// IMChannelFields 返回指定命名 IM 渠道的可编辑表单字段（供 /im 编辑浮层预填）。
func (g *Gateway) IMChannelFields(name string) (map[string]string, bool) {
	if g.store == nil {
		return nil, false
	}
	return g.store.IMChannelFields(name)
}

// BindIMChannel 将指定 Agent 绑定（或切换）到已有命名 IM 渠道，保证 1-to-1 独占关系。
func (g *Gateway) BindIMChannel(agentID, name string) error {
	agentID = strings.TrimSpace(agentID)
	name = strings.TrimSpace(name)
	if err := g.requireReady("im bind", true); err != nil {
		return err
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	updated, _, err := g.store.bindIMChannel(agentID, name)
	if err != nil {
		if errors.Is(err, errIMChannelNotFound) {
			g.setGlobalNotice(engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   api.NoticeCodeIMUnknown,
				Params: map[string]string{"name": name},
			})
		} else {
			g.setGlobalNotice(engine.Notice{
				Kind:   engine.NoticeWarning,
				Code:   api.NoticeCodeIMSaveFailed,
				Params: map[string]string{"err": err.Error()},
			})
		}
		return err
	}
	if err := g.setCatalogLocked(updated); err != nil {
		return err
	}
	g.setGlobalNotice(engine.Notice{
		Kind:   engine.NoticeSuccess,
		Code:   api.NoticeCodeIMBound,
		Params: map[string]string{"agent": agentID, "name": name},
	})
	return nil
}

// UnbindIMChannel 解除指定 Agent 的 IM 渠道绑定（幂等，保留渠道池配置）。
func (g *Gateway) UnbindIMChannel(agentID string) error {
	agentID = strings.TrimSpace(agentID)
	if err := g.requireReady("im unbind", true); err != nil {
		return err
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	updated, removed, err := g.store.unbindIMChannel(agentID)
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
			Code:   api.NoticeCodeIMUnbound,
			Params: map[string]string{"agent": agentID},
		})
	}
	return nil
}

// SaveIMChannel 在 gateway.json 渠道池中新增（isNew=true 时支持空名自动生成并自动绑定到 agentID）或编辑命名 IM 渠道。
func (g *Gateway) SaveIMChannel(agentID, name string, vals map[string]string, isNew bool) error {
	if err := g.requireReady("im save", false); err != nil {
		return err
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	updated, savedName, savedType, err := g.store.saveIMChannel(agentID, name, vals, isNew)
	if err != nil {
		return err
	}
	if err := g.setCatalogLocked(updated); err != nil {
		return err
	}
	code := api.NoticeCodeIMUpdated
	if isNew {
		code = api.NoticeCodeIMAdded
	}
	g.setGlobalNotice(engine.Notice{
		Kind: engine.NoticeSuccess,
		Code: code,
		Params: map[string]string{
			"name":  savedName,
			"type":  savedType,
			"agent": strings.TrimSpace(agentID),
		},
	})
	return nil
}

// DeleteIMChannel 从 gateway.json 渠道池中删除未被任何 Agent 绑定的 IM 渠道。
func (g *Gateway) DeleteIMChannel(name string) error {
	name = strings.TrimSpace(name)
	if err := g.requireReady("im delete", true); err != nil {
		return err
	}

	g.reloadMu.Lock()
	defer g.reloadMu.Unlock()

	updated, err := g.store.deleteIMChannel(name)
	if err != nil {
		g.setGlobalNotice(engine.Notice{
			Kind:   engine.NoticeWarning,
			Code:   api.NoticeCodeIMSaveFailed,
			Params: map[string]string{"err": err.Error()},
		})
		return err
	}
	if err := g.setCatalogLocked(updated); err != nil {
		return err
	}
	g.setGlobalNotice(engine.Notice{
		Kind:   engine.NoticeSuccess,
		Code:   api.NoticeCodeIMDeleted,
		Params: map[string]string{"name": name},
	})
	return nil
}
