package adapter

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"HyperBot/service/api"
)

var errIMChannelNotFound = errors.New("im channel not found")

// IMTypes 返回当前已注册的 IM 渠道类型及声明式表单元数据列表。
func (s *ConfigStore) IMTypes() []api.IMTypeSpec {
	drivers := RegisteredIMPlatforms()
	out := make([]api.IMTypeSpec, 0, len(drivers))
	for _, d := range drivers {
		out = append(out, d.TypeSpec())
	}
	return out
}

// IMChannels 返回 adapters.json 中全部命名 IM 渠道的脱敏摘要，并标注占用方及是否绑定到指定 Agent。
func (s *ConfigStore) IMChannels(agentID string) []api.IMChannelSummary {
	agentID = strings.TrimSpace(agentID)
	cfg := s.Snapshot()
	if cfg == nil || cfg.IM == nil || len(cfg.IM.Channels) == 0 {
		return nil
	}

	owner := make(map[string]string, len(cfg.IM.Bindings))
	for aID, chName := range cfg.IM.Bindings {
		owner[strings.TrimSpace(chName)] = strings.TrimSpace(aID)
	}

	names := slices.Sorted(maps.Keys(cfg.IM.Channels))
	out := make([]api.IMChannelSummary, 0, len(names))
	for _, name := range names {
		ch := cfg.IM.Channels[name]
		allowCount, allowAll := countAllowUsers(ch.AllowUsers)
		boundAgent := owner[name]
		out = append(out, api.IMChannelSummary{
			Name:            name,
			Type:            ch.Type,
			Enabled:         ch.Enabled,
			Account:         ch.DisplayAccount(),
			AllowUsersCount: allowCount,
			AllowAll:        allowAll,
			BoundAgent:      boundAgent,
			Current:         agentID != "" && boundAgent == agentID,
		})
	}
	return out
}

// IMChannelFields 返回指定命名 IM 渠道的可编辑表单字段；渠道不存在时返回 (nil, false)。
func (s *ConfigStore) IMChannelFields(name string) (map[string]string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, false
	}
	cfg := s.Snapshot()
	if cfg == nil || cfg.IM == nil {
		return nil, false
	}
	ch, ok := cfg.IM.Channels[name]
	if !ok {
		return nil, false
	}
	return formatIMChannelFields(ch), true
}

// SaveIMChannel 在 adapters.json 渠道池中新增（isNew=true 时支持空名自动生成并自动绑定到 agentID）或编辑命名 IM 渠道。
func (s *ConfigStore) SaveIMChannel(agentID, name string, fields map[string]string, isNew bool) error {
	_, savedName, savedType, err := s.SaveIMChannelDetail(agentID, name, fields, isNew)
	if err != nil {
		return err
	}
	code := api.NoticeCodeIMUpdated
	if isNew {
		code = api.NoticeCodeIMAdded
	}
	s.emitNotice(api.NoticeSuccess, code, map[string]string{
		"name":                 savedName,
		"type":                 savedType,
		api.NoticeParamAgentID: strings.TrimSpace(agentID),
	})
	return nil
}

