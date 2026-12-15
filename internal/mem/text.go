package mem

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

var stopWords = func() map[string]struct{} {
	words := strings.Fields("的 了 是 在 和 与 或 也 就 都 而 把 被 到 从 对 给 让 我 你 他 她 它 我们 你们 他们 这个 那个 这些 那些 什么 怎么 怎样 有没有 能不能 可以 需要 一下 人类 现在 之前 以前 上次 那次 时候 事情 东西 请 帮 忙 a an the is are to of and or in for this that it as on be")
	m := make(map[string]struct{}, len(words))
	for _, w := range words {
		m[w] = struct{}{}
	}
	return m
}()

var (
	reExactIdent    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_./:@-]*$`)
	reIdent         = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_./:@-]*`)
	reNumber        = regexp.MustCompile(`[0-9]+`)
	reCamelSplit    = regexp.MustCompile(`([a-z])([A-Z])`)
	reNonAlphaNum   = regexp.MustCompile(`[^A-Za-z0-9]+`)
	reWhitespace    = regexp.MustCompile(`\s+`)
	reCodeFence     = regexp.MustCompile("(?s)(```[^\\r\\n]*\\r?\\n)(.*?)(\\r?\\n```)")
	reDateISO       = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
)

// HashText 返回文本的 SHA-256 十六进制摘要。
func HashText(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// ValidDate 校验 YYYY-MM-DD 格式的合法日期。
func ValidDate(value string) error {
	t, err := time.Parse("2006-01-02", value)
	if err != nil || t.Format("2006-01-02") != value {
		return errors.New("日期必须是有效的 YYYY-MM-DD")
	}
	return nil
}

// Tokenize 对中英混合文本及代码标识符分词，用于 FTS5 索引与检索。
func Tokenize(text string, isQuery bool) []string {
	exact := strings.TrimSpace(text)
	if isQuery && reExactIdent.MatchString(exact) {
		low := strings.ToLower(exact)
		if _, stop := stopWords[low]; stop {
			return nil
		}
		return []string{low}
	}

	normalized := norm.NFKC.String(text)
	var words []string
	addWord := func(w string) {
		w = strings.ToLower(strings.TrimSpace(w))
		if w == "" {
			return
		}
		if _, stop := stopWords[w]; stop {
			return
		}
		words = append(words, w)
	}

	// 提取连续汉字串并生成 2-gram（单字直接保留），兼顾中文召回率与零词典体积。
	var hanRun []rune
	flushHan := func() {
		if len(hanRun) == 0 {
			return
		}
		if len(hanRun) == 1 {
			addWord(string(hanRun))
		} else {
			for i := 0; i < len(hanRun)-1; i++ {
				addWord(string(hanRun[i : i+2]))
			}
		}
		hanRun = hanRun[:0]
	}
	for _, r := range normalized {
		if unicode.Is(unicode.Han, r) {
			hanRun = append(hanRun, r)
		} else {
			flushHan()
		}
	}
	flushHan()

	// 保留复合标识符（路径、下划线、连字符）及拆分后的驼峰词段。
	for _, raw := range reIdent.FindAllString(normalized, -1) {
		term := strings.TrimRight(raw, "./:@-")
		if term == "" {
			continue
		}
		addWord(term)
		camel := reCamelSplit.ReplaceAllString(term, "$1 $2")
		for _, part := range reNonAlphaNum.Split(camel, -1) {
			if part != "" && strings.ToLower(part) != strings.ToLower(term) {
				addWord(part)
			}
		}
	}
	for _, num := range reNumber.FindAllString(normalized, -1) {
		if len(num) >= 2 {
			addWord(num)
		}
	}

	if !isQuery {
		return words
	}
	seen := make(map[string]struct{}, len(words))
	unique := make([]string, 0, min(len(words), 24))
	for _, w := range words {
		if _, ok := seen[w]; ok {
			continue
		}
		seen[w] = struct{}{}
		unique = append(unique, w)
		if len(unique) >= 24 {
			break
		}
	}
	return unique
}

// QueryExpression 将查询词列表拼装为 FTS5 OR 匹配表达式。
func QueryExpression(words []string) string {
	quoted := make([]string, 0, len(words))
	for _, w := range words {
		quoted = append(quoted, `"`+strings.ReplaceAll(w, `"`, `""`)+`"`)
	}
	return strings.Join(quoted, " OR ")
}

// Clip 按字符数截断超长文本，附加截断标记。
func Clip(text string, maxRunes int) string {
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	if maxRunes < 20 {
		if maxRunes <= 0 {
			return ""
		}
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-16]) + "\n[内容截断，请回读原文]"
}

