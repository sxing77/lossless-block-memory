package vault

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lossless-block-memory/lbm/internal/model"
	"gopkg.in/yaml.v3"
)

// LoadPins reads and parses all pins/*.md files from a vault.
func LoadPins(v *Vault) ([]model.Pin, error) {
	pinsDir := filepath.Join(v.RootDir, "pins")
	entries, err := os.ReadDir(pinsDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var pins []model.Pin
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			continue
		}
		full := filepath.Join(pinsDir, e.Name())
		p, err := ParsePinFile(full, filepath.ToSlash(filepath.Join("pins", e.Name())), v.Scope)
		if err != nil {
			return nil, fmt.Errorf("parse pin %s: %w", e.Name(), err)
		}
		pins = append(pins, p)
	}

	sort.Slice(pins, func(i, j int) bool {
		if pins[i].Meta.Priority != pins[j].Meta.Priority {
			return pins[i].Meta.Priority < pins[j].Meta.Priority
		}
		return pins[i].RelPath < pins[j].RelPath
	})
	return pins, nil
}

// ParsePinFile parses a markdown file with optional YAML frontmatter.
func ParsePinFile(fullPath, relPath, vaultScope string) (model.Pin, error) {
	rawBytes, err := os.ReadFile(fullPath)
	if err != nil {
		return model.Pin{}, err
	}
	raw := strings.ReplaceAll(string(rawBytes), "\r\n", "\n")

	meta := model.PinFrontmatter{
		ID:       strings.TrimSuffix(filepath.Base(fullPath), filepath.Ext(fullPath)),
		Priority: 50,
		Scope:    vaultScope,
		Inject:   "always",
		Status:   "active",
	}
	body := raw

	if strings.HasPrefix(raw, "---\n") {
		rest := raw[4:]
		if endIdx := strings.Index(rest, "\n---\n"); endIdx >= 0 {
			fmText := rest[:endIdx]
			body = strings.TrimLeft(rest[endIdx+5:], "\n")
			if err := yaml.Unmarshal([]byte(fmText), &meta); err != nil {
				return model.Pin{}, err
			}
		} else if strings.HasSuffix(rest, "\n---") {
			fmText := strings.TrimSuffix(rest, "\n---")
			body = ""
			if err := yaml.Unmarshal([]byte(fmText), &meta); err != nil {
				return model.Pin{}, err
			}
		}
	}

	if meta.ID == "" {
		meta.ID = strings.TrimSuffix(filepath.Base(fullPath), filepath.Ext(fullPath))
	}
	if meta.Inject == "" {
		meta.Inject = "always"
	}
	if meta.Status == "" {
		meta.Status = "active"
	}
	if meta.Scope == "" {
		meta.Scope = vaultScope
	}

	return model.Pin{
		Meta:     meta,
		FilePath: fullPath,
		RelPath:  relPath,
		Body:     strings.TrimSpace(body),
		Vault:    vaultScope,
	}, nil
}

// WritePin writes or updates a pin file in pins/<fileName>.
// If appendMode is true and the file exists, content is appended to the existing body.
func WritePin(v *Vault, fileName string, meta model.PinFrontmatter, body string, appendMode bool) (model.Pin, error) {
	pinsDir := filepath.Join(v.RootDir, "pins")
	if err := os.MkdirAll(pinsDir, 0o755); err != nil {
		return model.Pin{}, err
	}
	if !strings.HasSuffix(strings.ToLower(fileName), ".md") {
		fileName += ".md"
	}
	full := filepath.Join(pinsDir, fileName)
	rel := filepath.ToSlash(filepath.Join("pins", fileName))

	if appendMode {
		if existing, err := ParsePinFile(full, rel, v.Scope); err == nil {
			if existing.Body != "" {
				body = existing.Body + "\n" + strings.TrimSpace(body)
			}
			// Preserve existing metadata unless explicitly overridden
			if meta.ID == "" {
				meta.ID = existing.Meta.ID
			}
			if meta.Priority == 0 {
				meta.Priority = existing.Meta.Priority
			}
			if meta.Inject == "" {
				meta.Inject = existing.Meta.Inject
			}
			if meta.Status == "" {
				meta.Status = existing.Meta.Status
			}
			if len(meta.Supersedes) == 0 {
				meta.Supersedes = existing.Meta.Supersedes
			}
		}
	}

	if meta.ID == "" {
		meta.ID = strings.TrimSuffix(fileName, filepath.Ext(fileName))
	}
	if meta.Priority == 0 {
		meta.Priority = 50
	}
	if meta.Scope == "" {
		meta.Scope = v.Scope
	}
	if meta.Inject == "" {
		meta.Inject = "always"
	}
	if meta.Status == "" {
		meta.Status = "active"
	}
	meta.UpdatedAt = model.NowRFC3339()

	// If this pin supersedes older pins, mark those older pins as superseded in place
	if len(meta.Supersedes) > 0 {
		_ = markSuperseded(v, meta.Supersedes)
	}

	fmBytes, err := yaml.Marshal(&meta)
	if err != nil {
		return model.Pin{}, err
	}
	content := fmt.Sprintf("---\n%s---\n\n%s\n", string(fmBytes), strings.TrimSpace(body))
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		return model.Pin{}, err
	}
	return model.Pin{
		Meta:     meta,
		FilePath: full,
		RelPath:  rel,
		Body:     strings.TrimSpace(body),
		Vault:    v.Scope,
	}, nil
}

