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

// normalizeWidthOnly converts full-width ASCII to half-width while preserving ASCII case
// so CamelCase boundaries (e.g. BMSStack, PageResult) can be split before lowercasing.
func normalizeWidthOnly(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == 0x3000 {
			b.WriteByte(' ')
			continue
		}
		if r >= 0xFF01 && r <= 0xFF5E {
			r = r - 0xFEE0
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isHan(r rune) bool {
	return unicode.Is(unicode.Han, r)
}

func isASCIIUpper(r rune) bool {
	return r >= 'A' && r <= 'Z'
}

func isASCIILower(r rune) bool {
	return r >= 'a' && r <= 'z'
}

func isASCIIWord(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func isPureASCIIAlnum(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

// splitCamelCase splits identifiers like "BMSStack" -> ["BMS", "Stack"], "PageResult" -> ["Page", "Result"].
func splitCamelCase(s string) []string {
	runes := []rune(s)
	if len(runes) <= 1 {
		return nil
	}
	var parts []string
	start := 0
	for i := 1; i < len(runes); i++ {
		prev := runes[i-1]
		curr := runes[i]
		var next rune
		if i+1 < len(runes) {
			next = runes[i+1]
		}
		// Split on lower->Upper ("camelCase") OR Upper->Upper+lower ("BMSStack" before 'S')
		if (isASCIILower(prev) && isASCIIUpper(curr)) ||
			(isASCIIUpper(prev) && isASCIIUpper(curr) && isASCIILower(next)) {
			if i > start {
				parts = append(parts, string(runes[start:i]))
				start = i
			}
		}
	}
	if start > 0 && start < len(runes) {
		parts = append(parts, string(runes[start:]))
	}
	return parts
}

// TokenizeForIndex produces a whitespace-separated token stream suitable for SQLite FTS5 unicode61.
// It emits:
// - ASCII alphanumeric tokens (preserving full identifiers, snake_case parts, AND CamelCase parts like BMSStack -> bms, stack)
// - CJK bigrams AND CJK unigrams (so 1-char, 2-char terms like 报销, and multi-char phrases like 司马青衫 all match)
// - Cross-boundary tokens between ASCII and CJK (so B市 matches B市高新区, 5万 matches 5万元)
func TokenizeForIndex(text string) string {
	norm := normalizeWidthOnly(text)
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
			rawOrig := strings.Trim(string(runes[start:i]), "_")
			raw := strings.ToLower(rawOrig)
			if raw != "" {
				emitted := map[string]bool{raw: true}
				out = append(out, raw)
				for _, segOrig := range strings.Split(rawOrig, "_") {
					if segOrig == "" {
						continue
					}
					segLow := strings.ToLower(segOrig)
					if !emitted[segLow] {
						emitted[segLow] = true
						out = append(out, segLow)
					}
					for _, cp := range splitCamelCase(segOrig) {
						cpLow := strings.ToLower(cp)
						if cpLow != "" && !emitted[cpLow] {
							emitted[cpLow] = true
							out = append(out, cpLow)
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
				nextASCII := strings.ToLower(string(runes[i:j]))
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

// BuildFTSQuery converts a user query into an FTS5 MATCH expression with smart ASCII prefix expansion
// (so abbreviations like MPP match mppt/mppt_power while boosting exact hits).
func BuildFTSQuery(query string) string {
	return BuildFTSQueryWithOptions(query, false)
}

// BuildFTSQueryWithOptions converts a user query (supporting spaces as AND, literal "OR" as OR,
// and explicit trailing "*" prefix wildcards) into a safe SQLite FTS5 MATCH expression.
// When exact is false, pure ASCII tokens of length >= 3 automatically expand to ("tok" OR "tok"*).
func BuildFTSQueryWithOptions(query string, exact bool) string {
	return BuildFTSQueryWithAliases(query, exact, nil)
}

// BuildFTSQueryWithAliases expands any query term matching a synonym group in aliases into an OR group.
func BuildFTSQueryWithAliases(query string, exact bool, aliases map[string][]string) string {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return ""
	}
	fields := strings.Fields(trimmed)
	var clauses []string
	for _, f := range fields {
		if f == "OR" || f == "|" {
			if len(clauses) > 0 && clauses[len(clauses)-1] != "OR" {
				clauses = append(clauses, "OR")
			}
			continue
		}
		explicitPrefix := strings.HasSuffix(f, "*")
		cleanField := strings.TrimRight(f, "*")

		// Expand synonyms if cleanField matches an alias group (case-insensitive)
		var expandedTerms []string
		if !exact && len(aliases) > 0 {
			if group, ok := aliases[strings.ToLower(cleanField)]; ok && len(group) > 1 {
				expandedTerms = group
			}
		}
		if len(expandedTerms) == 0 {
			expandedTerms = []string{cleanField}
		}

		var termClauses []string
		for idx, term := range expandedTerms {
			usePrefix := explicitPrefix && idx == 0
			if c := buildSingleTermFTS(term, usePrefix, exact); c != "" {
				termClauses = append(termClauses, c)
			}
		}
		if len(termClauses) == 0 {
			continue
		}
		if len(termClauses) == 1 {
			clauses = append(clauses, termClauses[0])
		} else {
			clauses = append(clauses, "("+strings.Join(termClauses, " OR ")+")")
		}
	}
	for len(clauses) > 0 && clauses[len(clauses)-1] == "OR" {
		clauses = clauses[:len(clauses)-1]
	}
	if len(clauses) == 0 {
		return ""
	}

	var finalParts []string
	for i, c := range clauses {
		if i > 0 && c != "OR" && clauses[i-1] != "OR" {
			finalParts = append(finalParts, "AND")
		}
		finalParts = append(finalParts, c)
	}
	return strings.Join(finalParts, " ")
}

func buildSingleTermFTS(cleanField string, explicitPrefix, exact bool) string {
	toks := tokenizeQueryTerm(cleanField)
	if len(toks) == 0 {
		return ""
	}
	exprs := make([]string, len(toks))
	for i, t := range toks {
		isLast := i == len(toks)-1
		if explicitPrefix && isLast && isPureASCIIAlnum(t) {
			exprs[i] = quoteFTS(t) + "*"
		} else if !exact && len(t) >= 3 && isPureASCIIAlnum(t) {
			// Boost exact word hits while also matching prefix extensions (e.g. MPP -> mppt, BMS -> bmsstack)
			exprs[i] = "(" + quoteFTS(t) + " OR " + quoteFTS(t) + "*)"
		} else {
			exprs[i] = quoteFTS(t)
		}
	}
	if len(exprs) == 1 {
		return exprs[0]
	}
	return "(" + strings.Join(exprs, " AND ") + ")"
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
	return BuildAutoRecallQueryWithAliases(prompt, nil)
}

// BuildAutoRecallQueryWithAliases expands any prompt substrings matching aliases.yaml synonym groups.
func BuildAutoRecallQueryWithAliases(prompt string, aliases map[string][]string) (string, []string) {
	toks := ExtractDistinctTokens(prompt)
	seen := make(map[string]bool, len(toks))
	for _, t := range toks {
		seen[t] = true
	}

	// Expand alias terms found in prompt (supports multi-char CJK aliases like "老破小" -> "房产", "买房")
	if len(aliases) > 0 {
		normPrompt := Normalize(prompt)
		for key, group := range aliases {
			if key != "" && strings.Contains(normPrompt, key) {
				for _, syn := range group {
					for _, st := range ExtractDistinctTokens(syn) {
						if !seen[st] {
							seen[st] = true
							toks = append(toks, st)
						}
					}
				}
			}
		}
	}

	if len(toks) == 0 {
		return "", nil
	}
	if len(toks) > 36 {
		toks = toks[:36]
	}
	parts := make([]string, len(toks))
	for i, t := range toks {
		if len(t) >= 3 && isPureASCIIAlnum(t) {
			parts[i] = "(" + quoteFTS(t) + " OR " + quoteFTS(t) + "*)"
		} else {
			parts[i] = quoteFTS(t)
		}
	}
	return strings.Join(parts, " OR "), toks
}
