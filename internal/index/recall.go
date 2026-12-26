package index

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/pack"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

var errStaleIndex = errors.New("index does not match stored record")

type chunkRow struct {
	ContentSHA256 string
	RefID         string
	Kind          string
	PackFile      string
	BlockIdx      int
	ItemIdx       int
	TS            int64
	SourceType    string
	SourcePath    string
	Locator       string
	ExtractMethod string
	ExtractConf   float64
	Status        string
	FailReason    string
	SessionID     string
	Seq           int
	Speakers      string
	Tags          string
	Summary       string
}

// RecalledItem is one exact lossless item returned by `lbm recall`.
type RecalledItem struct {
	RefID         string   `json:"ref_id"`
	Kind          string   `json:"kind"`
	MatchedTarget bool     `json:"matched_target"`
	TS            int64    `json:"ts"`
	SourceType    string   `json:"source_type"`
	SourcePath    string   `json:"source_path,omitempty"`
	Locator       string   `json:"locator,omitempty"`
	ExtractMethod string   `json:"extract_method,omitempty"`
	ExtractConf   float64  `json:"extract_conf,omitempty"`
	Status        string   `json:"status"`
	FailReason    string   `json:"fail_reason,omitempty"`
	SessionID     string   `json:"session_id,omitempty"`
	Seq           int      `json:"seq"`
	Speakers      []string `json:"speakers,omitempty"`
	Tags          []string `json:"tags,omitempty"`
	Content       string   `json:"content"`
	AssetPath     string   `json:"asset_path,omitempty"`
}

// RecallSegment groups contiguous or same-session recalled items chronologically.
type RecallSegment struct {
	SessionID string         `json:"session_id"`
	StartTS   int64          `json:"start_ts"`
	EndTS     int64          `json:"end_ts"`
	Items     []RecalledItem `json:"items"`
}

// RecallResult contains assembled chronological segments plus any matched lookup glossary entries.
type RecallResult struct {
	Segments       []RecallSegment `json:"segments"`
	MatchedLookups []string        `json:"matched_lookups,omitempty"`
}

// Recall fetches exact lossless items for refIDs, optionally expanding +-around neighbors
// within the same session_id, deduplicating overlapping ranges, and assembling chronologically.
// If a concurrent background seal/compact moved a hot file right before reading, it transparently
// rebuilds the index once and retries (self-healing).
func Recall(v *vault.Vault, refIDs []string, around int, attachLookups bool) (RecallResult, error) {
	res, err := recallOnce(v, refIDs, around, attachLookups)
	if err != nil && isMissingStoreErr(err) {
		if _, rerr := Rebuild(v); rerr == nil {
			return recallOnce(v, refIDs, around, attachLookups)
		}
	}
	return res, err
}

func isMissingStoreErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errStaleIndex) || os.IsNotExist(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such file") || strings.Contains(msg, "cannot find the file") || strings.Contains(msg, "item_idx") || strings.Contains(msg, "item index")
}

func recallOnce(v *vault.Vault, refIDs []string, around int, attachLookups bool) (RecallResult, error) {
	if len(refIDs) == 0 {
		return RecallResult{}, fmt.Errorf("no ref_ids provided")
	}
	db, err := EnsureIndex(v)
	if err != nil {
		return RecallResult{}, err
	}
	defer db.Close()

	reader, err := pack.NewLocalReader(v.RootDir, 64)
	if err != nil {
		return RecallResult{}, err
	}
	defer reader.Close()

	targetSet := make(map[string]bool, len(refIDs))
	for _, id := range refIDs {
		targetSet[strings.TrimSpace(id)] = true
	}

	collected := make(map[string]chunkRow)

	for _, id := range refIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		row, err := getChunkRow(db, id)
		if err != nil {
			return RecallResult{}, fmt.Errorf("ref_id %q not found in index: %w", id, err)
		}
		collected[row.RefID] = row

		// Expand +-around neighbors in the same session_id (works seamlessly across compressed block boundaries!)
		if around > 0 && row.SessionID != "" && (row.Kind == "pack" || row.Kind == "hot") {
			neighbors, err := getNeighborRows(db, row.SessionID, row.Seq-around, row.Seq+around)
			if err == nil {
				for _, n := range neighbors {
					collected[n.RefID] = n
				}
			}
		}
	}

	// Materialize exact lossless contents
	var items []RecalledItem
	var allContentBuf strings.Builder

	for _, row := range collected {
		item, err := materializeRow(v, reader, row, targetSet[row.RefID])
		if err != nil {
			return RecallResult{}, fmt.Errorf("materialize %s: %w", row.RefID, err)
		}
		items = append(items, item)
		allContentBuf.WriteString(item.Content)
		allContentBuf.WriteByte('\n')
	}

	// Sort chronologically by TS, then SessionID, then Seq
	sort.Slice(items, func(i, j int) bool {
		if items[i].SessionID == items[j].SessionID && items[i].SessionID != "" {
			if items[i].Seq != items[j].Seq {
				return items[i].Seq < items[j].Seq
			}
		}
		if items[i].TS != items[j].TS {
			return items[i].TS < items[j].TS
		}
		if items[i].SessionID != items[j].SessionID {
			return items[i].SessionID < items[j].SessionID
		}
		return items[i].Seq < items[j].Seq
	})

	segments := groupIntoSegments(items)

	res := RecallResult{Segments: segments}
	if attachLookups {
		if pins, err := vault.LoadPins(v); err == nil {
			_, lookups := vault.ActivePins(pins)
			res.MatchedLookups = vault.MatchLookupEntries(lookups, allContentBuf.String())
		}
	}
	return res, nil
}

