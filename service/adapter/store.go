package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"HyperBot/service/api"
)

var errIMChannelNotFound = errors.New("im channel not found")

var supportedIMTypes = []api.IMTypeSpec{
	{Type: api.IMPlatformQQ, DisplayName: "QQ Bot"},
	{Type: api.IMPlatformTelegram, DisplayName: "Telegram"},
}

// StoreOptions 描述构建适配器配置存储所需的路径与运行期回调。
type StoreOptions struct {
	ConfigPath string
	// HasAgent 校验目标 Agent 是否存在（可选；未设置时仅校验 agentID 语法格式）。
	HasAgent func(agentID string) bool
	// OnNotice 在运行期 CRUD 完成后向宿主广播全局通知（可选）。
	OnNotice func(api.Notice)
}

// ConfigStore 负责 <HYPERBOT_HOME>/adapters.json 的并发安全加载、校验与 0600 原子写盘，
// 并直接实现 api.IMConfigClient 供 Daemon HTTP/SSE 控制面与 init 向导复用。
type ConfigStore struct {
	opts StoreOptions

	mu      sync.Mutex
	current *AdapterConfig
}

var _ api.IMConfigClient = (*ConfigStore)(nil)

// NewConfigStore 构造基于 adapters.json 的适配器配置存储。
func NewConfigStore(opts StoreOptions) *ConfigStore {
	return &ConfigStore{opts: opts}
}

// ConfigPath 返回当前存储绑定的 adapters.json 路径。
func (s *ConfigStore) ConfigPath() string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(s.opts.ConfigPath)
}