// SaveIMChannelDetail 校验并原子保存命名 IM 渠道配置，返回持久化后的配置快照、最终渠道名与平台类型。
func (s *ConfigStore) SaveIMChannelDetail(agentID, name string, fields map[string]string, isNew bool) (*AdapterConfig, string, string, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, "", "", fmt.Errorf("adapter config path is not configured")
	}
	agentID = strings.TrimSpace(agentID)
	name = strings.TrimSpace(name)
	next, err := parseIMChannelFieldMap(fields)
	if err != nil {
		return nil, "", "", err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadFileLocked(true)
	if err != nil {
		return nil, "", "", err
	}
	if cfg.IM == nil {
		cfg.IM = &IMConfig{}
	}
	if cfg.IM.Channels == nil {
		cfg.IM.Channels = make(map[string]IMChannelConfig)
	}

	if isNew {
		if agentID != "" {
			if err := s.checkAgentExists(agentID); err != nil {
				return nil, "", "", err
			}
		}
		if name == "" {
			name = deriveIMChannelName(next, cfg.IM.Channels)
		} else {
			if err := ValidateIMChannelName(name); err != nil {
				return nil, "", "", err
			}
			if _, exists := cfg.IM.Channels[name]; exists {
				return nil, "", "", fmt.Errorf("IM channel %q already exists", name)
			}
		}
	} else {
		if name == "" {
			return nil, "", "", fmt.Errorf("channel name is required")
		}
		if _, exists := cfg.IM.Channels[name]; !exists {
			return nil, "", "", fmt.Errorf("%w: %q", errIMChannelNotFound, name)
		}
	}

	if rid := next.RuntimeID(); rid != "" {
		for otherName, other := range cfg.IM.Channels {
			if otherName == name {
				continue
			}
			if other.RuntimeID() == rid {
				if driver, ok := LookupIMPlatform(next.Type); ok && driver.DuplicateError != nil {
					return nil, "", "", errors.New(driver.DuplicateError(next.Options, otherName))
				}
				return nil, "", "", fmt.Errorf("channel identity %q is already used by channel %q", rid, otherName)
			}
		}
	}

	cfg.IM.Channels[name] = next
	if isNew && agentID != "" {
		if cfg.IM.Bindings == nil {
			cfg.IM.Bindings = make(map[string]string)
		}
		cfg.IM.Bindings[agentID] = name
	}

	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return nil, "", "", err
	}

	persisted, err := s.persistLocked(cfg)
	if err != nil {
		return nil, "", "", err
	}
	return persisted, name, next.Type, nil
}

// BindIMChannel 将指定 Agent 绑定（或切换）到已有命名 IM 渠道，保证 1-to-1 独占关系。
func (s *ConfigStore) BindIMChannel(agentID, name string) error {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return fmt.Errorf("adapter config path is not configured")
	}
	agentID = strings.TrimSpace(agentID)
	name = strings.TrimSpace(name)

	err := func() error {
		if err := s.checkAgentExists(agentID); err != nil {
			return err
		}
		if name == "" {
			return fmt.Errorf("channel name is required")
		}

		s.mu.Lock()
		defer s.mu.Unlock()

		cfg, err := s.loadFileLocked(true)
		if err != nil {
			return err
		}
		if cfg.IM == nil {
			return fmt.Errorf("%w: %q", errIMChannelNotFound, name)
		}
		if _, ok := cfg.IM.Channels[name]; !ok {
			return fmt.Errorf("%w: %q", errIMChannelNotFound, name)
		}
		for otherAgent, boundName := range cfg.IM.Bindings {
			if otherAgent != agentID && boundName == name {
				return fmt.Errorf("channel %q is already bound to agent %q", name, otherAgent)
			}
		}
		if cfg.IM.Bindings[agentID] == name {
			return nil
		}
		if cfg.IM.Bindings == nil {
			cfg.IM.Bindings = make(map[string]string)
		}
		cfg.IM.Bindings[agentID] = name

		cfg.Normalize()
		if err := cfg.Validate(); err != nil {
			return err
		}
		_, err = s.persistLocked(cfg)
		return err
	}()
	if err != nil {
		if errors.Is(err, errIMChannelNotFound) {
			s.emitNotice(api.NoticeWarning, api.NoticeCodeIMUnknown, map[string]string{"name": name})
		} else {
			s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		}
		return err
	}
	s.emitNotice(api.NoticeSuccess, api.NoticeCodeIMBound, map[string]string{api.NoticeParamAgentID: agentID, "name": name})
	return nil
}

// UnbindIMChannel 解除指定 Agent 的 IM 渠道绑定（幂等，保留渠道池配置）。
func (s *ConfigStore) UnbindIMChannel(agentID string) error {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return fmt.Errorf("adapter config path is not configured")
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		err := fmt.Errorf("agent id is required")
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		return err
	}

	removed, err := func() (bool, error) {
		s.mu.Lock()
		defer s.mu.Unlock()

		cfg, err := s.loadFileLocked(true)
		if err != nil {
			return false, err
		}
		if cfg.IM == nil {
			return false, nil
		}
		if _, ok := cfg.IM.Bindings[agentID]; !ok {
			return false, nil
		}
		delete(cfg.IM.Bindings, agentID)
		cfg.Normalize()
		if err := cfg.Validate(); err != nil {
			return false, err
		}
		_, err = s.persistLocked(cfg)
		return err == nil, err
	}()
	if err != nil {
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		return err
	}
	if removed {
		s.emitNotice(api.NoticeSuccess, api.NoticeCodeIMUnbound, map[string]string{api.NoticeParamAgentID: agentID})
	}
	return nil
}

