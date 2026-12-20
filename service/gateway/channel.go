package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"HyperBot/service/api"
	"HyperBot/service/engine"
	"HyperBot/service/gateway/im"

	"trpc.group/trpc-go/trpc-agent-go/tool"
)

type imHostAdapter struct {
	g *Gateway
}

func (a imHostAdapter) Submit(key api.SessionKey, prompt string) (string, bool, bool) {
	return a.g.submit(key, prompt)
}

func (a imHostAdapter) StartGoal(key api.SessionKey, objective string) error {
	return a.g.StartGoal(key, objective)
}

func (a imHostAdapter) InterruptAndDrainQueued(key api.SessionKey) ([]string, bool) {
	return a.g.InterruptAndDrainQueued(key)
}

func (a imHostAdapter) Reload(agentID string) error {
	return a.g.Reload(agentID)
}

func parseIMAllowUsersConfig(data []byte) (map[string][]string, error) {
	var partial struct {
		Channels map[string]IMChannelConfig `json:"channels"`
	}
	if err := json.Unmarshal(data, &partial); err != nil {
		return nil, err
	}
	updates := make(map[string][]string, len(partial.Channels))
	for _, ch := range partial.Channels {
		rid := ch.RuntimeID()
		if rid == "" {
			continue
		}
		updates[rid] = ch.AllowUsers
	}
	return updates, nil
}

// AttachChannels 在监听模式下挂载一个或多个 IM 渠道实例并激活按 Agent 的动态工具/提示词注入。
func (g *Gateway) AttachChannels(bindings []im.Binding) error {
	if err := g.requireReady("attach channels", false); err != nil {
		return err
	}
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}
	cfg := g.catalog
	g.mu.Unlock()

	if cfg == nil {
		return fmt.Errorf("gateway config is not loaded")
	}

	var configPath, inboxDir string
	if g.store != nil {
		opts := g.store.Options()
		configPath = strings.TrimSpace(opts.ConfigPath)
		if configPath == "" && strings.TrimSpace(opts.ConfigDir) != "" {
			configPath = filepath.Join(strings.TrimSpace(opts.ConfigDir), DefaultConfigFile)
		}
		if outDir := strings.TrimSpace(opts.OutputDir); outDir != "" {
			inboxDir = filepath.Join(outDir, im.DefaultInboxFolder)
		}
	}

	mgr, err := im.NewManager(im.ManagerOptions{
		Host: imHostAdapter{g: g},
		HasAgent: func(agentID string) bool {
			_, ok := cfg.Agents[agentID]
			return ok
		},
		Bindings:        bindings,
		ConfigPath:      configPath,
		InboxDir:        inboxDir,
		ParseAllowUsers: parseIMAllowUsersConfig,
	})
	if err != nil {
		return err
	}

	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return fmt.Errorf("gateway is closing")
	}
	g.im = mgr
	g.mu.Unlock()
	return nil
}

// RunChannels 启动全部已挂载的 IM 渠道监听并阻塞至 ctx 取消或任一渠道返回致命错误。
func (g *Gateway) RunChannels(ctx context.Context) error {
	mgr := g.imManager()
	if mgr == nil {
		return fmt.Errorf("no IM channels attached")
	}
	return mgr.Run(ctx)
}

func (g *Gateway) imManager() *im.Manager {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.im
}

func (g *Gateway) imChannelsForAgent(agentID string) []string {
	mgr := g.imManager()
	if mgr == nil {
		return nil
	}
	return mgr.ChannelsForAgent(agentID)
}

func (g *Gateway) imTools(agentID string) []tool.Tool {
	mgr := g.imManager()
	if mgr == nil {
		return nil
	}
	return mgr.Tools(agentID)
}

func (g *Gateway) notifyIMRecord(key api.SessionKey, reqID string, rec engine.Record) {
	mgr := g.imManager()
	if mgr == nil {
		return
	}
	mgr.OnRecord(key, reqID, rec)
}

func (g *Gateway) notifyIMTurnFinish(key api.SessionKey, reqID string, cancelled bool, errText string) {
	mgr := g.imManager()
	if mgr == nil {
		return
	}
	mgr.OnTurnFinish(key, reqID, cancelled, errText)
}

func (g *Gateway) notifyIMSteerConsumed(key api.SessionKey, reqID string) {
	mgr := g.imManager()
	if mgr == nil {
		return
	}
	mgr.OnSteerConsumed(key, reqID)
}
