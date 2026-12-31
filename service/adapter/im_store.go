package adapter

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"HyperBot/service/api"
	"HyperBot/service/logx"
	"HyperBot/service/sqlitex"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var errIMChannelNotFound = errors.New("im channel not found")

// IMSessionRecord 描述 IM 会话窗口与当前活跃 SessionKey 的轻量连接跟踪记录（不含被动回复消息 ID）。
type IMSessionRecord struct {
	ChannelID string
	ChatType  string
	PeerID    string
	AgentID   string
	UserID    string
	SessionID string
	UpdatedAt time.Time
}

// IMSessionStore 定义 IM 运行时连接跟踪表（sessions）的持久化读写契约。
type IMSessionStore interface {
	ListIMSessions() ([]IMSessionRecord, error)
	UpsertIMSession(rec IMSessionRecord) error
}

// IMStoreOptions 描述打开 adapters/im/im.db 所需的路径与运行期回调。
type IMStoreOptions struct {
	DBPath string
	// HasAgent 校验目标 Agent 是否存在（可选；未设置时仅校验 agentID 语法格式）。
	HasAgent func(agentID string) bool
	// OnNotice 在运行期 CRUD 完成后向宿主广播全局通知（可选）。
	OnNotice func(api.Notice)
}

// IMStore 封装 adapters/im/im.db（channels、routes、sessions 三张表），
// 同时实现 api.IMConfigClient 与 IMSessionStore。
type IMStore struct {
	dbPath   string
	hasAgent func(string) bool
	onNotice func(api.Notice)

	mu                  sync.Mutex
	db                  *gorm.DB
	onAllowUsersChanged func(runtimeID string, allowUsers []string)
}

var (
	_ api.IMConfigClient = (*IMStore)(nil)
	_ IMSessionStore     = (*IMStore)(nil)
)

// OpenIMStore 打开或创建 adapters/im/im.db 并自动迁移 channels、routes 与 sessions 表。
func OpenIMStore(opts IMStoreOptions) (*IMStore, error) {
	dbPath := strings.TrimSpace(opts.DBPath)
	db, err := openIMDB(dbPath)
	if err != nil {
		return nil, err
	}
	return &IMStore{
		dbPath:   dbPath,
		hasAgent: opts.HasAgent,
		onNotice: opts.OnNotice,
		db:       db,
	}, nil
}

// DBPath 返回当前存储绑定的 im.db 路径。
func (s *IMStore) DBPath() string {
	if s == nil {
		return ""
	}
	return s.dbPath
}

// Close 安全关闭底层 SQLite 连接池（可安全重复调用）。
func (s *IMStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	db := s.db
	s.db = nil
	s.onAllowUsersChanged = nil
	s.mu.Unlock()
	return sqlitex.Close(db)
}

// SetOnAllowUsersChanged 注册渠道 allow_users 变更后的运行期热更新回调（在事务提交且释放锁后触发）。
func (s *IMStore) SetOnAllowUsersChanged(fn func(runtimeID string, allowUsers []string)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onAllowUsersChanged = fn
	s.mu.Unlock()
}

func (s *IMStore) getDB() (*gorm.DB, error) {
	if s == nil {
		return nil, fmt.Errorf("im store is not initialized")
	}
	s.mu.Lock()
	db := s.db
	s.mu.Unlock()
	if db == nil {
		return nil, fmt.Errorf("im store is closed")
	}
	return db, nil
}

func (s *IMStore) notifyAllowUsersChanged(runtimeID string, allowUsers []string) {
	if s == nil || runtimeID == "" {
		return
	}
	s.mu.Lock()
	fn := s.onAllowUsersChanged
	s.mu.Unlock()
	if fn != nil {
		fn(runtimeID, slices.Clone(allowUsers))
	}
}