// Brief 折叠空白并按上限生成单行摘要。
func Brief(text string, limit int) string {
	cleaned := strings.TrimSpace(reWhitespace.ReplaceAllString(text, " "))
	runes := []rune(cleaned)
	if len(runes) <= limit {
		return cleaned
	}
	if limit <= 1 {
		return "…"
	}
	return string(runes[:limit-1]) + "…"
}

// Excerpt 围绕查询词首次出现位置生成短摘录。
func Excerpt(text, query string, limit int) string {
	if limit <= 0 {
		limit = 240
	}
	runes := []rune(text)
	lowerRunes := []rune(strings.ToLower(text))
	start := 0
	if strings.TrimSpace(query) != "" {
		lowerStr := string(lowerRunes)
		best := -1
		for _, w := range Tokenize(query, true) {
			if idx := strings.Index(lowerStr, w); idx >= 0 {
				runePos := len([]rune(lowerStr[:idx]))
				if best < 0 || runePos < best {
					best = runePos
				}
			}
		}
		if best > 60 {
			start = best - 60
		}
	}
	prefix := ""
	avail := limit
	if start > 0 {
		prefix = "…"
		avail--
	}
	if start >= len(runes) {
		return ""
	}
	return prefix + Brief(string(runes[start:]), avail)
}

