package logx

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// DefaultMaxBytes 是单个日志文件的默认轮转上限（10 MiB）。
	DefaultMaxBytes int64 = 10 << 20
	// DefaultMaxBackups 是默认保留的历史归档份数（.1 ~ .5）。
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

// RotatingWriter 是并发安全的按大小轮转文件写入器，同时实现 io.WriteCloser 与 zapcore.WriteSyncer。
// 轮转时先删除目标旧归档再重命名，以兼容 Windows 平台 os.Rename 不覆盖已存在目标的限制。
type RotatingWriter struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	fileMode   os.FileMode

	file    *os.File
	curSize int64
	closed  bool
}

// NewRotatingWriter 创建父目录并以追加模式打开指定日志文件。
// 若 MaxBackups 为 0，默认保留 DefaultMaxBackups 份；若显式不需要保留旧归档请设置 RotateConfig{MaxBackups: -1}。
func NewRotatingWriter(path string, cfg RotateConfig) (*RotatingWriter, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("log file path is required")
	}
	noBackups := cfg.MaxBackups < 0
	norm := cfg.normalized()
	if noBackups {
		norm.MaxBackups = 0
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create log directory %s: %w", dir, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, norm.FileMode)
	if err != nil {
		return nil, fmt.Errorf("open log file %s: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat log file %s: %w", path, err)
	}
	return &RotatingWriter{
		path:       path,
		maxBytes:   norm.MaxBytes,
		maxBackups: norm.MaxBackups,
		fileMode:   norm.FileMode,
		file:       f,
		curSize:    info.Size(),
	}, nil
}

// Write 写入日志字节并在超出阈值前触发轮转。
func (w *RotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || w.file == nil {
		return 0, os.ErrClosed
	}
	if w.curSize > 0 && w.curSize+int64(len(p)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.curSize += int64(n)
	return n, err
}

// Sync 将当前打开的文件缓冲区刷盘。
func (w *RotatingWriter) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || w.file == nil {
		return nil
	}
	return w.file.Sync()
}

// Close 幂等关闭底层文件句柄。
func (w *RotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	w.closed = true
	if w.file == nil {
		return nil
	}
	syncErr := w.file.Sync()
	closeErr := w.file.Close()
	w.file = nil
	if closeErr != nil {
		return closeErr
	}
	return syncErr
}

// Path 返回当前主日志文件路径。
func (w *RotatingWriter) Path() string {
	return w.path
}

func (w *RotatingWriter) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Sync()
		_ = w.file.Close()
		w.file = nil
	}

	if w.maxBackups > 0 {
		oldest := fmt.Sprintf("%s.%d", w.path, w.maxBackups)
		_ = os.Remove(oldest)
		for i := w.maxBackups - 1; i >= 1; i-- {
			src := fmt.Sprintf("%s.%d", w.path, i)
			dst := fmt.Sprintf("%s.%d", w.path, i+1)
			if _, err := os.Stat(src); err == nil {
				_ = os.Remove(dst)
				_ = os.Rename(src, dst)
			}
		}
		dst1 := w.path + ".1"
		_ = os.Remove(dst1)
		if err := os.Rename(w.path, dst1); err != nil && !os.IsNotExist(err) {
			// 重命名失败时退化为截断重开，避免后续日志写入彻底瘫痪。
			_ = os.Remove(w.path)
		}
	} else {
		_ = os.Remove(w.path)
	}

	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, w.fileMode)
	if err != nil {
		return fmt.Errorf("reopen rotated log file %s: %w", w.path, err)
	}
	w.file = f
	w.curSize = 0
	return nil
}
