package im

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"HyperBot/service/fsutil"

	"github.com/cenkalti/backoff/v5"
	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

const (
	refsSubdir                 = "refs"
	originPointerFile          = "origin.txt"
	attachmentMaxAttempts      = 3
	attachmentRetryBase        = 500 * time.Millisecond
	maxAttachmentDownloadBytes = 256 << 20 // 256 MiB 安全上限，避免恶意或异常流打满磁盘
	maxAttachmentNameBytes     = 100
)

var (
	attachmentFlight singleflight.Group

	windowsReservedNames = map[string]struct{}{
		"CON": {}, "PRN": {}, "AUX": {}, "NUL": {},
		"COM1": {}, "COM2": {}, "COM3": {}, "COM4": {}, "COM5": {}, "COM6": {}, "COM7": {}, "COM8": {}, "COM9": {},
		"LPT1": {}, "LPT2": {}, "LPT3": {}, "LPT4": {}, "LPT5": {}, "LPT6": {}, "LPT7": {}, "LPT8": {}, "LPT9": {},
	}
)

type localRefFile struct {
	Path string
	Size int64
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func newDownloadHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   30 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
		},
		Timeout: 0,
	}
}

// RefDirPath 返回指定渠道与平台引用 ID 对应的本地磁盘索引目录。
func RefDirPath(inboxDir, channelID, refID string) string {
	inboxDir = strings.TrimSpace(inboxDir)
	channelID = strings.TrimSpace(channelID)
	refID = strings.TrimSpace(refID)
	if inboxDir == "" || channelID == "" || refID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(channelID + "\x00" + refID))
	return filepath.Join(inboxDir, refsSubdir, hex.EncodeToString(sum[:8]))
}

func lookupLocalRefFiles(inboxDir, channelID, refID string) []localRefFile {
	dir := RefDirPath(inboxDir, channelID, refID)
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []localRefFile
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".tmp-") {
			continue
		}
		fullPath := filepath.Join(dir, name)
		if name == originPointerFile {
			data, err := os.ReadFile(fullPath)
			if err != nil {
				continue
			}
			for _, line := range strings.Split(string(data), "\n") {
				target := strings.TrimSpace(line)
				if target == "" {
					continue
				}
				info, err := os.Stat(target)
				if err != nil || !info.Mode().IsRegular() {
					continue
				}
				absPath := target
				if abs, err := filepath.Abs(target); err == nil {
					absPath = abs
				}
				files = append(files, localRefFile{Path: absPath, Size: info.Size()})
			}
			continue
		}
		info, err := os.Stat(fullPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		absPath := fullPath
		if abs, err := filepath.Abs(fullPath); err == nil {
			absPath = abs
		}
		files = append(files, localRefFile{Path: absPath, Size: info.Size()})
	}
	return files
}

func recordOutboundFileRef(inboxDir, channelID, refID, filePath string) error {
	dir := RefDirPath(inboxDir, channelID, refID)
	filePath = strings.TrimSpace(filePath)
	if dir == "" || filePath == "" {
		return nil
	}
	absPath, err := filepath.Abs(filePath)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(filepath.Join(dir, originPointerFile), []byte(absPath+"\n"), 0o600)
}

type downloadResult struct {
	absPath string
	written int64
}

func downloadAttachmentStreaming(
	ctx context.Context,
	client *http.Client,
	fetcher AttachmentFetcher,
	att InboundAttachment,
	idx int,
	targetDir string,
	fixedName string,
	retryBase time.Duration,
) (string, int64, error) {
	useFetcher := fetcher != nil && strings.TrimSpace(att.FileID) != ""
	var rawURL string
	if !useFetcher {
		rawURL = strings.TrimSpace(att.URL)
		if strings.HasPrefix(rawURL, "//") {
			rawURL = "https:" + rawURL
		}
		if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
			return "", 0, fmt.Errorf("unsupported attachment URL scheme")
		}
	}

	if fixedName != "" {
		existing := filepath.Join(targetDir, fixedName)
		if info, err := os.Stat(existing); err == nil && info.Mode().IsRegular() {
			absPath := existing
			if abs, err := filepath.Abs(existing); err == nil {
				absPath = abs
			}
			return absPath, info.Size(), nil
		}
	}

	run := func() (downloadResult, error) {
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			return downloadResult{}, err
		}
		c := client
		if !useFetcher && c == nil {
			c = newDownloadHTTPClient()
		}
		base := retryBase
		if base <= 0 {
			base = attachmentRetryBase
		}

		fileName := fixedName
		if fileName == "" {
			fileName = fmt.Sprintf("%s-%s-%s",
				time.Now().Format("20060102-150405"),
				shortID(uuid.NewString()),
				sanitizeAttachmentName(att.Filename, idx),
			)
		}
		finalPath := filepath.Join(targetDir, fileName)

		bo := backoff.NewExponentialBackOff()
		bo.InitialInterval = base
		bo.MaxInterval = base * 8
		bo.Multiplier = 2
		bo.RandomizationFactor = 0.2
		bo.Reset()

		var f AttachmentFetcher
		if useFetcher {
			f = fetcher
		}
		return backoff.Retry(ctx, func() (downloadResult, error) {
			absPath, written, retriable, err := downloadAttachmentOnce(ctx, c, f, att, rawURL, targetDir, finalPath, fixedName)
			if err != nil {
				if !retriable {
					return downloadResult{}, backoff.Permanent(err)
				}
				return downloadResult{}, err
			}
			return downloadResult{absPath: absPath, written: written}, nil
		}, backoff.WithBackOff(bo), backoff.WithMaxTries(attachmentMaxAttempts))
	}

	if fixedName != "" {
		key := filepath.Join(targetDir, fixedName)
		v, err, _ := attachmentFlight.Do(key, func() (any, error) {
			return run()
		})
		if err != nil {
			return "", 0, err
		}
		res := v.(downloadResult)
		return res.absPath, res.written, nil
	}
	res, err := run()
	if err != nil {
		return "", 0, err
	}
	return res.absPath, res.written, nil
}