func (s *IMStore) emitNotice(kind, code string, params map[string]string) {
	if s == nil || s.onNotice == nil {
		return
	}
	s.onNotice(api.Notice{
		Kind:   kind,
		Code:   code,
		Params: params,
		SetAt:  time.Now(),
	})
}

func (s *IMStore) checkAgentExists(agentID string) error {
	if err := api.ValidateAgentID(agentID); err != nil {
		return err
	}
	if s.hasAgent != nil && !s.hasAgent(agentID) {
		return fmt.Errorf("agent %q not found", agentID)
	}
	return nil
}

// SnapshotE 在只读事务中读取全部渠道与统一路由规则，DB 或 JSON 解码失败时显式返回错误。
func (s *IMStore) SnapshotE() (*IMConfig, error) {
	db, err := s.getDB()
	if err != nil {
		return nil, err
	}
	cfg := &IMConfig{}
	err = db.Transaction(func(tx *gorm.DB) error {
		var chRows []imChannelRow
		if err := tx.Order("name ASC").Find(&chRows).Error; err != nil {
			return err
		}
		if len(chRows) > 0 {
			cfg.Channels = make(map[string]IMChannelConfig, len(chRows))
			for _, row := range chRows {
				ch, err := decodeIMChannelRow(row)
				if err != nil {
					return err
				}
				cfg.Channels[row.Name] = ch
			}
		}
		var routeRows []imRouteRow
		if err := tx.Order("channel_name ASC, chat_type ASC, peer_id ASC").Find(&routeRows).Error; err != nil {
			return err
		}
		if len(routeRows) > 0 {
			cfg.Routes = make([]IMRouteConfig, 0, len(routeRows))
			for _, r := range routeRows {
				cfg.Routes = append(cfg.Routes, IMRouteConfig{
					Channel:  r.ChannelName,
					ChatType: r.ChatType,
					PeerID:   r.PeerID,
					AgentID:  r.AgentID,
				})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	cfg.Normalize()
	return cfg, nil
}

// Snapshot 在只读事务中读取全部渠道与统一路由规则，返回归一化且排序稳定的 IMConfig 副本；失败时记录告警并返回空配置。
func (s *IMStore) Snapshot() *IMConfig {
	cfg, err := s.SnapshotE()
	if err != nil {
		logx.Adapter().Warnf("im store snapshot failed: %v", err)
		return &IMConfig{}
	}
	return cfg
}

// IMTypes 返回当前已注册的 IM 渠道类型及声明式表单元数据列表。
func (s *IMStore) IMTypes() []api.IMTypeSpec {
	drivers := RegisteredIMPlatforms()
	out := make([]api.IMTypeSpec, 0, len(drivers))
	for _, d := range drivers {
		out = append(out, d.TypeSpec())
	}
	return out
}

// IMChannels 返回 im.db 中全部命名 IM 渠道的脱敏摘要，并标注默认归属方及细粒度路由数量。
func (s *IMStore) IMChannels(agentID string) []api.IMChannelSummary {
	agentID = strings.TrimSpace(agentID)
	cfg := s.Snapshot()
	if cfg == nil || len(cfg.Channels) == 0 {
		return nil
	}

	defaultOwner := make(map[string]string)
	routeCount := make(map[string]int)
	for _, r := range cfg.Routes {
		if r.ChatType == "" && r.PeerID == "" {
			defaultOwner[r.Channel] = r.AgentID
		} else if r.ChatType != "" {
			routeCount[r.Channel]++
		}
	}

	names := make([]string, 0, len(cfg.Channels))
	for name := range cfg.Channels {
		names = append(names, name)
	}
	slices.Sort(names)

	out := make([]api.IMChannelSummary, 0, len(names))
	for _, name := range names {
		ch := cfg.Channels[name]
		allowCount, allowAll := countAllowUsers(ch.AllowUsers)
		boundAgent := defaultOwner[name]
		out = append(out, api.IMChannelSummary{
			Name:            name,
			Type:            ch.Type,
			Enabled:         ch.Enabled,
			Account:         ch.DisplayAccount(),
			AllowUsersCount: allowCount,
			AllowAll:        allowAll,
			BoundAgent:      boundAgent,
			RouteCount:      routeCount[name],
			Current:         agentID != "" && boundAgent == agentID,
		})
	}
	return out
}

// IMChannelFields 返回指定命名 IM 渠道的可编辑表单字段；渠道不存在时返回 (nil, false)。
func (s *IMStore) IMChannelFields(name string) (map[string]string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, false
	}
	db, err := s.getDB()
	if err != nil {
		logx.Adapter().Warnf("im store read channel fields failed: name=%q err=%v", name, err)
		return nil, false
	}
	var row imChannelRow
	if err := db.Where("name = ?", name).First(&row).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			logx.Adapter().Warnf("im store read channel fields failed: name=%q err=%v", name, err)
		}
		return nil, false
	}
	ch, err := decodeIMChannelRow(row)
	if err != nil {
		logx.Adapter().Warnf("im store decode channel fields failed: name=%q err=%v", name, err)
		return nil, false
	}
	return formatIMChannelFields(ch), true
}

// SaveIMChannel 在 im.db 中新增（isNew=true 时支持空名自动生成并写入默认路由绑定 agentID）或编辑命名 IM 渠道。
func (s *IMStore) SaveIMChannel(agentID, name string, fields map[string]string, isNew bool) error {
	savedName, savedType, err := s.SaveIMChannelDetail(agentID, name, fields, isNew)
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

// SaveIMChannelDetail 校验并事务保存命名 IM 渠道配置，返回最终渠道名与平台类型，并在提交后推送白名单热更新。
func (s *IMStore) SaveIMChannelDetail(agentID, name string, fields map[string]string, isNew bool) (string, string, error) {
	db, err := s.getDB()
	if err != nil {
		return "", "", err
	}
	agentID = strings.TrimSpace(agentID)
	name = strings.TrimSpace(name)
	next, err := parseIMChannelFieldMap(fields)
	if err != nil {
		return "", "", err
	}
	next.Normalize()
	if err := next.Validate(); err != nil {
		return "", "", err
	}

	now := time.Now().UTC()
	var savedName string
	err = db.Transaction(func(tx *gorm.DB) error {
		var rows []imChannelRow
		if err := tx.Find(&rows).Error; err != nil {
			return fmt.Errorf("list im channels: %w", err)
		}
		existing := make(map[string]IMChannelConfig, len(rows))
		for _, r := range rows {
			ch, err := decodeIMChannelRow(r)
			if err != nil {
				return err
			}
			existing[r.Name] = ch
		}

		if isNew {
			if agentID != "" {
				if err := s.checkAgentExists(agentID); err != nil {
					return err
				}
			}
			if name == "" {
				name = deriveIMChannelName(next, existing)
			} else {
				if err := ValidateIMChannelName(name); err != nil {
					return err
				}
				if _, exists := existing[name]; exists {
					return fmt.Errorf("IM channel %q already exists", name)
				}
			}
		} else {
			if name == "" {
				return fmt.Errorf("channel name is required")
			}
			if _, exists := existing[name]; !exists {
				return fmt.Errorf("%w: %q", errIMChannelNotFound, name)
			}
			var existingRoutes []imRouteRow
			if err := tx.Where("channel_name = ?", name).Find(&existingRoutes).Error; err != nil {
				return fmt.Errorf("check routes for channel %q: %w", name, err)
			}
			driver, _ := LookupIMPlatform(next.Type)
			for _, r := range existingRoutes {
				if r.ChatType != "" && !driver.SupportsChatType(r.ChatType) {
					return fmt.Errorf("channel %q (type %q) does not support existing route %s", name, next.Type, formatIMRouteScope(r.ChatType, r.PeerID))
				}
			}
		}

		if rid := next.RuntimeID(); rid != "" {
			for otherName, other := range existing {
				if otherName == name {
					continue
				}
				if other.RuntimeID() == rid {
					if driver, ok := LookupIMPlatform(next.Type); ok && driver.DuplicateError != nil {
						return errors.New(driver.DuplicateError(next.Options, otherName))
					}
					return fmt.Errorf("channel identity %q is already used by channel %q", rid, otherName)
				}
			}
		}

		chRow, err := encodeIMChannelRow(name, next, now)
		if err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&chRow).Error; err != nil {
			return fmt.Errorf("save im channel %q: %w", name, err)
		}
		if isNew && agentID != "" {
			routeRow := imRouteRow{
				ChannelName: name,
				ChatType:    "",
				PeerID:      "",
				AgentID:     agentID,
				UpdatedAt:   now,
			}
			if err := tx.Omit(clause.Associations).Clauses(clause.OnConflict{UpdateAll: true}).Create(&routeRow).Error; err != nil {
				return fmt.Errorf("save default route for channel %q: %w", name, err)
			}
		}
		savedName = name
		return nil
	})
	if err != nil {
		return "", "", err
	}

	if rid := next.RuntimeID(); rid != "" {
		s.notifyAllowUsersChanged(rid, next.AllowUsers)
	}
	return savedName, next.Type, nil
}

// BindIMChannel 将指定渠道的默认路由 (channel_name, "", "") 绑定到 agentID（允许多渠道指向同一 Agent，拒绝抢占他人已绑渠道）。
func (s *IMStore) BindIMChannel(agentID, name string) error {
	db, err := s.getDB()
	if err != nil {
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		return err
	}
	agentID = strings.TrimSpace(agentID)
	name = strings.TrimSpace(name)

	err = func() error {
		if err := s.checkAgentExists(agentID); err != nil {
			return err
		}
		if name == "" {
			return fmt.Errorf("channel name is required")
		}
		return db.Transaction(func(tx *gorm.DB) error {
			var ch imChannelRow
			if err := tx.Where("name = ?", name).First(&ch).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return fmt.Errorf("%w: %q", errIMChannelNotFound, name)
				}
				return err
			}
			var existing imRouteRow
			findErr := tx.Where("channel_name = ? AND chat_type = '' AND peer_id = ''", name).First(&existing).Error
			if findErr == nil {
				if existing.AgentID == agentID {
					return nil
				}
				return fmt.Errorf("channel %q is already bound to agent %q", name, existing.AgentID)
			}
			if !errors.Is(findErr, gorm.ErrRecordNotFound) {
				return findErr
			}
			row := imRouteRow{
				ChannelName: name,
				ChatType:    "",
				PeerID:      "",
				AgentID:     agentID,
				UpdatedAt:   time.Now().UTC(),
			}
			return tx.Omit(clause.Associations).Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error
		})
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

// UnbindIMChannel 解除指定 Agent 的全部默认渠道路由绑定（幂等，保留渠道本身与细粒度路由）。
func (s *IMStore) UnbindIMChannel(agentID string) error {
	db, err := s.getDB()
	if err != nil {
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		return err
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		err := fmt.Errorf("agent id is required")
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		return err
	}

	res := db.Where("chat_type = '' AND peer_id = '' AND agent_id = ?", agentID).Delete(&imRouteRow{})
	if res.Error != nil {
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": res.Error.Error()})
		return res.Error
	}
	if res.RowsAffected > 0 {
		s.emitNotice(api.NoticeSuccess, api.NoticeCodeIMUnbound, map[string]string{api.NoticeParamAgentID: agentID})
	}
	return nil
}

// DeleteIMChannel 删除未被任何默认路由或细粒度路由引用的 IM 渠道（同时受 SQLite 外键 ON DELETE RESTRICT 保护）。
func (s *IMStore) DeleteIMChannel(name string) error {
	db, err := s.getDB()
	if err != nil {
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		return err
	}
	name = strings.TrimSpace(name)

	err = func() error {
		if name == "" {
			return fmt.Errorf("channel name is required")
		}
		return db.Transaction(func(tx *gorm.DB) error {
			var ch imChannelRow
			if err := tx.Where("name = ?", name).First(&ch).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return fmt.Errorf("%w: %q", errIMChannelNotFound, name)
				}
				return err
			}
			var routes []imRouteRow
			if err := tx.Where("channel_name = ?", name).Order("chat_type ASC, peer_id ASC").Find(&routes).Error; err != nil {
				return err
			}
			for _, r := range routes {
				if r.ChatType == "" && r.PeerID == "" {
					return fmt.Errorf("channel %q is bound to agent %q; unbind it first", name, r.AgentID)
				}
			}
			if len(routes) > 0 {
				return fmt.Errorf("channel %q is referenced by routes; remove the routes first", name)
			}
			return tx.Where("name = ?", name).Delete(&imChannelRow{}).Error
		})
	}()
	if err != nil {
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		return err
	}
	s.emitNotice(api.NoticeSuccess, api.NoticeCodeIMDeleted, map[string]string{"name": name})
	return nil
}

