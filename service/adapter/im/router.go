package im

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

type routeSelector struct {
	channelID string
	chatType  string
	peerID    string
}

// routeResolver 负责不可变的静态入站路由判定（精确 peer > chat_type > channel 默认）。
// 支持 1 Agent 绑定多渠道，以及 1 渠道按会话类型/peer 分流至多 Agent。
type routeResolver struct {
	rules       []RouteRule
	exact       map[routeSelector]string
	byChatType  map[routeSelector]string
	byChannel   map[string]string
	boundAgents map[string][]string
}

func newRouteResolver(
	channels map[string]*boundChannel,
	bindings []Binding,
	explicitRoutes []RouteRule,
	hasAgent func(string) bool,
) (*routeResolver, error) {
	r := &routeResolver{
		exact:      make(map[routeSelector]string),
		byChatType: make(map[routeSelector]string),
		byChannel:  make(map[string]string),
	}

	seen := make(map[routeSelector]string)
	agentSets := make(map[string]map[string]struct{})
	channelHasRule := make(map[string]bool, len(channels))

	addRule := func(rule RouteRule, src string) error {
		rule.ChannelID = strings.TrimSpace(rule.ChannelID)
		rule.ChatType = strings.ToLower(strings.TrimSpace(rule.ChatType))
		rule.PeerID = strings.TrimSpace(rule.PeerID)
		rule.AgentID = strings.TrimSpace(rule.AgentID)

		if rule.ChannelID == "" {
			return fmt.Errorf("%s: channel id is required", src)
		}
		if channels[rule.ChannelID] == nil {
			return fmt.Errorf("%s: unknown channel %q", src, rule.ChannelID)
		}
		if rule.AgentID == "" {
			return fmt.Errorf("%s: agent id is required", src)
		}
		if hasAgent != nil && !hasAgent(rule.AgentID) {
			return fmt.Errorf("%s: agent %q not found", src, rule.AgentID)
		}
		switch rule.ChatType {
		case "", ChatTypeC2C, ChatTypeGroup:
		default:
			return fmt.Errorf("%s: unsupported chat_type %q (want %s or %s)", src, rule.ChatType, ChatTypeC2C, ChatTypeGroup)
		}
		if rule.ChatType != "" && !channels[rule.ChannelID].supportsChatType(rule.ChatType) {
			return fmt.Errorf("%s: channel %q (%s) does not support chat_type %q", src, rule.ChannelID, channels[rule.ChannelID].ch.Platform(), rule.ChatType)
		}
		if rule.PeerID != "" && rule.ChatType == "" {
			return fmt.Errorf("%s: chat_type is required when peer_id is set", src)
		}

		sel := routeSelector{
			channelID: rule.ChannelID,
			chatType:  rule.ChatType,
			peerID:    rule.PeerID,
		}
		if prevAgent, dup := seen[sel]; dup {
			if prevAgent != rule.AgentID {
				return fmt.Errorf("%s: conflicting route selector for channel %q (agents %q vs %q)", src, rule.ChannelID, prevAgent, rule.AgentID)
			}
			return nil
		}
		seen[sel] = rule.AgentID
		r.rules = append(r.rules, rule)
		switch {
		case rule.PeerID != "":
			r.exact[sel] = rule.AgentID
		case rule.ChatType != "":
			r.byChatType[sel] = rule.AgentID
		default:
			r.byChannel[rule.ChannelID] = rule.AgentID
		}
		channelHasRule[rule.ChannelID] = true
		if agentSets[rule.AgentID] == nil {
			agentSets[rule.AgentID] = make(map[string]struct{})
		}
		agentSets[rule.AgentID][rule.ChannelID] = struct{}{}
		return nil
	}

	for _, b := range bindings {
		agentID := strings.TrimSpace(b.AgentID)
		if agentID == "" {
			continue
		}
		chID := strings.TrimSpace(b.Channel.ID())
		if err := addRule(RouteRule{ChannelID: chID, AgentID: agentID}, fmt.Sprintf("IM channel %q", chID)); err != nil {
			return nil, err
		}
	}

	for i, rule := range explicitRoutes {
		if err := addRule(rule, fmt.Sprintf("IM route[%d]", i)); err != nil {
			return nil, err
		}
	}

	for _, chID := range slices.Sorted(maps.Keys(channels)) {
		if !channelHasRule[chID] {
			return nil, fmt.Errorf("IM channel %q: agent id is required", chID)
		}
	}

	r.boundAgents = make(map[string][]string, len(agentSets))
	for agentID, set := range agentSets {
		r.boundAgents[agentID] = slices.Sorted(maps.Keys(set))
	}
	return r, nil
}

// Resolve 按精确 peer > chat_type > channel 默认顺序解析入站会话应归属的 AgentID。
func (r *routeResolver) Resolve(conv ConversationKey) (string, bool) {
	if r == nil {
		return "", false
	}
	conv = conv.Normalize()
	if !conv.Valid() {
		return "", false
	}
	if agentID, ok := r.exact[routeSelector{channelID: conv.ChannelID, chatType: conv.ChatType, peerID: conv.PeerID}]; ok {
		return agentID, true
	}
	if agentID, ok := r.byChatType[routeSelector{channelID: conv.ChannelID, chatType: conv.ChatType}]; ok {
		return agentID, true
	}
	if agentID, ok := r.byChannel[conv.ChannelID]; ok {
		return agentID, true
	}
	return "", false
}

// Allows 判断静态路由表是否允许将 conv 归属给 agentID（用于重启恢复历史回邮绑定时的合法性校验）。
func (r *routeResolver) Allows(agentID string, conv ConversationKey) bool {
	resolved, ok := r.Resolve(conv)
	return ok && resolved == strings.TrimSpace(agentID)
}

func (r *routeResolver) channelsForAgent(agentID string) []string {
	if r == nil {
		return nil
	}
	return slices.Clone(r.boundAgents[strings.TrimSpace(agentID)])
}
