// Package modeltext 提供面向模型内联预算的文本度量与 UTF-8 边界整形。
package modeltext

import (
	"encoding/json"
	"unicode/utf8"
)

// MaxInlineBytes 单次内联给模型的 JSON 序列化体量上限（64 KB）。
const MaxInlineBytes = 64 << 10

// Size 返回 s 经 JSON 序列化后的字节数（含引号及控制字符/非法 UTF-8 的转义膨胀）。
func Size(s string) int {
	b, _ := json.Marshal(s)
	return len(b)
}

// TrimPartialRune 裁掉字节切片末尾被截断的不完整 UTF-8 字符。
func TrimPartialRune(b []byte) []byte {
	// UTF-8 单字符最长 4 字节，最多回退 4 字节即可定位末字符起点
	for i := len(b) - 1; i >= 0 && i >= len(b)-4; i-- {
		if !utf8.RuneStart(b[i]) {
			continue
		}
		if !utf8.Valid(b[i:]) {
			return b[:i]
		}
		return b
	}
	return b
}