// IMRoutesE 返回 im.db 中的全部路由规则，DB 读取失败时显式返回错误。
func (s *IMStore) IMRoutesE() ([]api.IMRoute, error) {
	db, err := s.getDB()
	if err != nil {
		return nil, err
	}
	var rows []imRouteRow
	if err := db.Order("channel_name ASC, chat_type ASC, peer_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]api.IMRoute, 0, len(rows))
	for _, r := range rows {
		out = append(out, api.IMRoute{
			Channel:  r.ChannelName,
			ChatType: r.ChatType,
			PeerID:   r.PeerID,
			AgentID:  r.AgentID,
		})
	}
	return out, nil
}

// IMRoutes 返回 im.db 中的全部路由规则，按 (channel, chat_type, peer_id) 升序排列；失败时记录告警并返回 nil。
func (s *IMStore) IMRoutes() []api.IMRoute {
	routes, err := s.IMRoutesE()
	if err != nil {
		logx.Adapter().Warnf("im store list routes failed: %v", err)
		return nil
	}
	return routes
}

// SaveIMRoute 新增或更新单条统一路由规则（主键为 channel_name + chat_type + peer_id）。
func (s *IMStore) SaveIMRoute(route api.IMRoute) error {
	db, err := s.getDB()
	if err != nil {
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		return err
	}
	route.Channel = strings.TrimSpace(route.Channel)
	route.ChatType = strings.ToLower(strings.TrimSpace(route.ChatType))
	route.PeerID = strings.TrimSpace(route.PeerID)
	route.AgentID = strings.TrimSpace(route.AgentID)

	err = func() error {
		if route.Channel == "" {
			return fmt.Errorf("channel name is required")
		}
		if err := s.checkAgentExists(route.AgentID); err != nil {
			return err
		}
		switch route.ChatType {
		case "", "c2c", "group":
		default:
			return fmt.Errorf("unsupported chat_type %q (want c2c or group)", route.ChatType)
		}
		if route.PeerID != "" && route.ChatType == "" {
			return fmt.Errorf("chat_type is required when peer_id is set")
		}

		return db.Transaction(func(tx *gorm.DB) error {
			var ch imChannelRow
			if err := tx.Where("name = ?", route.Channel).First(&ch).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return fmt.Errorf("unknown channel %q", route.Channel)
				}
				return err
			}
			if route.ChatType != "" {
				if driver, ok := LookupIMPlatform(ch.Type); ok && !driver.SupportsChatType(route.ChatType) {
					return fmt.Errorf("channel %q (type %q) does not support chat_type %q", route.Channel, ch.Type, route.ChatType)
				}
			}
			row := imRouteRow{
				ChannelName: route.Channel,
				ChatType:    route.ChatType,
				PeerID:      route.PeerID,
				AgentID:     route.AgentID,
				UpdatedAt:   time.Now().UTC(),
			}
			return tx.Omit(clause.Associations).Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error
		})
	}()
	if err != nil {
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		return err
	}
	s.emitNotice(api.NoticeSuccess, api.NoticeCodeIMRouteSaved, map[string]string{
		"channel":              route.Channel,
		"scope":                formatIMRouteScope(route.ChatType, route.PeerID),
		api.NoticeParamAgentID: route.AgentID,
	})
	return nil
}

