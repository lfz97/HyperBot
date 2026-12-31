package adapter

import (
	"os"
	"regexp"
	"strings"
)

var envVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ResolveSecret 解析配置中的密钥值：支持字面量或 `${ENV_NAME}` 环境变量引用。
func ResolveSecret(raw string) string {
	s := strings.TrimSpace(raw)
	if IsSecretEnvRef(s) {
		return strings.TrimSpace(os.Getenv(s[2 : len(s)-1]))
	}
	return s
}

// IsSecretEnvRef 判断字符串是否为合法的 `${ENV_NAME}` 环境变量引用形式。
func IsSecretEnvRef(raw string) bool {
	s := strings.TrimSpace(raw)
	return strings.HasPrefix(s, "${") && strings.HasSuffix(s, "}") && envVarNamePattern.MatchString(s[2:len(s)-1])
}
