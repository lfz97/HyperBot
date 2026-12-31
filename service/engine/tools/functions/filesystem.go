package functions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"HyperBot/service/engine/tools/modeltext"

	"github.com/otiai10/copy"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const (
	ListDirToolName  string = "list_dir"
	MakeDirToolName  string = "make_dir"
	CopyPathToolName string = "copy_path"
	MovePathToolName string = "move_path"
	GlobToolName     string = "glob"
)

type fileInfo struct {
	Name    string      `json:"Name"`
	Size    int64       `json:"Size"`
	IsDir   bool        `json:"IsDir"`
	Mode    os.FileMode `json:"Mode"`
	ModTime string      `json:"ModTime"`
}

func newFileInfo(info os.FileInfo) fileInfo {
	return fileInfo{
		Name:    info.Name(),
		Size:    info.Size(),
		IsDir:   info.IsDir(),
		Mode:    info.Mode(),
		ModTime: info.ModTime().String(),
	}
}

func (f fileInfo) toStatMap() map[string]string {
	return map[string]string{
		"Name":    f.Name,
		"Size":    strconv.FormatInt(f.Size, 10),
		"IsDir":   strconv.FormatBool(f.IsDir),
		"Mode":    f.Mode.String(),
		"ModTime": f.ModTime,
	}
}

type listDirRequest struct {
	Path string `json:"Path" jsonschema:"description=Path of the directory to list. Defaults to the current directory."`
}

func listDirInDir(_ context.Context, workDir string, req listDirRequest) (map[string]string, error) {
	p := req.Path
	if p == "" {
		p = "."
	}
	files, err := os.ReadDir(resolvePath(workDir, p))
	if err != nil {
		return nil, err
	}
	budget := modeltext.MaxInlineBytes - modeltext.OverheadReserve
	usedBytes := 2 // "[]"
	fileInfos := make([]fileInfo, 0, min(len(files), 256))
	truncated := false
	for _, file := range files {
		info, err := file.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		fi := newFileInfo(info)
		entryBytes, err := json.Marshal(fi)
		if err != nil {
			return nil, err
		}
		// 计入外层 map[string]string 再次 JSON 编码时的转义开销及逗号分隔符
		cost := modeltext.Size(string(entryBytes)) - 2 + 1
		if len(fileInfos) > 0 && usedBytes+cost > budget {
			truncated = true
			break
		}
		fileInfos = append(fileInfos, fi)
		usedBytes += cost
	}
	jsonBytes, err := json.Marshal(fileInfos)
	if err != nil {
		return nil, err
	}
	for modeltext.Size(string(jsonBytes)) > budget && len(fileInfos) > 0 {
		truncated = true
		fileInfos = fileInfos[:len(fileInfos)-1]
		jsonBytes, err = json.Marshal(fileInfos)
		if err != nil {
			return nil, err
		}
	}
	res := map[string]string{
		"Files": string(jsonBytes),
	}
	if truncated {
		res["Truncated"] = "true"
		res["TotalEntries"] = strconv.Itoa(len(files))
		res["Note"] = fmt.Sprintf(
			"Result truncated at the %d-byte inline budget (%d of %d entries shown). Use glob with a narrower regex to filter entries.",
			modeltext.MaxInlineBytes, len(fileInfos), len(files),
		)
	}
	return res, nil
}

type makeDirRequest struct {
	Path    string `json:"Path" jsonschema:"description=Path of the directory to create."`
	Parents bool   `json:"Parents" jsonschema:"description=Create parent directories automatically. Defaults to false."`
}

