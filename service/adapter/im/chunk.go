package im

import "strings"

// SplitTextChunks 按最大 rune 数将文本拆分为多段，尽量在后半段的换行符处切分。
func SplitTextChunks(text string, maxRunes int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	runes := []rune(text)
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return []string{text}
	}
	var chunks []string
	remaining := runes
	for len(remaining) > 0 {
		if len(remaining) <= maxRunes {
			if part := strings.TrimSpace(string(remaining)); part != "" {
				chunks = append(chunks, part)
			}
			break
		}
		cut := maxRunes
		for i := maxRunes - 1; i >= maxRunes/2; i-- {
			if remaining[i] == '\n' {
				cut = i + 1
				break
			}
		}
		if part := strings.TrimSpace(string(remaining[:cut])); part != "" {
			chunks = append(chunks, part)
		}
		remaining = remaining[cut:]
	}
	return chunks
}
