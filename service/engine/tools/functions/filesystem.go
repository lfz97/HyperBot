package functionTools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/otiai10/copy"
	"trpc.group/trpc-go/trpc-agent-go/tool"
	"trpc.group/trpc-go/trpc-agent-go/tool/function"
)

const (
	listDirToolName  string = "list_dir"
	makeDirToolName  string = "make_dir"
	copyPathToolName string = "copy_path"
	movePathToolName string = "move_path"
	globToolName     string = "glob"
)

type fileInfo struct {
	Name     string      `json:"Name"`
	Size     int64       `json:"Size"`
	IsDir    bool        `json:"IsDir"`
	Mode     os.FileMode `json:"Mode"`
	ModeTime string      `json:"ModTime"`
}

type listDirRequest struct {
	Path string `json:"Path" jsonschema:"description=Path of the directory to list. Defaults to the current directory."`
}

// ListDir 列出指定目录下的文件和子目录。
func ListDir(ctx context.Context, req listDirRequest) (map[string]string, error) {
	return listDirInDir(ctx, "", req)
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
	fileInfos := make([]fileInfo, 0, len(files))
	for _, file := range files {
		info, err := file.Info()
		if err != nil {
			return nil, err
		}
		f := fileInfo{
			Name:     info.Name(),
			Size:     info.Size(),
			IsDir:    info.IsDir(),
			Mode:     info.Mode(),
			ModeTime: info.ModTime().String(),
		}
		fileInfos = append(fileInfos, f)
	}
	jsonBytes, err := json.Marshal(fileInfos)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"Files": string(jsonBytes),
	}, nil
}

type makeDirRequest struct {
	Path    string `json:"Path" jsonschema:"description=Path of the directory to create."`
	Parents bool   `json:"Parents" jsonschema:"description=Create parent directories automatically. Defaults to false."`
}

// MakeDir 创建目录。
func MakeDir(ctx context.Context, req makeDirRequest) (map[string]string, error) {
	return makeDirInDir(ctx, "", req)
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

// CopyPath 复制文件或目录。
func CopyPath(ctx context.Context, req copyPathRequest) (map[string]string, error) {
	return copyPathInDir(ctx, "", req)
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

// MovePath 移动或重命名文件或目录。
func MovePath(ctx context.Context, req movePathRequest) (map[string]string, error) {
	return movePathInDir(ctx, "", req)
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
	// 跨设备回退：先删目标避免目录合并，复制后再删源
	if err := os.RemoveAll(newPath); err != nil {
		return nil, fmt.Errorf("failed to remove existing destination: %w", err)
	}
	if err := copy.Copy(oldPath, newPath); err != nil {
		return nil, fmt.Errorf("failed to copy across devices: %w", err)
	}
	if err := os.RemoveAll(oldPath); err != nil {
		return nil, fmt.Errorf("source was moved but could not be removed: %w", err)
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

func Glob(ctx context.Context, req globRequest) (map[string]string, error) {
	return globInDir(ctx, "", req)
}

func globInDir(_ context.Context, workDir string, req globRequest) (map[string]string, error) {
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
	mathesFiles := []string{}
	err = filepath.WalkDir(resolvedRoot, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(resolvedRoot, path)
		if err != nil {
			return err
		}
		if rel != "." {
			depth := len(strings.Split(rel, string(os.PathSeparator))) - 1
			if depth > req.Depth && req.Depth >= 0 {
				return filepath.SkipDir
			}
		}
		if !d.IsDir() {
			if regex_p.MatchString(d.Name()) {
				mathesFiles = append(mathesFiles, path)
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to walk directory: %w", err)
	}
	jsonBytes, err := json.Marshal(mathesFiles)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal results: %w", err)
	}
	return map[string]string{
		"Matches": string(jsonBytes),
	}, nil
}

// GetFileSystemTools 返回默认工作目录下的目录与路径操作工具列表。
func GetFileSystemTools() []tool.Tool {
	return GetFileSystemToolsInDir("")
}

// GetFileSystemToolsInDir 返回绑定了相对路径工作目录 workDir 的目录与路径操作工具列表。
func GetFileSystemToolsInDir(workDir string) []tool.Tool {
	listDirTool := function.NewFunctionTool(
		func(ctx context.Context, req listDirRequest) (map[string]string, error) {
			return listDirInDir(ctx, workDir, req)
		},
		function.WithName(listDirToolName),
		function.WithDescription("List the files and subdirectories in the specified directory."),
	)
	makeDirTool := function.NewFunctionTool(
		func(ctx context.Context, req makeDirRequest) (map[string]string, error) {
			return makeDirInDir(ctx, workDir, req)
		},
		function.WithName(makeDirToolName),
		function.WithDescription("Create a directory, optionally creating parent directories recursively."),
	)
	copyPathTool := function.NewFunctionTool(
		func(ctx context.Context, req copyPathRequest) (map[string]string, error) {
			return copyPathInDir(ctx, workDir, req)
		},
		function.WithName(copyPathToolName),
		function.WithDescription("Copy a file or directory, including across devices."),
	)
	movePathTool := function.NewFunctionTool(
		func(ctx context.Context, req movePathRequest) (map[string]string, error) {
			return movePathInDir(ctx, workDir, req)
		},
		function.WithName(movePathToolName),
		function.WithDescription("Move or rename a file or directory, including across devices."),
	)
	globTool := function.NewFunctionTool(
		func(ctx context.Context, req globRequest) (map[string]string, error) {
			return globInDir(ctx, workDir, req)
		},
		function.WithName(globToolName),
		function.WithDescription("Search for file names by regular expression, with a configurable root directory and search depth."),
	)
	return []tool.Tool{listDirTool, makeDirTool, copyPathTool, movePathTool, globTool}
}
