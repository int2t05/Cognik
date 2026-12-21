package rag

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 明确引用的中文短语或独立输入的短词才走字对索引，避免拆解普通问句。
var quotedHan = regexp.MustCompile("“(\\p{Han}{2,32})”|「(\\p{Han}{2,32})」|\"(\\p{Han}{2,32})\"")

func hanPhrases(query string) []string {
	query = strings.TrimSpace(query)
	if n := utf8.RuneCountInString(query); n >= 2 && n <= 12 && strings.IndexFunc(query, func(r rune) bool { return !unicode.Is(unicode.Han, r) }) < 0 {
		return []string{query}
	}
	if !strings.ContainsAny(query, "“「\"") {
		return nil
	}
	matches := quotedHan.FindAllString(query, 8)
	for i, m := range matches {
		matches[i] = strings.Trim(m, "“”「」\"")
	}
	return matches
}

// 相邻汉字编码成一个整数。删除时从旧正文重新生成键，避免保存第二份正向索引。
func eachHanPair(text string, visit func(uint64)) {
	var prev rune
	for _, r := range text {
		if !unicode.Is(unicode.Han, r) {
			prev = 0
			continue
		}
		if prev != 0 {
			visit(uint64(prev)<<32 | uint64(r))
		}
		prev = r
	}
}

func (idx *BM25Index) updatePairs(doc BM25Document, add bool) {
	visit := func(key uint64) {
		ids := idx.pairs[key]
		if add {
			if ids == nil {
				ids = make(map[int64]struct{})
				idx.pairs[key] = ids
			}
			ids[doc.ChunkID] = struct{}{}
		} else {
			delete(ids, doc.ChunkID)
			if len(ids) == 0 {
				delete(idx.pairs, key)
			}
		}
	}
	eachHanPair(doc.Title, visit)
	eachHanPair(doc.Content, visit)
}

// 从最稀有字对定位候选，再按原文验证顺序、连续性和标点。
func (idx *BM25Index) boostPhrases(scores map[int64]float64, phrases []string) {
	if len(phrases) == 0 {
		return
	}
	var highest float64
	for _, score := range scores {
		highest = max(highest, score)
	}
	for _, phrase := range phrases {
		var candidates map[int64]struct{}
		least := len(idx.docMeta) + 1
		eachHanPair(phrase, func(key uint64) {
			if ids := idx.pairs[key]; len(ids) < least {
				candidates = ids
				least = len(ids)
			}
		})
		for id := range candidates {
			doc := idx.docMeta[id]
			if strings.Contains(doc.Title, phrase) || strings.Contains(doc.Content, phrase) {
				scores[id] += highest + 1
			}
		}
	}
}