// ReadContentByRef fetches the exact verbatim text of a single ref_id without recording a recall hit.
// Used by Auto-Prefetch to inline compact high-authority notes directly in PreInvocation/UserPromptSubmit.
func ReadContentByRef(v *vault.Vault, refID string) (string, error) {
	if v == nil || strings.TrimSpace(refID) == "" {
		return "", fmt.Errorf("empty ref_id")
	}
	content, err := readContentByRefOnce(v, refID)
	if err != nil && isMissingStoreErr(err) {
		if _, rerr := Rebuild(v); rerr == nil {
			return readContentByRefOnce(v, refID)
		}
	}
	return content, err
}

func readContentByRefOnce(v *vault.Vault, refID string) (string, error) {
	db, err := EnsureIndex(v)
	if err != nil {
		return "", err
	}
	defer db.Close()

	row, err := getChunkRow(db, strings.TrimSpace(refID))
	if err != nil {
		return "", err
	}
	reader, err := pack.NewLocalReader(v.RootDir, 8)
	if err != nil {
		return "", err
	}
	defer reader.Close()

	item, err := materializeRow(v, reader, row, true)
	if err != nil {
		return "", err
	}
	return item.Content, nil
}

func groupIntoSegments(items []RecalledItem) []RecallSegment {
	if len(items) == 0 {
		return nil
	}
	// Group items that belong to the same session and are contiguous (seq gap <= 1) or within 1 hour
	var segments []RecallSegment
	for _, it := range items {
		if len(segments) == 0 {
			segments = append(segments, RecallSegment{
				SessionID: it.SessionID,
				StartTS:   it.TS,
				EndTS:     it.TS,
				Items:     []RecalledItem{it},
			})
			continue
		}
		last := &segments[len(segments)-1]
		prev := last.Items[len(last.Items)-1]
		sameSession := it.SessionID != "" && it.SessionID == last.SessionID
		contiguousSeq := sameSession && (it.Seq-prev.Seq <= 1)
		closeInTime := sameSession && prev.TS > 0 && it.TS > 0 && (it.TS-prev.TS <= 3600)
		if contiguousSeq || closeInTime {
			last.Items = append(last.Items, it)
			if it.TS > 0 && (last.StartTS == 0 || it.TS < last.StartTS) {
				last.StartTS = it.TS
			}
			if it.TS > last.EndTS {
				last.EndTS = it.TS
			}
		} else {
			segments = append(segments, RecallSegment{
				SessionID: it.SessionID,
				StartTS:   it.TS,
				EndTS:     it.TS,
				Items:     []RecalledItem{it},
			})
		}
	}
	// Sort final segments chronologically by StartTS
	sort.SliceStable(segments, func(i, j int) bool {
		if segments[i].StartTS != segments[j].StartTS {
			return segments[i].StartTS < segments[j].StartTS
		}
		return segments[i].SessionID < segments[j].SessionID
	})
	return segments
}

func getChunkRow(db *sql.DB, refID string) (chunkRow, error) {
	var r chunkRow
	err := db.QueryRow(`
SELECT ref_id, kind, pack_file, block_idx, item_idx, ts, source_type, source_path,
       locator, extract_method, extract_conf, status, fail_reason, session_id, seq,
       speakers, tags, summary, COALESCE(content_sha256,'')
FROM chunks WHERE ref_id = ?`, refID).Scan(
		&r.RefID, &r.Kind, &r.PackFile, &r.BlockIdx, &r.ItemIdx, &r.TS,
		&r.SourceType, &r.SourcePath, &r.Locator, &r.ExtractMethod, &r.ExtractConf,
		&r.Status, &r.FailReason, &r.SessionID, &r.Seq, &r.Speakers, &r.Tags, &r.Summary, &r.ContentSHA256,
	)
	return r, err
}

