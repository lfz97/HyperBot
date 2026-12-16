package functionTools

import "path/filepath"

// resolvePath 将相对路径解析到工作目录 workDir 下；绝对路径或空 workDir 原样返回。
func resolvePath(workDir, p string) string {
	if workDir == "" || p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(workDir, p)
}
