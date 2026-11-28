package guard

import (
	"strings"
	"testing"
)

func TestSecretGuardScanAndRedact(t *testing.T) {
	sample := "api_key=sk-proj-1234567890abcdefghijklmnop and db=postgres://admin:supersecret99@db.local:5432/prod"
	findings := Scan(sample)
	if len(findings) != 2 {
		t.Fatalf("expected 2 findings, got %d: %+v", len(findings), findings)
	}
	redacted, count := Redact(sample)
	if count != 2 {
		t.Fatalf("expected 2 redactions, got %d", count)
	}
	if strings.Contains(redacted, "sk-proj-") || strings.Contains(redacted, "supersecret99") {
		t.Fatalf("secrets leaked after redact: %s", redacted)
	}
}