// DeleteIMRoute 删除指定选择器对应的单条路由规则。
func (s *IMStore) DeleteIMRoute(channel, chatType, peerID string) error {
	db, err := s.getDB()
	if err != nil {
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		return err
	}
	channel = strings.TrimSpace(channel)
	chatType = strings.ToLower(strings.TrimSpace(chatType))
	peerID = strings.TrimSpace(peerID)

	res := db.Where("channel_name = ? AND chat_type = ? AND peer_id = ?", channel, chatType, peerID).Delete(&imRouteRow{})
	if res.Error != nil {
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": res.Error.Error()})
		return res.Error
	}
	if res.RowsAffected == 0 {
		err := fmt.Errorf("IM route %s [%s] not found", channel, formatIMRouteScope(chatType, peerID))
		s.emitNotice(api.NoticeWarning, api.NoticeCodeIMSaveFailed, map[string]string{"err": err.Error()})
		return err
	}
	s.emitNotice(api.NoticeSuccess, api.NoticeCodeIMRouteDeleted, map[string]string{
		"channel": channel,
		"scope":   formatIMRouteScope(chatType, peerID),
	})
	return nil
}

// ListIMSessions 返回 sessions 表中的全部连接跟踪记录。
func (s *IMStore) ListIMSessions() ([]IMSessionRecord, error) {
	db, err := s.getDB()
	if err != nil {
		return nil, err
	}
	var rows []imSessionRow
	if err := db.Order("updated_at ASC").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list im sessions: %w", err)
	}
	out := make([]IMSessionRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, IMSessionRecord{
			ChannelID: r.ChannelID,
			ChatType:  r.ChatType,
			PeerID:    r.PeerID,
			AgentID:   r.AgentID,
			UserID:    r.UserID,
			SessionID: r.SessionID,
			UpdatedAt: r.UpdatedAt,
		})
	}
	return out, nil
}

