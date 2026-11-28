package tokenizer

import (
	"strings"
	"unicode"
)

// Normalize converts full-width ASCII to half-width and lowercases ASCII.
func Normalize(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == 0x3000 { // full-width space
			b.WriteByte(' ')
			continue
		}
		if r >= 0xFF01 && r <= 0xFF5E {
			r = r - 0xFEE0
		}
		if r >= 'A' && r <= 'Z' {
			r = r + ('a' - 'A')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isHan(r rune) bool {
	return unicode.Is(unicode.Han, r)
}

func isASCIIWord(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
}

// TokenizeForIndex produces a whitespace-separated token stream suitable for SQLite FTS5 unicode61.
// It emits:
// - ASCII alphanumeric tokens (preserving full identifiers like pay_callback_log AND sub-parts pay, callback, log)
// - CJK bigrams AND CJK unigrams (so 1-char, 2-char terms like 报销, and multi-char phrases like 司马青衫 all match)
// - Cross-boundary tokens between ASCII and CJK (so B市 matches B市高新区, 5万 matches 5万元)
func TokenizeForIndex(text string) string {
	norm := Normalize(text)
	runes := []rune(norm)
	if len(runes) == 0 {
		return ""
	}

	var out []string
	var lastASCII string

	i := 0
	for i < len(runes) {
		r := runes[i]
		switch {
		case isASCIIWord(r) || r == '_':
			start := i
			for i < len(runes) && (isASCIIWord(runes[i]) || runes[i] == '_') {
				i++
			}
			raw := string(runes[start:i])
			raw = strings.Trim(raw, "_")
			if raw != "" {
				out = append(out, raw)
				if strings.Contains(raw, "_") {
					for _, part := range strings.Split(raw, "_") {
						if part != "" && part != raw {
							out = append(out, part)
						}
					}
				}
				lastASCII = raw
			}
		case isHan(r):
			start := i
			for i < len(runes) && isHan(runes[i]) {
				i++
			}
			seg := runes[start:i]
			// Cross-boundary token with immediately preceding ASCII word (e.g., "b" + "市" => "b市", "5" + "万" => "5万")
			if start > 0 && lastASCII != "" && (isASCIIWord(runes[start-1])) {
				out = append(out, lastASCII+string(seg[0]))
			}
			// Emit CJK bigrams
			for j := 0; j+1 < len(seg); j++ {
				out = append(out, string(seg[j:j+2]))
			}
			// Emit CJK unigrams for single-char queries and fallback
			for j := 0; j < len(seg); j++ {
				out = append(out, string(seg[j]))
			}
			// Cross-boundary token with immediately following ASCII word (e.g., "年" + "b" => "年b")
			if i < len(runes) && isASCIIWord(runes[i]) {
				j := i
				for j < len(runes) && isASCIIWord(runes[j]) {
					j++
				}
				nextASCII := string(runes[i:j])
				if nextASCII != "" {
					out = append(out, string(seg[len(seg)-1])+nextASCII)
				}
			}
			lastASCII = ""
		default:
			lastASCII = ""
			i++
		}
	}

	return strings.Join(out, " ")
}

// BuildFTSQuery converts a user query (supporting spaces as AND and literal "OR" as OR)
// into a safe SQLite FTS5 MATCH expression aligned with TokenizeForIndex.
func BuildFTSQuery(query string) string {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return ""
	}
	// Split by whitespace while preserving uppercase OR operator
	fields := strings.Fields(trimmed)
	var clauses []string
	for _, f := range fields {
		if f == "OR" || f == "|" {
			if len(clauses) > 0 && clauses[len(clauses)-1] != "OR" {
				clauses = append(clauses, "OR")
			}
			continue
		}
		toks := tokenizeQueryTerm(f)
		if len(toks) == 0 {
			continue
		}
		if len(toks) == 1 {
			clauses = append(clauses, quoteFTS(toks[0]))
		} else {
			quoted := make([]string, len(toks))
			for i, t := range toks {
				quoted[i] = quoteFTS(t)
			}
			clauses = append(clauses, "("+strings.Join(quoted, " AND ")+")")
		}
	}
	// Strip trailing OR
	for len(clauses) > 0 && clauses[len(clauses)-1] == "OR" {
		clauses = clauses[:len(clauses)-1]
	}
	if len(clauses) == 0 {
		return ""
	}

	// Join non-OR adjacent clauses with AND
	var finalParts []string
	for i, c := range clauses {
		if i > 0 && c != "OR" && clauses[i-1] != "OR" {
			finalParts = append(finalParts, "AND")
		}
		finalParts = append(finalParts, c)
	}
	return strings.Join(finalParts, " ")
}

func tokenizeQueryTerm(term string) []string {
	norm := Normalize(term)
	runes := []rune(norm)
	var toks []string
	var lastASCII string

	i := 0
	for i < len(runes) {
		r := runes[i]
		switch {
		case isASCIIWord(r) || r == '_':
			start := i
			for i < len(runes) && (isASCIIWord(runes[i]) || runes[i] == '_') {
				i++
			}
			raw := strings.Trim(string(runes[start:i]), "_")
			if raw != "" {
				toks = append(toks, raw)
				lastASCII = raw
			}
		case isHan(r):
			start := i
			for i < len(runes) && isHan(runes[i]) {
				i++
			}
			seg := runes[start:i]
			if start > 0 && lastASCII != "" && isASCIIWord(runes[start-1]) {
				// Use cross-boundary token (e.g., "b市", "5万") so B市 matches B市高新区 precisely
				toks = append(toks, lastASCII+string(seg[0]))
			}
			if len(seg) == 1 {
				if !(start > 0 && lastASCII != "" && isASCIIWord(runes[start-1])) {
					toks = append(toks, string(seg[0]))
				}
			} else {
				for j := 0; j+1 < len(seg); j++ {
					toks = append(toks, string(seg[j:j+2]))
				}
			}
			lastASCII = ""
		default:
			lastASCII = ""
			i++
		}
	}
	return toks
}

func quoteFTS(tok string) string {
	escaped := strings.ReplaceAll(tok, `"`, `""`)
	return `"` + escaped + `"`
}

var autoRecallStopWords = map[string]bool{
	"the": true, "and": true, "for": true, "that": true, "this": true, "with": true, "from": true,
	"what": true, "when": true, "where": true, "how": true, "can": true, "you": true, "please": true,
	"help": true, "about": true, "have": true, "did": true, "was": true, "are": true, "not": true,
	"以前": true, "之前": true, "帮我": true, "一下": true, "是不是": true, "有没有": true, "什么": true,
	"怎么": true, "这个": true, "那个": true, "我们": true, "你们": true, "他们": true, "可以": true,
	"需要": true, "应该": true, "现在": true, "然后": true, "但是": true, "如果": true, "就是": true,
	"好像": true, "具体": true, "忘了": true, "对了": true, "看看": true, "一下吧": true, "吗": true,
	"呢": true, "啊": true, "的": true, "了": true, "吗？": true, "？": true,
}

// ExtractDistinctTokens extracts deduplicated meaningful tokens (ASCII words >= 2 chars + CJK bigrams + cross-boundary tokens)
// from a natural-language user prompt for automatic OR-based BM25 pre-recall.
func ExtractDistinctTokens(prompt string) []string {
	norm := Normalize(prompt)
	runes := []rune(norm)
	seen := make(map[string]bool)
	var toks []string
	add := func(t string) {
		if t == "" || seen[t] || autoRecallStopWords[t] {
			return
		}
		seen[t] = true
		toks = append(toks, t)
	}

	var lastASCII string
	i := 0
	for i < len(runes) {
		r := runes[i]
		switch {
		case isASCIIWord(r) || r == '_':
			start := i
			for i < len(runes) && (isASCIIWord(runes[i]) || runes[i] == '_') {
				i++
			}
			raw := strings.Trim(string(runes[start:i]), "_")
			if len(raw) >= 2 {
				add(raw)
			}
			lastASCII = raw
		case isHan(r):
			start := i
			for i < len(runes) && isHan(runes[i]) {
				i++
			}
			seg := runes[start:i]
			if start > 0 && lastASCII != "" && isASCIIWord(runes[start-1]) {
				add(lastASCII + string(seg[0]))
			}
			for j := 0; j+1 < len(seg); j++ {
				add(string(seg[j : j+2]))
			}
			lastASCII = ""
		default:
			lastASCII = ""
			i++
		}
	}
	if len(toks) > 24 {
		toks = toks[:24]
	}
	return toks
}

// BuildAutoRecallQuery builds an OR-joined FTS5 query from natural language prompt tokens.
func BuildAutoRecallQuery(prompt string) (string, []string) {
	toks := ExtractDistinctTokens(prompt)
	if len(toks) == 0 {
		return "", nil
	}
	parts := make([]string, len(toks))
	for i, t := range toks {
		parts[i] = quoteFTS(t)
	}
	return strings.Join(parts, " OR "), toks
}