func makeDirInDir(_ context.Context, workDir string, req makeDirRequest) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` can't be empty!")
	}
	target := resolvePath(workDir, req.Path)
	if req.Parents {
		if err := os.MkdirAll(target, 0755); err != nil {
			return nil, err
		}
	} else {
		if err := os.Mkdir(target, 0755); err != nil {
			return nil, err
		}
	}
	return map[string]string{
		"Created": req.Path,
	}, nil
}

type copyPathRequest struct {
	Src string `json:"Src" jsonschema:"description=Path of the source file or directory."`
	Dst string `json:"Dst" jsonschema:"description=Path of the destination file or directory."`
}

func copyPathInDir(_ context.Context, workDir string, req copyPathRequest) (map[string]string, error) {
	if req.Src == "" || req.Dst == "" {
		return nil, errors.New("`Src` and `Dst` can't be empty!")
	}
	src := resolvePath(workDir, req.Src)
	dst := resolvePath(workDir, req.Dst)
	if src == dst {
		return nil, errors.New("`Src` and `Dst` can't be the same!")
	}
	if _, err := os.Stat(src); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("source path does not exist: %w", err)
		}
		return nil, fmt.Errorf("failed to stat source: %w", err)
	}
	if err := copy.Copy(src, dst); err != nil {
		return nil, fmt.Errorf("failed to copy: %w", err)
	}
	return map[string]string{
		"Copied": fmt.Sprintf("%s → %s", req.Src, req.Dst),
	}, nil
}

type movePathRequest struct {
	OldPath string `json:"OldPath" jsonschema:"description=Original path of the file or directory to move or rename."`
	NewPath string `json:"NewPath" jsonschema:"description=New path of the file or directory."`
}

func moveCrossDevice(oldPath, newPath string) error {
	if _, err := os.Stat(oldPath); err != nil {
		return err
	}
	destDir := filepath.Dir(newPath)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("failed to create destination directory: %w", err)
	}
	stageDir, err := os.MkdirTemp(destDir, ".hyperbot-move-*")
	if err != nil {
		return fmt.Errorf("failed to create staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	staged := filepath.Join(stageDir, filepath.Base(newPath))
	if err := copy.Copy(oldPath, staged); err != nil {
		return fmt.Errorf("failed to copy across devices: %w", err)
	}
	if err := os.RemoveAll(newPath); err != nil {
		return fmt.Errorf("failed to remove existing destination: %w", err)
	}
	if err := os.Rename(staged, newPath); err != nil {
		return fmt.Errorf("failed to finalize cross-device move: %w", err)
	}
	if err := os.RemoveAll(oldPath); err != nil {
		return fmt.Errorf("source was moved but could not be removed: %w", err)
	}
	return nil
}

func movePathInDir(_ context.Context, workDir string, req movePathRequest) (map[string]string, error) {
	if req.OldPath == "" || req.NewPath == "" {
		return nil, errors.New("`OldPath` and `NewPath` can't be empty!")
	}
	oldPath := resolvePath(workDir, req.OldPath)
	newPath := resolvePath(workDir, req.NewPath)
	if oldPath == newPath {
		return nil, errors.New("`OldPath` and `NewPath` can't be the same!")
	}
	if err := os.Rename(oldPath, newPath); err == nil {
		return map[string]string{
			"OldPath": req.OldPath,
			"NewPath": req.NewPath,
		}, nil
	} else if !errors.Is(err, syscall.EXDEV) {
		return nil, err
	}
	if err := moveCrossDevice(oldPath, newPath); err != nil {
		return nil, err
	}
	return map[string]string{
		"OldPath": req.OldPath,
		"NewPath": req.NewPath,
	}, nil
}

type globRequest struct {
	Regex string `json:"Regex" jsonschema:"description=Regular expression matched against file names."`
	Root  string `json:"Root" jsonschema:"description=Path to start searching from. Defaults to the current directory."`
	Depth int    `json:"Depth" jsonschema:"description=Search depth. Defaults to 0 which only covers the same directory; pass -1 for unlimited depth."`
}

type fileSystemConfig struct {
	globSkip func(absPath string) bool
}

// FileSystemOption 配置目录与路径操作工具的可选行为。
type FileSystemOption func(*fileSystemConfig)

// WithGlobSkipFunc 注册 glob 遍历时的路径跳过回调（返回 true 时目录直接 SkipDir、文件忽略）。
func WithGlobSkipFunc(fn func(absPath string) bool) FileSystemOption {
	return func(c *fileSystemConfig) {
		c.globSkip = fn
	}
}

func globInDir(_ context.Context, workDir string, req globRequest, shouldSkip func(string) bool) (map[string]string, error) {
	if req.Depth < -1 {
		return nil, errors.New("`Depth` must be -1 (for unlimited) or a non-negative integer")
	}
	root := req.Root
	if root == "" {
		root = "."
	}
	resolvedRoot := resolvePath(workDir, root)
	if _, err := os.Stat(resolvedRoot); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("path does not exist: %w", err)
		}
		return nil, fmt.Errorf("failed to stat path: %w", err)
	}
	regex_p, err := regexp.Compile(req.Regex)
	if err != nil {
		return nil, fmt.Errorf("invalid regex pattern: %w", err)
	}
	matchedFiles := []string{}
	budget := modeltext.MaxInlineBytes - modeltext.OverheadReserve
	usedBytes := 2 // "[]"
	totalMatches := 0
	truncated := false
	err = filepath.WalkDir(resolvedRoot, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if path == resolvedRoot {
				return walkErr
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if shouldSkip != nil && path != resolvedRoot && shouldSkip(path) {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(resolvedRoot, path)
		if err != nil {
			return err
		}
		if rel != "." {
			depth := len(strings.Split(rel, string(os.PathSeparator))) - 1
			if req.Depth >= 0 && depth > req.Depth {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		if !d.IsDir() && regex_p.MatchString(d.Name()) {
			totalMatches++
			if !truncated {
				entryJSON, mErr := json.Marshal(path)
				if mErr == nil {
					extra := len(entryJSON) + 1
					if usedBytes+extra > budget {
						truncated = true
					} else {
						matchedFiles = append(matchedFiles, path)
						usedBytes += extra
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to walk directory: %w", err)
	}
	jsonBytes, err := json.Marshal(matchedFiles)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal results: %w", err)
	}
	res := map[string]string{
		"Matches": string(jsonBytes),
	}
	if truncated {
		res["Truncated"] = "true"
		res["TotalMatches"] = strconv.Itoa(totalMatches)
		res["Note"] = fmt.Sprintf("Result truncated at the %d-byte inline budget (%d of %d matches shown). Narrow the regex or search a subdirectory.", modeltext.MaxInlineBytes, len(matchedFiles), totalMatches)
	}
	return res, nil
}

// GetFileSystemTools 返回默认工作目录下的目录与路径操作工具列表。
func GetFileSystemTools() []tool.Tool {
	return GetFileSystemToolsInDir("")
}

// GetFileSystemToolsInDir 返回绑定了相对路径工作目录 workDir 的目录与路径操作工具列表。
func GetFileSystemToolsInDir(workDir string, opts ...FileSystemOption) []tool.Tool {
	var cfg fileSystemConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	listDirTool := function.NewFunctionTool(
		func(ctx context.Context, req listDirRequest) (map[string]string, error) {
			return listDirInDir(ctx, workDir, req)
		},
		function.WithName(ListDirToolName),
		function.WithDescription("List the files and subdirectories in the specified directory."),
	)
	makeDirTool := function.NewFunctionTool(
		func(ctx context.Context, req makeDirRequest) (map[string]string, error) {
			return makeDirInDir(ctx, workDir, req)
		},
		function.WithName(MakeDirToolName),
		function.WithDescription("Create a directory, optionally creating parent directories recursively."),
	)
	copyPathTool := function.NewFunctionTool(
		func(ctx context.Context, req copyPathRequest) (map[string]string, error) {
			return copyPathInDir(ctx, workDir, req)
		},
		function.WithName(CopyPathToolName),
		function.WithDescription("Copy a file or directory, including across devices."),
	)
	movePathTool := function.NewFunctionTool(
		func(ctx context.Context, req movePathRequest) (map[string]string, error) {
			return movePathInDir(ctx, workDir, req)
		},
		function.WithName(MovePathToolName),
		function.WithDescription("Move or rename a file or directory, including across devices."),
	)
	globTool := function.NewFunctionTool(
		func(ctx context.Context, req globRequest) (map[string]string, error) {
			return globInDir(ctx, workDir, req, cfg.globSkip)
		},
		function.WithName(GlobToolName),
		function.WithDescription("Search for file names by regular expression, with a configurable root directory and search depth."),
	)
	return []tool.Tool{listDirTool, makeDirTool, copyPathTool, movePathTool, globTool}
}
