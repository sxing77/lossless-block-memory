package cli

import (
	"fmt"
	"strconv"
	"strings"
)

// parseLineRange parses 1-indexed inclusive ranges: "10-30", "10-", "-30", or "15".
func parseLineRange(spec string, totalLines int) (int, int, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" || totalLines <= 0 {
		return 1, totalLines, nil
	}
	if !strings.Contains(spec, "-") {
		n, err := strconv.Atoi(spec)
		if err != nil || n <= 0 {
			return 0, 0, fmt.Errorf("invalid --lines %q (expected e.g. 10-30, 50-, -20, or 15)", spec)
		}
		if n > totalLines {
			return totalLines + 1, totalLines, nil
		}
		return n, n, nil
	}
	parts := strings.SplitN(spec, "-", 2)
	start := 1
	end := totalLines
	if s := strings.TrimSpace(parts[0]); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v <= 0 {
			return 0, 0, fmt.Errorf("invalid --lines start in %q", spec)
		}
		start = v
	}
	if e := strings.TrimSpace(parts[1]); e != "" {
		v, err := strconv.Atoi(e)
		if err != nil || v <= 0 {
			return 0, 0, fmt.Errorf("invalid --lines end in %q", spec)
		}
		end = v
	}
	if start > end {
		return 0, 0, fmt.Errorf("invalid --lines %q: start (%d) > end (%d)", spec, start, end)
	}
	if end > totalLines {
		end = totalLines
	}
	return start, end, nil
}

// sliceRecalledContent applies Token-Zero-Amplification slicing (--lines, --match + --context, --max-chars)
// to a recalled record's content so huge logs/docs only emit the exact requested lines.
func sliceRecalledContent(content, linesSpec, matchExpr string, contextLines, maxChars int) (string, string, error) {
	if linesSpec == "" && matchExpr == "" && maxChars <= 0 {
		return content, "", nil
	}
	norm := strings.ReplaceAll(content, "\r\n", "\n")
	allLines := strings.Split(norm, "\n")
	total := len(allLines)

	startIdx := 1
	endIdx := total
	var notes []string

	if linesSpec != "" {
		s, e, err := parseLineRange(linesSpec, total)
		if err != nil {
			return "", "", err
		}
		startIdx, endIdx = s, e
		notes = append(notes, fmt.Sprintf("lines %d-%d/%d", startIdx, endIdx, total))
	}

	var rendered string
	if matchExpr != "" {
		if contextLines < 0 {
			contextLines = 0
		}
		needle := strings.ToLower(strings.TrimSpace(matchExpr))
		type span struct{ s, e int }
		var spans []span
		matchCount := 0
		for ln := startIdx; ln <= endIdx && ln <= total; ln++ {
			if strings.Contains(strings.ToLower(allLines[ln-1]), needle) {
				matchCount++
				lo := ln - contextLines
				if lo < startIdx {
					lo = startIdx
				}
				hi := ln + contextLines
				if hi > endIdx {
					hi = endIdx
				}
				if len(spans) > 0 && lo <= spans[len(spans)-1].e+1 {
					if hi > spans[len(spans)-1].e {
						spans[len(spans)-1].e = hi
					}
				} else {
					spans = append(spans, span{s: lo, e: hi})
				}
			}
		}
		notes = append(notes, fmt.Sprintf("match=%q hits=%d/%d lines", matchExpr, matchCount, total))
		if len(spans) == 0 {
			rendered = fmt.Sprintf("[no lines matched %q across %d lines]", matchExpr, total)
		} else {
			// Guard against match-flooding (e.g. `--match "error"` hitting 800 lines in a huge build log):
			// Keep up to 15 leading spans + 5 trailing spans so both root cause and final summary stay compact!
			const maxLeadingSpans = 15
			const maxTrailingSpans = 5
			omittedSpans := 0
			omittedSpanLines := 0
			displaySpans := spans
			splitAt := -1
			if len(spans) > maxLeadingSpans+maxTrailingSpans {
				splitAt = maxLeadingSpans
				for _, ms := range spans[maxLeadingSpans : len(spans)-maxTrailingSpans] {
					omittedSpans++
					omittedSpanLines += ms.e - ms.s + 1
				}
				displaySpans = make([]span, 0, maxLeadingSpans+maxTrailingSpans)
				displaySpans = append(displaySpans, spans[:maxLeadingSpans]...)
				displaySpans = append(displaySpans, spans[len(spans)-maxTrailingSpans:]...)
				notes = append(notes, fmt.Sprintf("capped %d/%d match-blocks", len(displaySpans), len(spans)))
			}

			var b strings.Builder
			prevEnd := 0
			for i, sp := range displaySpans {
				if splitAt > 0 && i == splitAt {
					fmt.Fprintf(&b, "... (%d middle match-blocks / %d lines omitted — narrow --match or use --lines to inspect) ...\n",
						omittedSpans, omittedSpanLines)
				} else if i == 0 && sp.s > startIdx {
					fmt.Fprintf(&b, "... (%d leading lines omitted) ...\n", sp.s-startIdx)
				} else if i > 0 && sp.s > prevEnd+1 {
					fmt.Fprintf(&b, "... (%d lines omitted) ...\n", sp.s-prevEnd-1)
				}
				for ln := sp.s; ln <= sp.e; ln++ {
					fmt.Fprintf(&b, "L%d: %s\n", ln, allLines[ln-1])
				}
				prevEnd = sp.e
			}
			if prevEnd < endIdx {
				fmt.Fprintf(&b, "... (%d trailing lines omitted) ...", endIdx-prevEnd)
			}
			rendered = strings.TrimRight(b.String(), "\n")
		}
	} else if linesSpec != "" {
		if startIdx > total {
			rendered = fmt.Sprintf("[requested range %s exceeds total %d lines]", linesSpec, total)
		} else {
			var b strings.Builder
			for ln := startIdx; ln <= endIdx; ln++ {
				fmt.Fprintf(&b, "L%d: %s\n", ln, allLines[ln-1])
			}
			rendered = strings.TrimRight(b.String(), "\n")
		}
	} else {
		rendered = content
	}

	if maxChars > 0 {
		r := []rune(rendered)
		if len(r) > maxChars {
			rendered = string(r[:maxChars]) + fmt.Sprintf("\n... (truncated at %d/%d chars; use --lines or --match to inspect specific sections)", maxChars, len(r))
			notes = append(notes, fmt.Sprintf("max-chars=%d", maxChars))
		}
	} else if matchExpr != "" {
		// Secondary ceiling for contiguous match floods (e.g. 500 consecutive lines matching "error"):
		// Keep leading 5000 + trailing 2000 runes so both head & tail stay visible without blowing context.
		const autoMatchCeiling = 8000
		r := []rune(rendered)
		if len(r) > autoMatchCeiling {
			head := string(r[:5000])
			tail := string(r[len(r)-2000:])
			omitted := len(r) - 7000
			rendered = head + fmt.Sprintf("\n... (%d middle chars omitted by --match safety cap; narrow --match or use --lines) ...\n", omitted) + tail
			notes = append(notes, fmt.Sprintf("auto-capped %d->7000 chars", len(r)))
		}
	}

	return rendered, strings.Join(notes, ", "), nil
}