// DeleteIMChannel 从 adapters.json 渠道池中删除未被任何 Agent 绑定且未被 im.routes 引用的 IM 渠道。
func (s *ConfigStore) DeleteIMChannel(name string) error {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return fmt.Errorf("adapter config path is not configured")
	}
	name = strings.TrimSpace(name)

	err := func() error {
		if name == "" {
			return fmt.Errorf("channel name is required")
		}

		s.mu.Lock()
		defer s.mu.Unlock()

		cfg, err := s.loadFileLocked(true)
		if err != nil {
			return err
		}
		if cfg.IM == nil {
			return fmt.Errorf("%w: %q", errIMChannelNotFound, name)
		}
		if _, ok := cfg.IM.Channels[name]; !ok {
			return fmt.Errorf("%w: %q", errIMChannelNotFound, name)
		}
		for _, agentID := range slices.Sorted(maps.Keys(cfg.IM.Bindings)) {
			if cfg.IM.Bindings[agentID] == name {
				return fmt.Errorf("channel %q is bound to agent %q; unbind it first", name, agentID)
			}
		}
		for _, route := range cfg.IM.Routes {
			if strings.TrimSpace(route.Channel) == name {
				return fmt.Errorf("channel %q is referenced by im.routes; remove the route first", name)
			}
		}

		delete(cfg.IM.Channels, name)
		cfg.Normalize()
		if err := cfg.Validate(); err != nil {
			return err
		}
		_, err = s.persistLocked(cfg)
		return err
	}()
	if err != nil {
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		return err
	}
	s.emitNotice(api.NoticeSuccess, api.NoticeCodeIMDeleted, map[string]string{"name": name})
	return nil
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
	if driver, ok := LookupIMPlatform(ch.Type); ok {
		for _, f := range driver.PlatformFields {
			fields[f.Key] = ch.Option(f.Key)
		}
	}
	for k, v := range ch.Options {
		if _, exists := fields[k]; !exists && !isReservedIMChannelKey(k) {
			fields[k] = v
		}
	}
	return fields
}

func parseIMEnabledField(fields map[string]string) (bool, error) {
	raw, ok := fields[api.IMFieldEnabled]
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

func parseIMChannelFieldMap(fields map[string]string) (IMChannelConfig, error) {
	imType := strings.ToLower(strings.TrimSpace(fields[api.IMFieldType]))
	enabled, err := parseIMEnabledField(fields)
	if err != nil {
		return IMChannelConfig{}, err
	}
	driver, ok := LookupIMPlatform(imType)
	if !ok {
		return IMChannelConfig{}, fmt.Errorf("unsupported IM type %q", imType)
	}

	var opts map[string]string
	for _, f := range driver.PlatformFields {
		v := strings.TrimSpace(fields[f.Key])
		if v == "" {
			continue
		}
		if opts == nil {
			opts = make(map[string]string)
		}
		opts[f.Key] = v
	}
	if driver.NormalizeOptions != nil && opts != nil {
		driver.NormalizeOptions(opts)
	}
	if driver.ValidateOptions != nil {
		// 表单保存阶段始终按严格必填规则校验，即便用户将 enabled 设为 false。
		if err := driver.ValidateOptions(opts, true); err != nil {
			return IMChannelConfig{}, fmt.Errorf("im %w", err)
		}
	}
	return IMChannelConfig{
		Type:       driver.Type,
		Enabled:    enabled,
		AllowUsers: parseIMAllowUsersInput(fields[api.IMFieldAllowUsers]),
		Options:    opts,
	}, nil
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
	if driver, ok := LookupIMPlatform(ch.Type); ok {
		prefix := sanitizeChannelNameSegment(driver.NamePrefix)
		if prefix == "" {
			prefix = sanitizeChannelNameSegment(driver.Type)
		}
		if prefix == "" {
			prefix = "im"
		}
		var acc string
		if driver.RuntimeAccount != nil {
			acc = sanitizeChannelNameSegment(driver.RuntimeAccount(ch.Options))
		}
		if acc != "" {
			base = prefix + "-" + acc
		} else {
			base = prefix + "-bot"
		}
	} else {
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
