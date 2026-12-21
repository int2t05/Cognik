// Package textutil 处理上下文估算和 UTF-8 文本截断。
package textutil

import "unicode/utf8"

// EstimateTokens 按每四个 ASCII 字符或一个非 ASCII 字符约一个 token 估算。
func EstimateTokens(s string) int {
	units := 0
	for _, r := range s {
		units += tokenUnits(r)
	}
	return (units + 3) / 4
}

// PrefixTokens 返回估算 token 数在指定额度内的最长完整字符前缀。
func PrefixTokens(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if limit >= len(s) {
		return s
	}
	units := limit * 4
	for i, r := range s {
		units -= tokenUnits(r)
		if units < 0 {
			return s[:i]
		}
	}
	return s
}

func tokenUnits(r rune) int {
	if r < utf8.RuneSelf {
		return 1
	}
	return 4
}

// PrefixBytes 在字节上限处向前回退到完整的 UTF-8 字符边界。
func PrefixBytes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if limit >= len(s) {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}
