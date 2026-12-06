package functionTools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/otiai10/copy"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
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

// fileInfo 是 list_dir 返回的单条目录项信息
type fileInfo struct {
	Name     string      `json:"Name"`
	Size     int64       `json:"Size"`
	IsDir    bool        `json:"IsDir"`
	Mode     os.FileMode `json:"Mode"`
	ModeTime string      `json:"ModTime"`
}

// ListDir 列出指定目录下的文件和子目录
func ListDir(ctx context.Context, req struct {
	Path string `json:"Path" jsonschema:"description=Path of the directory to list. Defaults to the current directory."`
}) (map[string]string, error) {
	if req.Path == "" {
		req.Path = "."
	}
	files, err := os.ReadDir(req.Path)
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

// MakeDir 创建目录
func MakeDir(ctx context.Context, req struct {
	Path    string `json:"Path" jsonschema:"description=Path of the directory to create."`
	Parents bool   `json:"Parents" jsonschema:"description=Create parent directories automatically. Defaults to false."`
}) (map[string]string, error) {
	if req.Path == "" {
		return nil, errors.New("`Path` can't be empty!")
	}
	if req.Parents {
		err := os.MkdirAll(req.Path, 0755)
		if err != nil {
			return nil, err
		}
	} else {
		err := os.Mkdir(req.Path, 0755)
		if err != nil {
			return nil, err
		}
	}
	return map[string]string{
		"Created": req.Path,
	}, nil
}

// CopyPath 复制文件或目录
func CopyPath(ctx context.Context, req struct {
	Src string `json:"Src" jsonschema:"description=Path of the source file or directory."`
	Dst string `json:"Dst" jsonschema:"description=Path of the destination file or directory."`
}) (map[string]string, error) {
	if req.Src == "" || req.Dst == "" {
		return nil, errors.New("`Src` and `Dst` can't be empty!")
	}
	if req.Src == req.Dst {
		return nil, errors.New("`Src` and `Dst` can't be the same!")
	}
	if _, err := os.Stat(req.Src); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("source path does not exist: %w", err)
		}
		return nil, fmt.Errorf("failed to stat source: %w", err)
	}
	if err := copy.Copy(req.Src, req.Dst); err != nil {
		return nil, fmt.Errorf("failed to copy: %w", err)
	}
	return map[string]string{
		"Copied": fmt.Sprintf("%s → %s", req.Src, req.Dst),
	}, nil
}

// MovePath 移动或重命名文件或目录
func MovePath(ctx context.Context, req struct {
	OldPath string `json:"OldPath" jsonschema:"description=Original path of the file or directory to move or rename."`
	NewPath string `json:"NewPath" jsonschema:"description=New path of the file or directory."`
}) (map[string]string, error) {
	if req.OldPath == "" || req.NewPath == "" {
		return nil, errors.New("`OldPath` and `NewPath` can't be empty!")
	}
	if req.OldPath == req.NewPath {
		return nil, errors.New("`OldPath` and `NewPath` can't be the same!")
	}
	// 同设备直接重命名
	if err := os.Rename(req.OldPath, req.NewPath); err == nil {
		return map[string]string{
			"OldPath": req.OldPath,
			"NewPath": req.NewPath,
		}, nil
	} else if !errors.Is(err, syscall.EXDEV) {
		return nil, err
	}
	// 跨设备移动：先删目标（避免合并），复制源，再删源
	if err := os.RemoveAll(req.NewPath); err != nil {
		return nil, fmt.Errorf("failed to remove existing destination: %w", err)
	}
	if err := copy.Copy(req.OldPath, req.NewPath); err != nil {
		return nil, fmt.Errorf("failed to copy across devices: %w", err)
	}
	if err := os.RemoveAll(req.OldPath); err != nil {
		return nil, fmt.Errorf("source was moved but could not be removed: %w", err)
	}
	return map[string]string{
		"Moved": fmt.Sprintf("%s → %s", req.OldPath, req.NewPath),
	}, nil
}

func Glob(ctx context.Context, req struct {
	Regex string `json:"Regex" jsonschema:"description=Regular expression matched against file names."`
	Root  string `json:"Root" jsonschema:"description=Path to start searching from. Defaults to the current directory."`
	Depth int    `json:"Depth" jsonschema:"description=Search depth. Defaults to 0 which only covers the same directory; pass -1 for unlimited depth."`
}) (map[string]string, error) {
	if req.Depth < -1 {
		return nil, errors.New("`Depth` must be -1 (for unlimited) or a non-negative integer")
	}
	if req.Root == "" {
		req.Root = "."
	}
	_, err := os.Stat(req.Root)
	if err != nil {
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
	err = filepath.WalkDir(req.Root, func(path string, d os.DirEntry, err error) error {
		rel, err := filepath.Rel(req.Root, path)
		if err != nil {
			return err
		}
		if rel != "." {
			// 深度 = 相对路径中用分隔符分隔的组件数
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

// 获取文件系统相关工具集合
func GetFileSystemTools() []tool.Tool {
	listDirTool := function.NewFunctionTool(
		ListDir,
		function.WithName(listDirToolName),
		function.WithDescription("List the files and subdirectories in the specified directory."),
	)
	makeDirTool := function.NewFunctionTool(
		MakeDir,
		function.WithName(makeDirToolName),
		function.WithDescription("Create a directory, optionally creating parent directories recursively."),
	)
	copyPathTool := function.NewFunctionTool(
		CopyPath,
		function.WithName(copyPathToolName),
		function.WithDescription("Copy a file or directory, including across devices."),
	)
	movePathTool := function.NewFunctionTool(
		MovePath,
		function.WithName(movePathToolName),
		function.WithDescription("Move or rename a file or directory, including across devices."),
	)
	globTool := function.NewFunctionTool(
		Glob,
		function.WithName(globToolName),
		function.WithDescription("Search for file names by regular expression, with a configurable root directory and search depth."),
	)
	return []tool.Tool{listDirTool, makeDirTool, copyPathTool, movePathTool, globTool}
}
