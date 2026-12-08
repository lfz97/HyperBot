package localexec

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"HyperBot/service/engine/tools/modeltext"
)

const (
	inlineMaxBytes = modeltext.MaxInlineBytes
	previewBytes   = 2 << 10 // 2 KB
	spillDirName   = "tool-outputs"
	spillMaxAge    = 24 * time.Hour
	// 与 engine 的 outputDir 保持一致
	engineOutputDirName = "output"
	spillExt            = ".output" // GC 只认这个后缀
	spillTimeLayout     = "20060102-150405"
)

// gcOnce 保证进程内仅自动清理一次旧落盘文件。
var gcOnce sync.Once

var spillSeq atomic.Uint64

// spillDir 解析并确保命令输出落盘目录存在。
func spillDir() (string, error) {
	exePath, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("failed to resolve executable path: %w", err)
	}
	dir := filepath.Join(filepath.Dir(exePath), engineOutputDirName, spillDirName)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("failed to create spill directory %s: %w", dir, err)
	}
	return dir, nil
}

// spill 原子写入输出文件（命名 <id>.<时间>.<序号>.output 以防同 id 覆盖并供 GC 判定新旧），首次调用触发 GC。
func spill(id string, data []byte) (string, error) {
	gcOnce.Do(func() { _, _ = gcSpillDir(spillMaxAge) })

	dir, err := spillDir()
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s.%s.%d%s", id, time.Now().Format(spillTimeLayout), spillSeq.Add(1), spillExt)
	path := filepath.Join(dir, name)
	// 先写临时文件再 Rename 保证原子性，残留 .tmp 由 GC 回收
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return "", fmt.Errorf("failed to write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", fmt.Errorf("failed to replace %s: %w", path, err)
	}
	return path, nil
}

// preview 截取头部预览并对齐 UTF-8 字符边界。
func preview(data []byte) []byte {
	if len(data) <= previewBytes {
		return data
	}
	return modeltext.TrimPartialRune(data[:previewBytes])
}

// gcSpillDir 删除早于 maxAge 的落盘文件，仅按文件名时间戳判断且跳过无法解析的文件以防误删。
func gcSpillDir(maxAge time.Duration) (int, error) {
	dir, err := spillDir()
	if err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, fmt.Errorf("failed to read %s: %w", dir, err)
	}
	cutoff := time.Now().Add(-maxAge)
	n := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		// 一并回收原子写残留的 .tmp 文件
		stem := strings.TrimSuffix(e.Name(), ".tmp")
		if filepath.Ext(stem) != spillExt {
			continue
		}
		created, ok := spillCreatedAt(stem)
		if !ok || created.After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
			n++
		}
	}
	return n, nil
}

// spillCreatedAt 从落盘文件名倒数第二段解析创建时间（不依赖 id 格式）。
func spillCreatedAt(stem string) (time.Time, bool) {
	parts := strings.Split(strings.TrimSuffix(stem, spillExt), ".")
	if len(parts) < 3 {
		return time.Time{}, false
	}
	ts, err := time.ParseInLocation(spillTimeLayout, parts[len(parts)-2], time.Local)
	if err != nil {
		return time.Time{}, false
	}
	return ts, true
}
