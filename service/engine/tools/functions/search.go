package functionTools

import (
	"HyperBot/service/engine/tools/modeltext"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const (
	grepToolName = "Grep"
	globToolName = "Glob"

	maxGrepMatches   = 200
	maxGlobMatches   = 200
	maxGrepFileBytes = 32 << 20
	maxGrepScanToken = 1 << 20
	maxGrepLineBytes = 4096
)

var (
	skipDirs = map[string]bool{
		".git":         true,
		"node_modules": true,
	}
	errLimitReached = errors.New("result limit reached")
)

func walkFiles(ctx context.Context, root string, fn func(fullPath, relSlash string, d fs.DirEntry) error) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if p == root {
				return walkErr
			}
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if p != root && skipDirs[d.Name()] {
				return fs.SkipDir
			}
			return nil
		}
		// 跳过软链接（防目录循环/悬空）及 FIFO/socket 等非常规文件
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			rel = p
		}
		return fn(p, filepath.ToSlash(rel), d)
	})
}

func normalizeGlobPattern(pattern string) (string, error) {
	clean := strings.TrimPrefix(filepath.ToSlash(pattern), "./")
	clean = strings.TrimPrefix(clean, "/")
	if clean != "" && !doublestar.ValidatePattern(clean) {
		return "", fmt.Errorf("invalid glob pattern: %s", pattern)
	}
	return clean, nil
}

type grepRequest struct {
	Path  string `json:"Path" jsonschema:"description=Path to the file or directory to search in."`
	Regex string `json:"Regex" jsonschema:"description=Regular expression (Go RE2 syntax; prefix (?i) for case-insensitive matching)."`
	Glob  string `json:"Glob,omitempty" jsonschema:"description=Optional glob filter when Path is a directory (e.g. '*.go' or 'src/**/*.ts')."`
}

func Grep(ctx context.Context, req grepRequest) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.Path == "" {
		return nil, errors.New("`Path` cannot be empty")
	}
	if req.Regex == "" {
		return nil, errors.New("`Regex` cannot be empty")
	}
	re, err := regexp.Compile(req.Regex)
	if err != nil {
		return nil, fmt.Errorf("invalid regex: %w", err)
	}
	info, err := os.Stat(req.Path)
	if err != nil {
		return nil, err
	}

	var globFilter string
	if info.IsDir() && req.Glob != "" {
		globFilter, err = normalizeGlobPattern(req.Glob)
		if err != nil {
			return nil, err
		}
		if globFilter == "" {
			return nil, errors.New("`Glob` pattern cannot be empty")
		}
		if !strings.Contains(globFilter, "/") {
			globFilter = "**/" + globFilter
		}
	}

	var out strings.Builder
	used := 0
	count := 0
	truncated := false

	appendMatch := func(displayPath string, lineNo int, line string) error {
		if count >= maxGrepMatches {
			truncated = true
			return errLimitReached
		}
		entry := fmt.Sprintf("%s:%d: %s", displayPath, lineNo, truncateGrepText(line))
		sepCost := 0
		if count > 0 {
			sepCost = 2 // `\n`
		}
		cost := sepCost + modeltext.EscapedLen(entry)
		if count > 0 && used+cost > inlineBudget {
			truncated = true
			return errLimitReached
		}
		if count > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(entry)
		used += cost
		count++
		return nil
	}

	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return nil, errors.New("path is not a regular file")
		}
		err = scanGrepFile(ctx, req.Path, filepath.ToSlash(req.Path), info.Size(), re, false, appendMatch)
		if err != nil && !errors.Is(err, errLimitReached) {
			return nil, err
		}
	} else {
		err = walkFiles(ctx, req.Path, func(fullPath, relSlash string, d fs.DirEntry) error {
			if globFilter != "" {
				matched, matchErr := doublestar.Match(globFilter, relSlash)
				if matchErr != nil || !matched {
					return nil
				}
			}
			fi, statErr := d.Info()
			if statErr != nil {
				return nil
			}
			return scanGrepFile(ctx, fullPath, filepath.ToSlash(fullPath), fi.Size(), re, true, appendMatch)
		})
		if err != nil && !errors.Is(err, errLimitReached) {
			return nil, err
		}
	}

	res := map[string]string{
		"Matches": out.String(),
	}
	if count == 0 {
		res["Note"] = "no matches found"
	} else if truncated {
		res["Truncated"] = "true"
		res["Note"] = fmt.Sprintf("Showing first %d matches (truncated); narrow Path, Regex, or Glob.", count)
	}
	return res, nil
}