// UpsertIMSession 按 (channel_id, chat_type, peer_id) 原子写入或更新单条会话连接跟踪记录。
func (s *IMStore) UpsertIMSession(rec IMSessionRecord) error {
	db, err := s.getDB()
	if err != nil {
		return err
	}
	updatedAt := rec.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	} else {
		updatedAt = updatedAt.UTC()
	}
	row := imSessionRow{
		ChannelID: strings.TrimSpace(rec.ChannelID),
		ChatType:  strings.ToLower(strings.TrimSpace(rec.ChatType)),
		PeerID:    strings.TrimSpace(rec.PeerID),
		AgentID:   strings.TrimSpace(rec.AgentID),
		UserID:    strings.TrimSpace(rec.UserID),
		SessionID: strings.TrimSpace(rec.SessionID),
		UpdatedAt: updatedAt,
	}
	if row.ChannelID == "" || row.ChatType == "" || row.PeerID == "" || row.AgentID == "" || row.SessionID == "" {
		return fmt.Errorf("incomplete im session record: %+v", row)
	}
	if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error; err != nil {
		return fmt.Errorf("upsert im session: %w", err)
	}
	return nil
}

func formatIMRouteScope(chatType, peerID string) string {
	switch {
	case chatType == "":
		return "*"
	case peerID != "":
		return chatType + ":" + peerID
	default:
		return chatType
	}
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