func markSuperseded(v *Vault, oldIDs []string) error {
	idSet := make(map[string]bool, len(oldIDs))
	for _, id := range oldIDs {
		idSet[id] = true
	}
	pins, err := LoadPins(v)
	if err != nil {
		return err
	}
	for _, p := range pins {
		if idSet[p.Meta.ID] && p.Meta.Status != "superseded" {
			p.Meta.Status = "superseded"
			p.Meta.UpdatedAt = model.NowRFC3339()
			fmBytes, err := yaml.Marshal(&p.Meta)
			if err != nil {
				continue
			}
			content := fmt.Sprintf("---\n%s---\n\n%s\n", string(fmBytes), p.Body)
			_ = os.WriteFile(p.FilePath, []byte(content), 0o644)
		}
	}
	return nil
}

// ActivePins splits pins into always-inject and lookup-only active pins (respecting supersedes).
func ActivePins(pins []model.Pin) (always []model.Pin, lookup []model.Pin) {
	superseded := make(map[string]bool)
	for _, p := range pins {
		if p.Meta.Status == "superseded" {
			superseded[p.Meta.ID] = true
		}
		for _, oldID := range p.Meta.Supersedes {
			superseded[oldID] = true
		}
	}
	for _, p := range pins {
		if superseded[p.Meta.ID] || p.Meta.Status != "active" {
			continue
		}
		if strings.EqualFold(p.Meta.Inject, "lookup") {
			lookup = append(lookup, p)
		} else {
			always = append(always, p)
		}
	}
	return always, lookup
}

// EstimateTokens provides a rough cross-lingual token count estimate (CJK ~1.5 chars/tok, ASCII ~4 chars/tok).
func EstimateTokens(text string) int {
	cjk := 0
	other := 0
	for _, r := range text {
		if r >= 0x4E00 && r <= 0x9FFF {
			cjk++
		} else {
			other++
		}
	}
	return (cjk*2)/3 + other/4 + 1
}

// MatchLookupEntries scans lookup pins (glossary/entity lines) and returns entries whose key appears in text.
func MatchLookupEntries(lookupPins []model.Pin, text string) []string {
	if len(lookupPins) == 0 || text == "" {
		return nil
	}
	lowerText := strings.ToLower(text)
	seen := make(map[string]bool)
	var matched []string

	for _, p := range lookupPins {
		for _, rawLine := range strings.Split(p.Body, "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			clean := strings.TrimLeft(line, "-*• ")
			key := extractLookupKey(clean)
			if len([]rune(key)) < 2 {
				continue
			}
			if strings.Contains(lowerText, strings.ToLower(key)) && !seen[clean] {
				seen[clean] = true
				matched = append(matched, fmt.Sprintf("[%s] %s", p.Meta.ID, clean))
			}
		}
	}
	return matched
}

func extractLookupKey(line string) string {
	// Support patterns: "司马青衫 -> ...", "司马青衫: ...", "司马青衫：...", "司马青衫 = ...", "| 司马青衫 | ... |"
	if strings.HasPrefix(line, "|") {
		parts := strings.Split(line, "|")
		if len(parts) >= 3 {
			k := strings.TrimSpace(parts[1])
			if k != "" && !strings.HasPrefix(k, "-") {
				return strings.Trim(k, "`*")
			}
		}
	}
	for _, sep := range []string{"->", "=>", "：", ":", "=", "—"} {
		if idx := strings.Index(line, sep); idx > 0 {
			return strings.Trim(strings.TrimSpace(line[:idx]), "`*\"'")
		}
	}
	return ""
}
