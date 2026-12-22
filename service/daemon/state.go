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
	"regexp"
	"strings"
	"time"
)

const (
	DefaultDaemonFile      = "daemon.json"
	DefaultServeConfigFile = "serve.json"
	DefaultServeAddr       = "127.0.0.1:18789"
)

var envVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ServeConfig 描述持久化于 <HYPERBOT_HOME>/serve.json 的常驻 Daemon 监听地址与鉴权令牌配置。
type ServeConfig struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
}

// DaemonInfo 描述运行中的 HyperBot serve 控制面发现元数据（落盘于 <HYPERBOT_HOME>/state/daemon.json）。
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

// ResolveServeToken 解析服务鉴权令牌：支持字面量或 `${ENV_NAME}` 环境变量引用，不允许为空。
func ResolveServeToken(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") {
		name := s[2 : len(s)-1]
		if envVarNamePattern.MatchString(name) {
			val := strings.TrimSpace(os.Getenv(name))
			if val == "" {
				return "", fmt.Errorf("serve token env %q is empty", name)
			}
			return val, nil
		}
	}
	if s == "" {
		return "", fmt.Errorf("serve token is required")
	}
	return s, nil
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

// WriteServeConfig 以 0600 权限原子写入 serve.json。
func WriteServeConfig(path string, cfg ServeConfig) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return fmt.Errorf("serve config path is required")
	}
	cfg.Addr = strings.TrimSpace(cfg.Addr)
	cfg.Token = strings.TrimSpace(cfg.Token)
	if cfg.Addr == "" || cfg.Token == "" {
		return fmt.Errorf("serve config addr and token are required")
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal serve config: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic0600(path, ".tmp-serve-*", data)
}

// LoadOrCreateServeConfig 加载持久化 serve.json；缺失或字段为空时自动补齐默认地址与随机令牌并 0600 原子落盘。
func LoadOrCreateServeConfig(path string) (ServeConfig, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return ServeConfig{}, fmt.Errorf("serve config path is required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return ServeConfig{}, err
		}
		tok, genErr := GenerateToken()
		if genErr != nil {
			return ServeConfig{}, genErr
		}
		cfg := ServeConfig{
			Addr:  DefaultServeAddr,
			Token: tok,
		}
		if writeErr := WriteServeConfig(path, cfg); writeErr != nil {
			return ServeConfig{}, writeErr
		}
		return cfg, nil
	}

	var cfg ServeConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return ServeConfig{}, fmt.Errorf("parse %s: %w", path, err)
	}
	cfg.Addr = strings.TrimSpace(cfg.Addr)
	cfg.Token = strings.TrimSpace(cfg.Token)
	dirty := false
	if cfg.Addr == "" {
		cfg.Addr = DefaultServeAddr
		dirty = true
	}
	if cfg.Token == "" {
		tok, genErr := GenerateToken()
		if genErr != nil {
			return ServeConfig{}, genErr
		}
		cfg.Token = tok
		dirty = true
	}
	if dirty {
		if err := WriteServeConfig(path, cfg); err != nil {
			return ServeConfig{}, err
		}
	}
	return cfg, nil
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