// PlainContent 从字符串或内容块数组中提取纯文本。
func PlainContent(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			txt, ok := m["text"].(string)
			if !ok {
				continue
			}
			switch strings.ToLower(typ) {
			case "text", "input_text", "output_text":
				parts = append(parts, txt)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

// Chunks 按固定字符数切分正文分片。
func Chunks(text string, size int) []string {
	if size <= 0 {
		size = 6000
	}
	runes := []rune(text)
	if len(runes) == 0 {
		return []string{""}
	}
	out := make([]string, 0, (len(runes)+size-1)/size)
	for start := 0; start < len(runes); start += size {
		end := min(len(runes), start+size)
		out = append(out, string(runes[start:end]))
	}
	return out
}

// ArgChunk 表示按词边界切分后的工具参数分片。
type ArgChunk struct {
	Text   string
	Offset int
}

func isWordRune(r rune) bool {
	if unicode.IsLetter(r) || unicode.IsNumber(r) {
		return true
	}
	switch r {
	case '_', '.', '/', ':', '@', '-':
		return true
	}
	return false
}

// ArgumentChunks 按词/标识符边界切分工具参数文本，避免分页截断标识符。
func ArgumentChunks(text string, size int) []ArgChunk {
	if size <= 0 {
		size = 6000
	}
	runes := []rune(text)
	var out []ArgChunk
	for start := 0; start < len(runes); {
		end := min(len(runes), start+size)
		for end < len(runes) && isWordRune(runes[end-1]) && isWordRune(runes[end]) {
			end++
		}
		out = append(out, ArgChunk{Text: string(runes[start:end]), Offset: start})
		start = end
	}
	return out
}

// ArgField 表示递归展开后的单个工具参数字段。
type ArgField struct {
	Path string
	Text string
}

// ArgumentFields 将嵌套 JSON 参数按 JSON Pointer 风格展平为字符串字段列表。
func ArgumentFields(value any) []ArgField {
	var out []ArgField
	var walk func(v any, path string)
	walk = func(v any, path string) {
		switch x := v.(type) {
		case nil:
			return
		case map[string]any:
			keys := make([]string, 0, len(x))
			for k := range x {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				esc := strings.ReplaceAll(strings.ReplaceAll(k, "~", "~0"), "/", "~1")
				walk(x[k], path+"/"+esc)
			}
		case []any:
			for i, item := range x {
				walk(item, fmt.Sprintf("%s/%d", path, i))
			}
		default:
			text := fmt.Sprint(x)
			if text != "" {
				p := path
				if p == "" {
					p = "/"
				}
				out = append(out, ArgField{Path: p, Text: text})
			}
		}
	}
	walk(value, "")
	return out
}

// PageResult 表示正文分页读取结果。
type PageResult struct {
	Offset     int    `json:"offset"`               // 本页起始字符偏移
	Text       string `json:"text"`                 // 本页正文内容
	NextOffset *int   `json:"nextOffset,omitempty"` // 下一页偏移（为空表示已到末尾）
}

// TextPage 按偏移或关键词定位读取指定字符窗口的正文。
func TextPage(text, query string, offset, maxChars int) (PageResult, error) {
	if offset < 0 {
		return PageResult{}, errors.New("offset 必须为非负整数")
	}
	if maxChars < 1 || maxChars > 12000 {
		return PageResult{}, errors.New("maxChars 必须为 1–12000")
	}
	runes := []rune(text)
	boundedOffset := min(offset, len(runes))
	start := boundedOffset
	if strings.TrimSpace(query) != "" {
		tail := strings.ToLower(string(runes[boundedOffset:]))
		qLower := strings.ToLower(strings.TrimSpace(query))
		best := -1
		if idx := strings.Index(tail, qLower); idx >= 0 {
			best = boundedOffset + len([]rune(tail[:idx]))
		} else {
			for _, w := range Tokenize(query, true) {
				if idx := strings.Index(tail, w); idx >= 0 {
					pos := boundedOffset + len([]rune(tail[:idx]))
					if best < 0 || pos < best {
						best = pos
					}
				}
			}
		}
		if best < 0 {
			return PageResult{}, errors.New("此正文未找到关键词；可不传 query，按 offset 分段读取")
		}
		lead := min(120, maxChars/4)
		start = max(boundedOffset, best-lead)
	}
	end := min(len(runes), start+maxChars)
	res := PageResult{
		Offset: start,
		Text:   string(runes[start:end]),
	}
	if end < len(runes) {
		n := end
		res.NextOffset = &n
	}
	return res, nil
}

// FoldLongCode 折叠超长围栏代码块与工具大段写入内容，保留首尾及关键词上下文。
func FoldLongCode(text, query string, isTool bool) string {
	const (
		maxLines = 16
		keepHead = 3
		keepTail = 3
	)
	if text == "" {
		return text
	}
	queryTerms := Tokenize(query, true)
	shouldPreserve := func(line string) bool {
		if len(queryTerms) == 0 {
			return false
		}
		low := strings.ToLower(line)
		for _, t := range queryTerms {
			if strings.Contains(low, t) {
				return true
			}
		}
		return false
	}
	foldLines := func(lines []string, label string) string {
		if len(lines) <= maxLines {
			return strings.Join(lines, "\n")
		}
		keep := make([]bool, len(lines))
		if len(queryTerms) > 0 {
			for idx, line := range lines {
				if shouldPreserve(line) {
					for i := max(0, idx-2); i <= min(len(lines)-1, idx+2); i++ {
						keep[i] = true
					}
				}
			}
		}
		for i := 0; i < min(keepHead, len(lines)); i++ {
			keep[i] = true
		}
		for i := max(0, len(lines)-keepTail); i < len(lines); i++ {
			keep[i] = true
		}
		var out []string
		inFold := false
		foldCount := 0
		for i, line := range lines {
			if keep[i] {
				if inFold {
					out = append(out, fmt.Sprintf("[... %s折叠：已省略 %d 行 ...]", label, foldCount))
					inFold = false
					foldCount = 0
				}
				out = append(out, line)
			} else {
				inFold = true
				foldCount++
			}
		}
		if inFold {
			out = append(out, fmt.Sprintf("[... %s折叠：已省略 %d 行 ...]", label, foldCount))
		}
		return strings.Join(out, "\n")
	}

	hasFences := false
	folded := reCodeFence.ReplaceAllStringFunc(text, func(match string) string {
		hasFences = true
		parts := reCodeFence.FindStringSubmatch(match)
		if len(parts) != 4 {
			return match
		}
		lines := strings.Split(strings.ReplaceAll(parts[2], "\r\n", "\n"), "\n")
		if len(lines) <= maxLines {
			return match
		}
		return parts[1] + foldLines(lines, "代码块") + parts[3]
	})

	if !hasFences && isTool {
		lines := strings.Split(strings.ReplaceAll(folded, "\r\n", "\n"), "\n")
		if len(lines) > maxLines {
			folded = foldLines(lines, "写入内容")
		}
	}
	return folded
}
