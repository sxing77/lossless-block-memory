package cli

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestLongUnicodeLine(t *testing.T) {
	line := strings.Repeat("a\u4e2d\u6587&", 1000)
	var b strings.Builder
	for _, ch := range splitTextChunks(line, 7) {
		if !utf8.ValidString(ch.text) || len(ch.text) > 7 || ch.startLine != 1 || ch.endLine != 1 {
			t.Fatalf("invalid chunk of %d bytes", len(ch.text))
		}
		b.WriteString(ch.text)
	}
	if b.String() != line {
		t.Fatal("lost data")
	}
}