func getNeighborRows(db *sql.DB, sessionID string, minSeq, maxSeq int) ([]chunkRow, error) {
	rows, err := db.Query(`
SELECT ref_id, kind, pack_file, block_idx, item_idx, ts, source_type, source_path,
       locator, extract_method, extract_conf, status, fail_reason, session_id, seq,
       speakers, tags, summary, COALESCE(content_sha256,'')
FROM chunks
WHERE session_id = ? AND seq BETWEEN ? AND ? AND kind IN ('pack','hot')
ORDER BY seq ASC`, sessionID, minSeq, maxSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []chunkRow
	for rows.Next() {
		var r chunkRow
		if err := rows.Scan(
			&r.RefID, &r.Kind, &r.PackFile, &r.BlockIdx, &r.ItemIdx, &r.TS,
			&r.SourceType, &r.SourcePath, &r.Locator, &r.ExtractMethod, &r.ExtractConf,
			&r.Status, &r.FailReason, &r.SessionID, &r.Seq, &r.Speakers, &r.Tags, &r.Summary, &r.ContentSHA256,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func materializeRow(v *vault.Vault, reader *pack.Reader, row chunkRow, isTarget bool) (RecalledItem, error) {
	base := RecalledItem{
		RefID:         row.RefID,
		Kind:          row.Kind,
		MatchedTarget: isTarget,
		TS:            row.TS,
		SourceType:    row.SourceType,
		SourcePath:    row.SourcePath,
		Locator:       row.Locator,
		ExtractMethod: row.ExtractMethod,
		ExtractConf:   row.ExtractConf,
		Status:        row.Status,
		FailReason:    row.FailReason,
		SessionID:     row.SessionID,
		Seq:           row.Seq,
	}
	if row.Speakers != "" {
		base.Speakers = strings.Split(row.Speakers, ",")
	}
	if row.Tags != "" {
		base.Tags = strings.Split(row.Tags, ",")
	}

	switch row.Kind {
	case "pack", "hot":
		rec, err := reader.ReadItem(row.PackFile, row.BlockIdx, row.ItemIdx)
		if err != nil {
			return RecalledItem{}, err
		}
		if rec.RefID != row.RefID {
			return RecalledItem{}, fmt.Errorf("%w: expected %q, read %q", errStaleIndex, row.RefID, rec.RefID)
		}
		if row.ContentSHA256 != "" || rec.ContentSHA256 != "" {
			actual := pack.ComputeContentSHA256(rec.Content)
			if rec.ContentSHA256 != "" && rec.ContentSHA256 != actual {
				return RecalledItem{}, fmt.Errorf("content checksum mismatch for %q", row.RefID)
			}
			if row.ContentSHA256 != "" && row.ContentSHA256 != actual {
				return RecalledItem{}, fmt.Errorf("%w: checksum changed for %q", errStaleIndex, row.RefID)
			}
		}
		base.Content = rec.Content
		if rec.Status == "unreadable" && base.Content == "" {
			base.Content = fmt.Sprintf("[UNREADABLE] %s — %s", rec.SourcePath, rec.FailReason)
		}
		return base, nil

	case "ledger":
		full := filepath.Join(v.RootDir, filepath.FromSlash(row.PackFile))
		line, err := readNthLine(full, row.ItemIdx)
		if err != nil {
			return RecalledItem{}, err
		}
		var event model.LedgerEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil || event.ID != row.RefID {
			return RecalledItem{}, fmt.Errorf("%w: ledger ref %s", errStaleIndex, row.RefID)
		}
		base.Content = line
		return base, nil

	case "asset":
		full := filepath.Join(v.RootDir, filepath.FromSlash(row.PackFile))
		data, err := os.ReadFile(full)
		if err != nil {
			return RecalledItem{}, err
		}
		var sc model.AssetSidecar
		if err := json.Unmarshal(data, &sc); err != nil {
			return RecalledItem{}, err
		}
		if sc.Mode == "copy" && sc.BlobPath != "" {
			base.AssetPath = filepath.Join(v.RootDir, filepath.FromSlash(sc.BlobPath))
		} else {
			base.AssetPath = sc.SourcePath
		}
		var b strings.Builder
		fmt.Fprintf(&b, "File: %s (%s, %d bytes, mode=%s)\n", sc.FileName, sc.MediaType, sc.SizeBytes, sc.Mode)
		fmt.Fprintf(&b, "Path: %s\n", base.AssetPath)
		if sc.Status == "unreadable" {
			fmt.Fprintf(&b, "Status: UNREADABLE (%s)\n", sc.FailReason)
		}
		if sc.Description != "" {
			fmt.Fprintf(&b, "Description: %s\n", sc.Description)
		}
		if sc.Prompt != "" {
			fmt.Fprintf(&b, "Prompt: %s\n", sc.Prompt)
		}
		if sc.OCRText != "" {
			fmt.Fprintf(&b, "OCR (conf=%.2f):\n%s\n", sc.ExtractConf, sc.OCRText)
		}
		base.Content = strings.TrimSpace(b.String())
		return base, nil

	case "pin_lookup":
		full := filepath.Join(v.RootDir, filepath.FromSlash(row.PackFile))
		p, err := vault.ParsePinFile(full, row.PackFile, v.Scope)
		if err != nil {
			return RecalledItem{}, err
		}
		lines := strings.Split(p.Body, "\n")
		if row.ItemIdx >= 0 && row.ItemIdx < len(lines) {
			base.Content = lines[row.ItemIdx]
		} else {
			base.Content = row.Summary
		}
		return base, nil

	default:
		base.Content = row.Summary
		return base, nil
	}
}

func readNthLine(path string, targetIdx int) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	i := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if i == targetIdx {
			return string(line), nil
		}
		i++
	}
	return "", fmt.Errorf("line %d not found in %s", targetIdx, path)
}
