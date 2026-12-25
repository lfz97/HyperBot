package localexec

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"HyperBot/service/engine/tools/modeltext"
	"HyperBot/service/fsutil"
)

const (
	inlineMaxBytes = modeltext.MaxInlineBytes
	previewBytes   = 2 << 10 // 2 KB
	spillDirName   = "tool-outputs"
	spillMaxAge    = 24 * time.Hour
	spillGCInterval = time.Hour
	// 与 boot 的 cacheDir 保持一致
	defaultHomeFolderName  = ".hyperbot"
	defaultCacheFolderName = "cache"
	envHomeDir             = "HYPERBOT_HOME"
	spillExt               = ".output" // GC 只认这个后缀
	spillTimeLayout        = "20060102-150405"
)

// gcLastRun 记录各落盘目录最近一次执行旧文件清理的时间，避免每次写入都扫盘。
var (
	gcMu      sync.Mutex
	gcLastRun = map[string]time.Time{}
)

var spillSeq atomic.Uint64

func deliver(res map[string]string, data []byte, id string) error {
	return deliverInOutputDir("", res, data, id)
}

// deliverInOutputDir 将命令输出写入结果：未超内联预算则原样返回，超限则落盘至 outputDir 并返回头部预览与路径（走正常返回而非 error）。
func deliverInOutputDir(outputDir string, res map[string]string, data []byte, id string) error {
	// 按 JSON 序列化后大小判断（非法 UTF-8/控制字符会放大至 6 倍）
	text := string(data)
	if modeltext.Size(text) <= inlineMaxBytes {
		res["Output"] = text
		return nil
	}
	return deliverSpilledInOutputDir(outputDir, res, data, id)
}

// deliverSpilledInOutputDir 将超限输出落盘并返回预览与磁盘原始字节偏移（供 read_file 直接定位尾部）。
func deliverSpilledInOutputDir(outputDir string, res map[string]string, data []byte, id string) error {
	path, err := spillInOutputDir(outputDir, id, data)
	if err != nil {
		return err
	}
	head := preview(data)
	tailOffset := len(data) - 4096
	if tailOffset < 0 {
		tailOffset = 0
	}
	res["Output"] = string(head)
	res["OutputFile"] = path
	res["TotalBytes"] = strconv.Itoa(len(data))
	res["Note"] = fmt.Sprintf(
		"Output is %d bytes, over the %d-byte inline limit; the full content has been saved to OutputFile. "+
			"The Output above is only a %d-byte head preview and does not represent the whole output. "+
			"Failure reasons, test summaries and stack traces are usually at the end: pass Offset=%d to read_file to read the tail directly, "+
			"or use grep to look for keywords.",
		len(data), inlineMaxBytes, len(head), tailOffset,
	)
	return nil
}

// spillDirInOutputDir 解析并确保指定输出根目录下命令输出落盘目录存在。
// outputDir 为空时回退至 <HYPERBOT_HOME>/cache/tool-outputs（默认 ~/.hyperbot/cache/tool-outputs）。
func spillDirInOutputDir(outputDir string) (string, error) {
	base := strings.TrimSpace(outputDir)
	if base == "" {
		if home := strings.TrimSpace(os.Getenv(envHomeDir)); home != "" {
			base = filepath.Join(filepath.Clean(home), defaultCacheFolderName)
		} else if userHome, err := os.UserHomeDir(); err == nil && strings.TrimSpace(userHome) != "" {
			base = filepath.Join(userHome, defaultHomeFolderName, defaultCacheFolderName)
		} else {
			base = filepath.Join(os.TempDir(), "hyperbot-"+defaultCacheFolderName)
		}
	}
	dir := filepath.Join(base, spillDirName)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("failed to create spill directory %s: %w", dir, err)
	}
	return dir, nil
}

// spillInOutputDir 原子写入输出文件（命名 <id>.<时间>.<序号>.output 以防同 id 覆盖并供 GC 判定新旧），并按小时节流触发旧文件清理。
func spillInOutputDir(outputDir, id string, data []byte) (string, error) {
	dir, err := spillDirInOutputDir(outputDir)
	if err != nil {
		return "", err
	}
	shouldGC := false
	now := time.Now()
	gcMu.Lock()
	if last, ok := gcLastRun[dir]; !ok || now.Sub(last) >= spillGCInterval {
		gcLastRun[dir] = now
		shouldGC = true
	}
	gcMu.Unlock()
	if shouldGC {
		_, _ = gcSpillDir(dir, spillMaxAge)
	}

	name := fmt.Sprintf("%s.%s.%d%s", id, now.Format(spillTimeLayout), spillSeq.Add(1), spillExt)
	path := filepath.Join(dir, name)
	if err := fsutil.WriteFileAtomic(path, data, 0o600); err != nil {
		return "", fmt.Errorf("failed to write %s: %w", path, err)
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

// gcSpillDirInOutputDir 删除指定输出目录下修改时间早于 maxAge 的落盘文件，仅清理 `.output` / `.output.tmp` 文件以防误删。
func gcSpillDirInOutputDir(outputDir string, maxAge time.Duration) (int, error) {
	dir, err := spillDirInOutputDir(outputDir)
	if err != nil {
		return 0, err
	}
	return gcSpillDir(dir, maxAge)
}

func gcSpillDir(dir string, maxAge time.Duration) (int, error) {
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
		info, err := e.Info()
		if err != nil || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err == nil {
			n++
		}
	}
	return n, nil
}
