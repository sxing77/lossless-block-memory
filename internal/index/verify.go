package index

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/lossless-block-memory/lbm/internal/vault"
)

// Matches standard lbm ref_ids (containing digits/hex) OR explicit `ref: <id>` citations
var (
	refIDRegex       = regexp.MustCompile(`\b(?:(?:c|a|ev|st)_[0-9a-fA-F][A-Za-z0-9_-]{3,60}|pin_[A-Za-z0-9_-]+_\d+)\b`)
	explicitRefRegex = regexp.MustCompile(`(?i)\bref(?:_id)?\s*[:=]\s*([A-Za-z0-9][A-Za-z0-9_.-]{2,60})`)
)

type VerifyItem struct {
	RefID         string  `json:"ref_id"`
	Exists        bool    `json:"exists"`
	Kind          string  `json:"kind,omitempty"`
	SourcePath    string  `json:"source_path,omitempty"`
	Locator       string  `json:"locator,omitempty"`
	ExtractMethod string  `json:"extract_method,omitempty"`
	ExtractConf   float64 `json:"extract_conf,omitempty"`
	FileMissing   bool    `json:"file_missing,omitempty"`
	HashMismatch  bool    `json:"hash_mismatch,omitempty"`
	NeedsReview   string  `json:"needs_review,omitempty"`
}

type VerifyReport struct {
	TargetFile     string       `json:"target_file"`
	TotalRefs      int          `json:"total_refs"`
	ValidRefs      int          `json:"valid_refs"`
	InvalidRefs    int          `json:"invalid_refs"`
	OCRReviewCount int          `json:"ocr_review_count"`
	FileIssues     int          `json:"file_issues"`
	Passed         bool         `json:"passed"`
	Items          []VerifyItem `json:"items"`
}

// VerifyDocument performs deterministic, zero-LLM verification of all ref_ids cited in a report.
func VerifyDocument(v *vault.Vault, docPath string) (VerifyReport, error) {
	data, err := os.ReadFile(docPath)
	if err != nil {
		return VerifyReport{}, err
	}
	return VerifyText(v, docPath, string(data))
}

func VerifyText(v *vault.Vault, label, text string) (VerifyReport, error) {
	db, err := EnsureIndex(v)
	if err != nil {
		return VerifyReport{}, err
	}
	defer db.Close()

	matches := refIDRegex.FindAllString(text, -1)
	seen := make(map[string]bool)
	var uniqueRefs []string
	addRef := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			uniqueRefs = append(uniqueRefs, id)
		}
	}
	for _, m := range matches {
		addRef(m)
	}
	for _, sub := range explicitRefRegex.FindAllStringSubmatch(text, -1) {
		if len(sub) >= 2 {
			addRef(sub[1])
		}
	}
	sort.Strings(uniqueRefs)

	// Also allow citing active always-pin IDs
	pinIDs := make(map[string]string)
	if pins, err := vault.LoadPins(v); err == nil {
		for _, p := range pins {
			pinIDs[p.Meta.ID] = p.RelPath
		}
	}

	rep := VerifyReport{
		TargetFile: label,
		TotalRefs:  len(uniqueRefs),
	}

	for _, ref := range uniqueRefs {
		var item VerifyItem
		item.RefID = ref
		var sha string
		var status string
		err := db.QueryRow(`
SELECT kind, source_path, locator, extract_method, extract_conf, status, content_sha256
FROM chunks WHERE ref_id = ?`, ref).Scan(
			&item.Kind, &item.SourcePath, &item.Locator,
			&item.ExtractMethod, &item.ExtractConf, &status, &sha,
		)
		if err != nil {
			if pRel, ok := pinIDs[ref]; ok {
				item.Exists = true
				item.Kind = "pin"
				item.SourcePath = pRel
				item.ExtractMethod = "manual"
				item.ExtractConf = 1.0
				rep.ValidRefs++
				rep.Items = append(rep.Items, item)
				continue
			}
			item.Exists = false
			rep.InvalidRefs++
			rep.Items = append(rep.Items, item)
			continue
		}
		item.Exists = true
		rep.ValidRefs++

		// Flag OCR items for human visual spot-check on numbers/clauses
		if strings.EqualFold(item.ExtractMethod, "ocr") {
			rep.OCRReviewCount++
			item.NeedsReview = fmt.Sprintf("OCR source (conf=%.2f) — verify key figures against original", item.ExtractConf)
		}
		if status == "unreadable" {
			item.NeedsReview = "UNREADABLE placeholder — requires manual inspection"
		}

		// For assets, verify underlying original file still exists and matches SHA-256
		if item.Kind == "asset" && item.SourcePath != "" {
			checkPath := item.SourcePath
			if !filepath.IsAbs(checkPath) {
				checkPath = filepath.Join(v.WorkDir, filepath.FromSlash(checkPath))
			}
			if _, statErr := os.Stat(checkPath); os.IsNotExist(statErr) {
				item.FileMissing = true
				rep.FileIssues++
			} else if sha != "" {
				if actual, hErr := vault.HashFileSHA256(checkPath); hErr == nil && actual != sha {
					item.HashMismatch = true
					rep.FileIssues++
				}
			}
		}

		rep.Items = append(rep.Items, item)
	}

	rep.Passed = rep.InvalidRefs == 0 && rep.FileIssues == 0
	return rep, nil
}
