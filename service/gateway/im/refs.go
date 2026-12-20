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

	"github.com/google/uuid"
)

const (
	refsSubdir            = "refs"
	originPointerFile     = "origin.txt"
	attachmentMaxAttempts = 3
	attachmentRetryBase   = 500 * time.Millisecond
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
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.WriteString(absPath + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, originPointerFile)); err != nil {
		return err
	}
	renamed = true
	return nil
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

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", 0, err
	}
	if !useFetcher && client == nil {
		client = newDownloadHTTPClient()
	}
	if retryBase <= 0 {
		retryBase = attachmentRetryBase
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

	var lastErr error
	for attempt := 0; attempt < attachmentMaxAttempts; attempt++ {
		var absPath string
		var written int64
		var retriable bool
		var err error
		if useFetcher {
			absPath, written, retriable, err = downloadAttachmentOnce(ctx, client, fetcher, att, rawURL, targetDir, finalPath, fixedName)
		} else {
			absPath, written, retriable, err = downloadAttachmentOnce(ctx, client, nil, att, rawURL, targetDir, finalPath, fixedName)
		}
		if err == nil {
			return absPath, written, nil
		}
		lastErr = err
		if !retriable || attempt+1 >= attachmentMaxAttempts || ctx.Err() != nil {
			break
		}
		timer := time.NewTimer(retryBase << attempt)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", 0, ctx.Err()
		case <-timer.C:
		}
	}
	return "", 0, lastErr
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

	written, copyErr := io.Copy(tmp, body)
	closeErr := tmp.Close()
	if copyErr != nil {
		return "", 0, ctx.Err() == nil, copyErr
	}
	if closeErr != nil {
		return "", 0, false, closeErr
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

func sanitizeAttachmentName(raw string, idx int) string {
	name := filepath.Base(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
	if name == "" || name == "." || name == "/" || name == ".." {
		return fmt.Sprintf("attachment_%d", idx+1)
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	cleaned := strings.Trim(b.String(), "._")
	if cleaned == "" {
		return fmt.Sprintf("attachment_%d", idx+1)
	}
	return cleaned
}
