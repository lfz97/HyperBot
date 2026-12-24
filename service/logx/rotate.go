package logx

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gopkg.in/natefinch/lumberjack.v2"
)

const (
	// DefaultMaxBytes 是单个日志文件的默认轮转上限（10 MiB）。
	DefaultMaxBytes int64 = 10 << 20
	// DefaultMaxBackups 是默认保留的历史归档份数。
	DefaultMaxBackups = 5
	defaultFileMode   = 0o644
)

// RotateConfig 控制按文件大小轮转的参数；零值回落默认配置。
type RotateConfig struct {
	MaxBytes   int64
	MaxBackups int
	FileMode   os.FileMode
}

func (c RotateConfig) normalized() RotateConfig {
	if c.MaxBytes <= 0 {
		c.MaxBytes = DefaultMaxBytes
	}
	if c.MaxBackups < 0 {
		c.MaxBackups = 0
	} else if c.MaxBackups == 0 {
		c.MaxBackups = DefaultMaxBackups
	}
	if c.FileMode == 0 {
		c.FileMode = defaultFileMode
	}
	return c
}

// RotatingWriter 基于 gopkg.in/natefinch/lumberjack.v2 实现并发安全的按大小轮转写入器，
// 同时实现 io.WriteCloser 与 zapcore.WriteSyncer。
type RotatingWriter struct {
	mu     sync.Mutex
	path   string
	logger *lumberjack.Logger
	closed bool
}

// NewRotatingWriter 创建父目录、预先触达日志文件（确保启动即存在且不可写目录立即报错），
// 并交由 lumberjack 托管按大小轮转与归档清理。
// 若 MaxBackups 为 0，默认保留 DefaultMaxBackups 份；若传入负值，lumberjack 将 0 视为“全部保留”，
// 故最小保留 1 份历史归档。
func NewRotatingWriter(path string, cfg RotateConfig) (*RotatingWriter, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("log file path is required")
	}
	noBackups := cfg.MaxBackups < 0
	norm := cfg.normalized()
	maxBackups := norm.MaxBackups
	if noBackups {
		maxBackups = 1
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create log directory %s: %w", dir, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, norm.FileMode)
	if err != nil {
		return nil, fmt.Errorf("open log file %s: %w", path, err)
	}
	_ = f.Close()

	maxMB := int((norm.MaxBytes + (1 << 20) - 1) / (1 << 20))
	if maxMB < 1 {
		maxMB = 1
	}
	lj := &lumberjack.Logger{
		Filename:   path,
		MaxSize:    maxMB,
		MaxBackups: maxBackups,
		LocalTime:  true,
	}
	return &RotatingWriter{
		path:   path,
		logger: lj,
	}, nil
}

// Write 写入日志字节，超限时由 lumberjack 自动轮转。
func (w *RotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || w.logger == nil {
		return 0, os.ErrClosed
	}
	return w.logger.Write(p)
}

// Sync 满足 zapcore.WriteSyncer；lumberjack 每次写入直达 os.File，无需额外缓冲刷盘。
func (w *RotatingWriter) Sync() error {
	return nil
}

// Close 幂等关闭底层 lumberjack 写入器。
func (w *RotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	w.closed = true
	if w.logger == nil {
		return nil
	}
	err := w.logger.Close()
	w.logger = nil
	return err
}

// Path 返回当前主日志文件路径。
func (w *RotatingWriter) Path() string {
	return w.path
}