func downloadAttachmentOnce(
	ctx context.Context,
	client *http.Client,
	fetcher AttachmentFetcher,
	att InboundAttachment,
	rawURL string,
	targetDir string,
	finalPath string,
	fixedName string,
) (absPath string, written int64, retriable bool, err error) {
	var body io.ReadCloser
	var contentLength int64

	if fetcher != nil {
		body, contentLength, err = fetcher.FetchAttachment(ctx, att)
		if err != nil {
			return "", 0, !errors.Is(err, ErrPermanentDownload) && ctx.Err() == nil, err
		}
		if body == nil {
			return "", 0, false, fmt.Errorf("attachment fetcher returned nil body")
		}
		defer body.Close()
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return "", 0, false, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", 0, ctx.Err() == nil, err
		}
		defer resp.Body.Close()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			retriable = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
			return "", 0, retriable, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		body = resp.Body
		contentLength = resp.ContentLength
	}
	if contentLength > maxAttachmentDownloadBytes {
		return "", 0, false, fmt.Errorf("attachment exceeds max size (%d > %d bytes): %w", contentLength, maxAttachmentDownloadBytes, ErrPermanentDownload)
	}

	tmp, err := os.CreateTemp(targetDir, ".tmp-*")
	if err != nil {
		return "", 0, false, err
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()

	written, copyErr := io.Copy(tmp, io.LimitReader(body, maxAttachmentDownloadBytes+1))
	closeErr := tmp.Close()
	if copyErr != nil {
		return "", 0, ctx.Err() == nil, copyErr
	}
	if closeErr != nil {
		return "", 0, false, closeErr
	}
	if written > maxAttachmentDownloadBytes {
		return "", 0, false, fmt.Errorf("attachment exceeds max size (%d bytes): %w", maxAttachmentDownloadBytes, ErrPermanentDownload)
	}
	if contentLength >= 0 && written != contentLength {
		return "", 0, ctx.Err() == nil, fmt.Errorf("incomplete download: got %d bytes, want %d", written, contentLength)
	}

	if err := os.Rename(tmpPath, finalPath); err != nil {
		if fixedName != "" {
			if info, statErr := os.Stat(finalPath); statErr == nil && info.Mode().IsRegular() {
				abs := finalPath
				if p, absErr := filepath.Abs(finalPath); absErr == nil {
					abs = p
				}
				return abs, info.Size(), false, nil
			}
		}
		return "", 0, false, err
	}
	renamed = true
	abs := finalPath
	if p, absErr := filepath.Abs(finalPath); absErr == nil {
		abs = p
	}
	return abs, written, false, nil
}

func sanitizeASCIIComponent(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_-")
}

func sanitizeAttachmentName(raw string, idx int) string {
	name := filepath.Base(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
	if name == "" || name == "." || name == "/" || name == ".." {
		return fmt.Sprintf("attachment_%d", idx+1)
	}

	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if ext == name {
		// Dotfile such as ".gitignore"
		ext = ""
		stem = name
	}

	cleanExt := ""
	if ext != "" {
		rawExt := sanitizeASCIIComponent(strings.TrimPrefix(ext, "."))
		if rawExt != "" {
			if len(rawExt) > 16 {
				rawExt = rawExt[:16]
			}
			cleanExt = "." + strings.ToLower(rawExt)
		}
	}

	cleanStem := sanitizeASCIIComponent(stem)
	if cleanStem == "" {
		cleanStem = fmt.Sprintf("attachment_%d", idx+1)
	}
	if _, reserved := windowsReservedNames[strings.ToUpper(cleanStem)]; reserved {
		cleanStem = "file_" + cleanStem
	}

	maxStem := maxAttachmentNameBytes - len(cleanExt)
	if maxStem < 1 {
		maxStem = 1
	}
	if len(cleanStem) > maxStem {
		cleanStem = strings.TrimRight(cleanStem[:maxStem], "_-")
		if cleanStem == "" {
			cleanStem = fmt.Sprintf("attachment_%d", idx+1)
		}
	}
	return cleanStem + cleanExt
}
