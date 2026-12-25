package functions

import "path/filepath"

// ResolvePath 将相对路径解析到工作目录 workDir 下；绝对路径或空 workDir 原样返回。
func ResolvePath(workDir, p string) string {
	if workDir == "" || p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(workDir, p)
}

// resolvePath 为包内便捷别名，调用 ResolvePath。
func resolvePath(workDir, p string) string {
	return ResolvePath(workDir, p)
}
