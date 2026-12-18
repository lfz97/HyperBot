// Package modeltext 提供面向模型内联预算的文本度量与 UTF-8 边界整形。
package modeltext

import (
	"encoding/json"
	"unicode/utf8"
)

// MaxInlineBytes 单次内联给模型的 JSON 序列化体量上限（64 KB）。
const MaxInlineBytes = 64 << 10

// OverheadReserve 为外层 JSON 键名与元字段预留的开销字节数。
const OverheadReserve = 512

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

// TrimPartialRuneNonEmpty 对非空切片执行 TrimPartialRune；若裁剪后为空（如纯二进制小窗口）则原样返回以防分页卡死。
func TrimPartialRuneNonEmpty(b []byte) []byte {
	trimmed := TrimPartialRune(b)
	if len(trimmed) == 0 && len(b) > 0 {
		return b
	}
	return trimmed
}

// ShrinkToBudget 按折半策略将 raw 收缩到 JSON 序列化后不超过 budget 的前缀（带固定 prefix），并对齐 UTF-8 边界。
func ShrinkToBudget(prefix string, raw []byte, budget int) string {
	if len(raw) == 0 {
		return prefix
	}
	capBytes := len(raw)
	for capBytes > 0 {
		capBytes /= 2
		trimmed := TrimPartialRuneNonEmpty(raw[:capBytes])
		candidate := prefix + string(trimmed)
		if Size(candidate) <= budget || capBytes <= 1 {
			return candidate
		}
	}
	return prefix
}
