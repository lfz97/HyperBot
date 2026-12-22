package httpapi

import (
	"context"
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
)

// DaemonInfo 描述运行中的 HyperBot serve 控制面发现元数据（落盘于 <HYPERBOT_HOME>/state/daemon.json）。
type DaemonInfo struct {
	PID       int       `json:"pid"`
	Addr      string    `json:"addr"`
	Token     string    `json:"token"`
	StartedAt time.Time `json:"startedAt"`
}

// LocalConnectAddr 将通配监听地址（0.0.0.0 / ::）转换为本机客户端可拨号的回环地址，
// 保持服务器本身按原地址对外监听，同时避免 Windows 等平台本机拨号 0.0.0.0 失败。
func LocalConnectAddr(boundAddr string) string {
	boundAddr = strings.TrimSpace(boundAddr)
	host, port, err := net.SplitHostPort(boundAddr)
	if err != nil {
		return boundAddr
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsUnspecified() {
		return boundAddr
	}
	if ip.To4() != nil {
		return net.JoinHostPort("127.0.0.1", port)
	}
	return net.JoinHostPort("::1", port)
}

func writeFileAtomic0600(path, tmpPattern string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create daemon dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, tmpPattern)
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
	return writeFileAtomic0600(path, ".tmp-daemon-*", data)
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

// RemoveDaemonInfoIfMatch 仅当磁盘中的 PID 与 token 均与当前实例一致时删除 daemon.json，
// 避免固定 token 复用场景下旧进程退出误删新实例的运行态发现文件。
func RemoveDaemonInfoIfMatch(path string, pid int, token string) error {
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
	if info.Token != token || (pid > 0 && info.PID != pid) {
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