func scanGrepFile(
	ctx context.Context,
	fullPath, displayPath string,
	size int64,
	re *regexp.Regexp,
	ignoreUnreadable bool,
	emit func(displayPath string, lineNo int, line string) error,
) error {
	if ignoreUnreadable && size > maxGrepFileBytes {
		return nil
	}
	fd, err := os.Open(fullPath)
	if err != nil {
		if ignoreUnreadable {
			return nil
		}
		return err
	}
	defer fd.Close()

	probe := make([]byte, binaryProbeBytes)
	n, probeErr := io.ReadFull(fd, probe)
	if probeErr != nil && !errors.Is(probeErr, io.EOF) && !errors.Is(probeErr, io.ErrUnexpectedEOF) {
		if ignoreUnreadable {
			return nil
		}
		return probeErr
	}
	if bytes.IndexByte(probe[:n], 0) >= 0 {
		return nil
	}

	br := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(probe[:n]), fd), 64<<10)
	lineNo := 0
	for {
		if lineNo&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		raw, _, ok, lineErr := readBoundedLine(br, maxGrepScanToken)
		if lineErr != nil {
			if ignoreUnreadable {
				return nil
			}
			return lineErr
		}
		if !ok {
			return nil
		}
		lineNo++
		if re.Match(raw) {
			if err := emit(displayPath, lineNo, string(raw)); err != nil {
				return err
			}
		}
	}
}

func truncateGrepText(s string) string {
	s = strings.TrimSuffix(s, "\r")
	if len(s) <= maxGrepLineBytes {
		return s
	}
	trimmed := modeltext.TrimPartialRune([]byte(s[:maxGrepLineBytes]))
	return string(trimmed) + "... [truncated]"
}

type globRequest struct {
	Pattern string `json:"Pattern" jsonschema:"description=Glob pattern to match file paths (supports ** * ? [abc] and brace alternatives)."`
	Root    string `json:"Root,omitempty" jsonschema:"description=Optional directory path to search from. Defaults to the current directory."`
}

func Glob(ctx context.Context, req globRequest) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if req.Pattern == "" {
		return nil, errors.New("`Pattern` cannot be empty")
	}
	if req.Root == "" {
		req.Root = "."
	}
	cleanPattern, err := normalizeGlobPattern(req.Pattern)
	if err != nil {
		return nil, err
	}
	if cleanPattern == "" {
		return nil, errors.New("`Pattern` cannot be empty")
	}

	info, err := os.Stat(req.Root)
	if err != nil {
		return nil, err
	}

	var matches []string
	used := 0
	truncated := false

	collect := func(relSlash string) error {
		if len(matches) >= maxGlobMatches {
			truncated = true
			return errLimitReached
		}
		sepCost := 0
		if len(matches) > 0 {
			sepCost = 2 // `\n`
		}
		cost := sepCost + modeltext.EscapedLen(relSlash)
		if len(matches) > 0 && used+cost > inlineBudget {
			truncated = true
			return errLimitReached
		}
		matches = append(matches, relSlash)
		used += cost
		return nil
	}

	if !info.IsDir() {
		if info.Mode().IsRegular() {
			matched, matchErr := doublestar.Match(cleanPattern, filepath.Base(req.Root))
			if matchErr != nil {
				return nil, fmt.Errorf("invalid glob pattern: %w", matchErr)
			}
			if matched {
				_ = collect(filepath.ToSlash(req.Root))
			}
		}
	} else {
		err = walkFiles(ctx, req.Root, func(fullPath, relSlash string, _ fs.DirEntry) error {
			matched, matchErr := doublestar.Match(cleanPattern, relSlash)
			if matchErr != nil {
				return matchErr
			}
			if !matched {
				return nil
			}
			return collect(filepath.ToSlash(fullPath))
		})
		if err != nil && !errors.Is(err, errLimitReached) {
			return nil, err
		}
	}

	if !truncated {
		slices.Sort(matches)
	}

	res := map[string]string{
		"Matches": strings.Join(matches, "\n"),
	}
	if len(matches) == 0 {
		res["Note"] = "no files matched"
	} else if truncated {
		res["Truncated"] = "true"
		res["Note"] = fmt.Sprintf("Showing first %d matched files (truncated); narrow Pattern or Root.", len(matches))
	}
	return res, nil
}

// GetFileTools 返回内置的核心文件与代码检索工具（WriteFile/ReadFile/EditFile/Grep/Glob）。
func GetFileTools() []tool.Tool {
	return []tool.Tool{
		function.NewFunctionTool(
			WriteFile,
			function.WithName(writeFileToolName),
			function.WithDescription("Create or overwrite (or append to) a file, creating parent directories automatically."),
		),
		function.NewFunctionTool(
			ReadFile,
			function.WithName(readFileToolName),
			function.WithDescription("Read line-numbered text from a file or list a directory's entries. Supports positive 1-based StartLine/EndLine ranges or negative StartLine (e.g. -100) to read the tail from EOF, bounded by the 64KB inline budget."),
		),
		function.NewFunctionTool(
			EditFile,
			function.WithName(editFileToolName),
			function.WithDescription("Replace Old text with New text in a file and return a unified diff. Fails if Old is not found or matches multiple locations unless ReplaceAll is true."),
		),
		function.NewFunctionTool(
			Grep,
			function.WithName(grepToolName),
			function.WithDescription("Search a file or recursively search a directory (skipping .git, node_modules, symlinks, and binary files) with a Go RE2 regex and optional Glob filter, returning up to 200 matching lines as path:line: content."),
		),
		function.NewFunctionTool(
			Glob,
			function.WithName(globToolName),
			function.WithDescription("Find files matching a glob pattern (**, *, ?, [abc], {a,b}; e.g. '**/*.go', '*.md', 'src/**/*.{ts,tsx}'), skipping .git, node_modules, and symlinks, returning up to 200 paths."),
		),
	}
}
