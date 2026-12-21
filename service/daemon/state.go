package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultDaemonFile = "daemon.json"
	DefaultServeAddr  = "127.0.0.1:0"
)

// DaemonInfo 描述运行中的 HyperBot serve 控制面发现元数据（落盘于 .hyperbot/daemon.json）。
type DaemonInfo struct {
	PID       int       `json:"pid"`
	Addr      string    `json:"addr"`
	Token     string    `json:"token"`
	StartedAt time.Time `json:"startedAt"`
}

// GenerateToken 生成用于本机 Bearer 鉴权的随机 32 字节十六进制令牌。
func GenerateToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate daemon token: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

// WriteDaemonInfo 以 0600 权限原子写入 daemon.json。
func WriteDaemonInfo(path string, info DaemonInfo) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("daemon info path is required")
	}
	info.Addr = strings.TrimSpace(info.Addr)
	info.Token = strings.TrimSpace(info.Token)
	if info.Addr == "" || info.Token == "" {
		return fmt.Errorf("daemon info addr and token are required")
	}

	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal daemon info: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create daemon dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-daemon-*")
	if err != nil {
		return fmt.Errorf("create temp daemon file: %w", err)
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	renamed = true
	return nil
}

// ReadDaemonInfo 读取并校验 daemon.json 内容。
func ReadDaemonInfo(path string) (DaemonInfo, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return DaemonInfo{}, fmt.Errorf("daemon info path is required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return DaemonInfo{}, err
	}
	var info DaemonInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return DaemonInfo{}, fmt.Errorf("parse %s: %w", path, err)
	}
	info.Addr = strings.TrimSpace(info.Addr)
	info.Token = strings.TrimSpace(info.Token)
	if info.Addr == "" || info.Token == "" {
		return DaemonInfo{}, fmt.Errorf("invalid %s: missing addr or token", path)
	}
	return info, nil
}

// RemoveDaemonInfoIfMatch 仅当磁盘中的 token 与当前实例一致时删除 daemon.json，避免误删新实例文件。
func RemoveDaemonInfoIfMatch(path, token string) error {
	path = strings.TrimSpace(path)
	token = strings.TrimSpace(token)
	if path == "" || token == "" {
		return nil
	}
	info, err := ReadDaemonInfo(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Token != token {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// NewDirectHTTPClient 构造直连本机回环地址的 HTTP 客户端（显式禁用系统代理，避免被 HTTP_PROXY/ALL_PROXY 劫持）。
func NewDirectHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ResponseHeaderTimeout: 0,
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

func normalizeBaseURL(addr string) string {
	addr = strings.TrimSpace(addr)
	addr = strings.TrimRight(addr, "/")
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return addr
	}
	return "http://" + addr
}

// ProbeHealth 携带 Bearer 令牌探活目标 Daemon 服务。
func ProbeHealth(ctx context.Context, info DaemonInfo, hc *http.Client) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if hc == nil {
		hc = NewDirectHTTPClient(2 * time.Second)
	}
	if strings.TrimSpace(info.Addr) == "" || strings.TrimSpace(info.Token) == "" {
		return fmt.Errorf("missing daemon addr or token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, normalizeBaseURL(info.Addr)+"/v1/healthz", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+info.Token)
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("daemon health probe failed: HTTP %d", resp.StatusCode)
	}
	return nil
}