// Load 加载并校验 adapters.json；文件不存在时缓存空配置且不触盘，配置损坏时直接返回错误。
func (s *ConfigStore) Load() (*AdapterConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, fmt.Errorf("adapter config path is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	cfg, err := s.loadFileLocked(true)
	if err != nil {
		return nil, err
	}
	s.current = cfg
	return cfg.Clone(), nil
}

// Snapshot 返回当前内存缓存的适配器配置副本（尚未加载时尝试从磁盘只读加载）。
func (s *ConfigStore) Snapshot() *AdapterConfig {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	cfg := s.current
	path := strings.TrimSpace(s.opts.ConfigPath)
	s.mu.Unlock()
	if cfg != nil {
		return cfg.Clone()
	}
	if path != "" {
		if loaded, err := LoadConfigRaw(path); err == nil {
			return loaded.Clone()
		}
	}
	return &AdapterConfig{}
}

// EnsureHTTPConfig 加载 adapters.json，若缺失或 http.addr/http.token 为空则补齐默认地址与随机令牌并 0600 原子写盘，
// 完整保留已有的 im 等其他适配器段。
func (s *ConfigStore) EnsureHTTPConfig() (HTTPConfig, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return HTTPConfig{}, fmt.Errorf("adapter config path is not configured")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	_, statErr := os.Stat(s.opts.ConfigPath)
	fileMissing := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !fileMissing {
		return HTTPConfig{}, fmt.Errorf("stat adapter config: %w", statErr)
	}

	var cfg *AdapterConfig
	if fileMissing {
		cfg = &AdapterConfig{}
	} else {
		loaded, err := LoadConfigRaw(s.opts.ConfigPath)
		if err != nil {
			return HTTPConfig{}, err
		}
		if err := loaded.Validate(); err != nil {
			return HTTPConfig{}, fmt.Errorf("invalid adapter config: %w", err)
		}
		cfg = loaded
	}

	dirty := fileMissing
	if cfg.HTTP.Addr == "" {
		cfg.HTTP.Addr = DefaultHTTPAddr
		dirty = true
	}
	if cfg.HTTP.Token == "" {
		tok, err := GenerateToken()
		if err != nil {
			return HTTPConfig{}, err
		}
		cfg.HTTP.Token = tok
		dirty = true
	}

	if dirty {
		persisted, err := s.persistLocked(cfg)
		if err != nil {
			return HTTPConfig{}, err
		}
		return persisted.HTTP, nil
	}
	s.current = cfg
	return cfg.HTTP, nil
}

func (s *ConfigStore) emitNotice(kind, code string, params map[string]string) {
	if s == nil || s.opts.OnNotice == nil {
		return
	}
	s.opts.OnNotice(api.Notice{
		Kind:   kind,
		Code:   code,
		Params: params,
		SetAt:  time.Now(),
	})
}

func (s *ConfigStore) checkAgentExists(agentID string) error {
	if !agentIDPattern.MatchString(agentID) {
		return fmt.Errorf("invalid agent id %q (must match %s)", agentID, agentIDPattern.String())
	}
	if s.opts.HasAgent != nil && !s.opts.HasAgent(agentID) {
		return fmt.Errorf("agent %q not found", agentID)
	}
	return nil
}

// IMTypes 返回当前支持的 IM 渠道类型元数据列表。
func (s *ConfigStore) IMTypes() []api.IMTypeSpec {
	return slices.Clone(supportedIMTypes)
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
func (s *ConfigStore) SaveIMChannel(agentID, name string, vals map[string]string, isNew bool) error {
	_, savedName, savedType, err := s.SaveIMChannelDetail(agentID, name, vals, isNew)
	if err != nil {
		return err
	}
	code := api.NoticeCodeIMUpdated
	if isNew {
		code = api.NoticeCodeIMAdded
	}
	s.emitNotice(api.NoticeSuccess, code, map[string]string{
		"name":  savedName,
		"type":  savedType,
		"agent": strings.TrimSpace(agentID),
	})
	return nil
}

// SaveIMChannelDetail 校验并原子保存命名 IM 渠道配置，返回持久化后的配置快照、最终渠道名与平台类型。
func (s *ConfigStore) SaveIMChannelDetail(agentID, name string, vals map[string]string, isNew bool) (*AdapterConfig, string, string, error) {
	if s == nil || strings.TrimSpace(s.opts.ConfigPath) == "" {
		return nil, "", "", fmt.Errorf("adapter config path is not configured")
	}
	agentID = strings.TrimSpace(agentID)
	name = strings.TrimSpace(name)
	next, err := parseIMChannelFieldMap(vals)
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
				if next.Type == api.IMPlatformQQ {
					return nil, "", "", fmt.Errorf("app_id %q is already used by channel %q", next.AppID, otherName)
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
	s.emitNotice(api.NoticeSuccess, api.NoticeCodeIMBound, map[string]string{"agent": agentID, "name": name})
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
		s.emitNotice(api.NoticeSuccess, api.NoticeCodeIMUnbound, map[string]string{"agent": agentID})
	}
	return nil
}

// DeleteIMChannel 从 adapters.json 渠道池中删除未被任何 Agent 绑定的 IM 渠道。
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

func (s *ConfigStore) loadFileLocked(validate bool) (*AdapterConfig, error) {
	if _, err := os.Stat(s.opts.ConfigPath); err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat adapter config: %w", err)
		}
		return &AdapterConfig{}, nil
	}
	cfg, err := LoadConfigRaw(s.opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	if validate {
		if err := cfg.Validate(); err != nil {
			return nil, fmt.Errorf("invalid adapter config: %w", err)
		}
	}
	return cfg, nil
}

func (s *ConfigStore) persistLocked(cfg *AdapterConfig) (*AdapterConfig, error) {
	cfg.Normalize()
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal adapter config: %w", err)
	}
	data = append(data, '\n')

	if err := writeFileAtomic0600(s.opts.ConfigPath, data); err != nil {
		return nil, err
	}
	s.current = cfg
	return cfg.Clone(), nil
}

func writeFileAtomic0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create adapter config directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".adapters-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp adapter config file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp adapter config file: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp adapter config file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp adapter config file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace adapter config file: %w", err)
	}
	cleanup = false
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
