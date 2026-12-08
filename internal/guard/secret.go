package guard

import (
	"fmt"
	"regexp"
	"strings"
)

type Finding struct {
	Rule  string
	Match string
}

type rule struct {
	name string
	re   *regexp.Regexp
}

var secretRules = []rule{
	{name: "Private Key Block", re: regexp.MustCompile(`(?s)-----BEGIN (?:RSA |EC |OPENSSH |DSA |PGP )?PRIVATE KEY-----.*?-----END (?:RSA |EC |OPENSSH |DSA |PGP )?PRIVATE KEY-----`)},
	{name: "Private Key Header", re: regexp.MustCompile(`-----BEGIN (?:RSA |EC |OPENSSH |DSA |PGP )?PRIVATE KEY-----`)},
	{name: "OpenAI/Anthropic API Key", re: regexp.MustCompile(`\bsk-(?:proj-|ant-|live-|test-)?[A-Za-z0-9_-]{20,}\b`)},
	{name: "Google/Gemini API Key", re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,45}\b`)},
	{name: "GitHub Token", re: regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`)},
	{name: "GitHub Fine-Grained PAT", re: regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{22,}\b`)},
	{name: "Slack Token", re: regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`)},
	{name: "AWS Access Key ID", re: regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},
	{name: "Bearer Auth Token", re: regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._-]{24,}`)},
	{name: "Database DSN with Password", re: regexp.MustCompile(`\b(?:postgres|postgresql|mysql|mongodb|redis)://[^:\s/]+:[^@\s/]{4,}@[^\s/]+`)},
}

// Scan detects potential hardcoded secrets in text.
func Scan(text string) []Finding {
	if text == "" {
		return nil
	}
	var findings []Finding
	for _, r := range secretRules {
		matches := r.re.FindAllString(text, 3)
		for _, m := range matches {
			preview := m
			if len(preview) > 12 {
				preview = preview[:6] + "..." + preview[len(preview)-4:]
			}
			findings = append(findings, Finding{
				Rule:  r.name,
				Match: preview,
			})
		}
	}
	return findings
}

// Redact replaces detected secrets with [REDACTED:<rule>].
func Redact(text string) (string, int) {
	if text == "" {
		return text, 0
	}
	total := 0
	out := text
	for _, r := range secretRules {
		out = r.re.ReplaceAllStringFunc(out, func(_ string) string {
			total++
			return fmt.Sprintf("[REDACTED:%s]", r.name)
		})
	}
	return out, total
}

// FormatFindings produces a concise human-readable warning.
func FormatFindings(findings []Finding) string {
	parts := make([]string, 0, len(findings))
	for _, f := range findings {
		parts = append(parts, fmt.Sprintf("%s (%s)", f.Rule, f.Match))
	}
	return strings.Join(parts, "; ")
}
