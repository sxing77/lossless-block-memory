package pack

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

// IsDeletedFn reports whether a record should be excluded due to active tombstones.
type IsDeletedFn func(refID, ns string, ts int64) bool

// CompactResult summarizes a physical compaction run.
type CompactResult struct {
	ScannedPacks   int    `json:"scanned_packs"`
	ScannedRecords int    `json:"scanned_records"`
	KeptRecords    int    `json:"kept_records"`
	DroppedRecords int    `json:"dropped_records"`
	NewPacks       int    `json:"new_packs"`
	OldBytes       int64  `json:"old_bytes"`
	NewBytes       int64  `json:"new_bytes"`
	TrashDir       string `json:"trash_dir,omitempty"`
}

// Compact physically rewrites packs (for targetNS or all namespaces) under a cross-process vault lock,
// removing tombstoned records, superseded duplicate ref_ids, and (when dedupContent is true) identical
// historical content duplicates (same namespace+session+speakers+content_sha256).
// Old packs are moved safely to .cache/trash/.
func Compact(vaultDir string, cfg model.Config, targetNS string, dedupContent bool, isDeleted IsDeletedFn) (CompactResult, error) {
	var res CompactResult
	err := vault.WithLock(vaultDir, 30*time.Second, func() error {
		var cerr error
		res, cerr = compactUnlocked(vaultDir, cfg, targetNS, dedupContent, isDeleted)
		return cerr
	})
	return res, err
}

func compactUnlocked(vaultDir string, cfg model.Config, targetNS string, dedupContent bool, isDeleted IsDeletedFn) (CompactResult, error) {
	// Seal any pending hot files first so everything is cleanly compacted
	if _, err := sealUnlocked(vaultDir, cfg, true); err != nil {
		return CompactResult{}, err
	}

	discovered, err := DiscoverPacks(vaultDir)
	if err != nil {
		return CompactResult{}, err
	}

	reader, err := NewLocalReader(vaultDir, 32)
	if err != nil {
		return CompactResult{}, err
	}
	defer reader.Close()

	var targetPacks []DiscoveredPack
	for _, dp := range discovered {
		if targetNS != "" && dp.Namespace != targetNS && dp.Namespace != "default" {
			continue
		}
		targetPacks = append(targetPacks, dp)
	}
	if len(targetPacks) == 0 {
		return CompactResult{}, nil
	}

	var res CompactResult
	res.ScannedPacks = len(targetPacks)

	// Deduplicate keeping the latest version per ref_id while preserving chronological order
	type location struct {
		file, ns, key string
		block, item   int
	}
	latestByRef := make(map[string]location)
	order := make([]string, 0, 1024)
	seenOrder := make(map[string]bool)

	packsDir := filepath.Join(vaultDir, "packs")
	for _, dp := range targetPacks {
		if info, err := os.Stat(filepath.Join(packsDir, filepath.FromSlash(dp.PackFile))); err == nil {
			res.OldBytes += info.Size()
		}
		err := reader.IterPack(dp.PackFile, func(block, item int, rec model.Record) error {
			res.ScannedRecords++
			ns := rec.Namespace
			if ns == "" {
				if dp.Namespace != "" && dp.Namespace != "default" {
					ns = dp.Namespace
				} else {
					ns = inferRecordNS(rec.SourceType)
				}
				rec.Namespace = ns
			}
			// If compacting a single namespace and scanning a legacy "default" pack, keep non-matching items untouched too
			if isDeleted != nil && isDeleted(rec.RefID, ns, rec.TS) {
				delete(latestByRef, rec.RefID)
				return nil
			}
			if !seenOrder[rec.RefID] {
				seenOrder[rec.RefID] = true
				order = append(order, rec.RefID)
			}
			loc := location{file: dp.PackFile, ns: ns, block: block, item: item}
			if dedupContent && rec.Content != "" {
				loc.key = fmt.Sprintf("%q/%q/%q/%s", ns, rec.SessionID, rec.Speakers, ComputeContentSHA256(rec.Content))
			}
			latestByRef[rec.RefID] = loc
			return nil
		})
		if err != nil {
			return CompactResult{}, fmt.Errorf("compact read %s: %w", dp.PackFile, err)
		}
	}

	// Keep locations, not decompressed bodies, while selecting survivors.
	if dedupContent {
		seen := make(map[string]bool)
		for i := len(order) - 1; i >= 0; i-- {
			id := order[i]
			key := latestByRef[id].key
			if key == "" {
				continue
			}
			if seen[key] {
				delete(latestByRef, id)
			}
			seen[key] = true
		}
	}
	byNS := make(map[string][]string)
	for _, id := range order {
		if loc, ok := latestByRef[id]; ok {
			byNS[loc.ns] = append(byNS[loc.ns], id)
			res.KeptRecords++
		}
	}
	res.DroppedRecords = res.ScannedRecords - res.KeptRecords

	// Build and verify the complete replacement outside the discovery tree.
	trashRoot := filepath.Join(vaultDir, ".cache", "trash")
	if err := os.MkdirAll(trashRoot, 0755); err != nil {
		return CompactResult{}, err
	}
	stage, err := os.MkdirTemp(filepath.Dir(trashRoot), "compact-stage-")
	if err != nil {
		return CompactResult{}, err
	}
	defer os.RemoveAll(stage)
	stagedPacks := filepath.Join(stage, "packs")
	check, err := NewLocalReader(stage, 2)
	if err != nil {
		return CompactResult{}, err
	}
	defer check.Close()
	var replacements []model.PackEntry
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return CompactResult{}, err
	}
	defer enc.Close()

	blockMaxBytes := cfg.BlockMaxBytes
	if blockMaxBytes <= 0 {
		blockMaxBytes = 64 * 1024
	}
	blockMaxItems := cfg.BlockMaxItems
	if blockMaxItems <= 0 {
		blockMaxItems = 32
	}
	packMaxBytes := cfg.PackMaxBytes
	if packMaxBytes <= 0 {
		packMaxBytes = 8 * 1024 * 1024
	}

	clock := newPackClock(discovered)
	var nsKeys []string
	for k := range byNS {
		nsKeys = append(nsKeys, k)
	}
	sort.Strings(nsKeys)

	for _, ns := range nsKeys {
		nsRecs := byNS[ns]
		nsDir := filepath.Join(stagedPacks, ns)
		if err := os.MkdirAll(nsDir, 0o755); err != nil {
			return CompactResult{}, err
		}
		idx := 0
		for idx < len(nsRecs) {
			var chunk []model.Record
			var rawBytes int64
			for idx < len(nsRecs) {
				id := nsRecs[idx]
				loc := latestByRef[id]
				rec, err := reader.ReadItem(loc.file, loc.block, loc.item)
				if err != nil {
					return CompactResult{}, err
				}
				if rec.RefID != id {
					return CompactResult{}, fmt.Errorf("compact: source changed for %s", id)
				}
				rec.Namespace = ns
				b, err := json.Marshal(rec)
				if err != nil {
					return CompactResult{}, err
				}
				ll := int64(len(b) + 1)
				if len(chunk) > 0 && rawBytes+ll > int64(packMaxBytes) {
					break
				}
				chunk = append(chunk, rec)
				rawBytes += ll
				idx++
			}
			entry, err := clock.writeOnePack(nsDir, ns, enc, chunk, blockMaxBytes, blockMaxItems)
			if err != nil {
				return CompactResult{}, err
			}
			n := 0
			err = check.IterPack(entry.PackFile, func(_, _ int, got model.Record) error {
				if n >= len(chunk) || got.RefID != chunk[n].RefID || got.Content != chunk[n].Content {
					return fmt.Errorf("record mismatch at %d", n)
				}
				n++
				return nil
			})
			if err != nil {
				return CompactResult{}, fmt.Errorf("verify %s: %w", entry.PackFile, err)
			}
			if n != len(chunk) {
				return CompactResult{}, fmt.Errorf("verify %s: expected %d records, got %d", entry.PackFile, len(chunk), n)
			}
			replacements = append(replacements, entry)
			res.NewPacks++
			res.NewBytes += entry.PackBytes
		}
	}

	// Publish offsets before data. Even after an interrupted publish, all
	// original pairs remain available until every replacement is visible.
	trashDir, err := os.MkdirTemp(trashRoot, "compact-"+time.Now().Format("20060102-150405")+"-")
	if err != nil {
		return CompactResult{}, err
	}
	res.TrashDir = trashDir
	for _, entry := range replacements {
		for _, rel := range []string{entry.BlocksFile, entry.PackFile} {
			dst := filepath.Join(packsDir, rel)
			if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
				return CompactResult{}, err
			}
			if err := os.Rename(filepath.Join(stagedPacks, rel), dst); err != nil {
				return CompactResult{}, fmt.Errorf("publish %s: %w", rel, err)
			}
		}
	}
	for _, dp := range targetPacks {
		for _, rel := range []string{dp.PackFile, dp.BlocksFile} {
			src := filepath.Join(packsDir, filepath.FromSlash(rel))
			dst := filepath.Join(trashDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
				return CompactResult{}, err
			}
			if err := os.Rename(src, dst); err != nil {
				return CompactResult{}, fmt.Errorf("move old pack %s to trash: %w", rel, err)
			}
		}
	}

	// Remove legacy single-file manifest.json if present so multi-device Git sync never hits merge conflicts.
	_ = os.Remove(filepath.Join(packsDir, ManifestFile))
	return res, nil
}

// RefreshManifest rebuilds packs/manifest.json purely from DiscoverPacks on disk.
func RefreshManifest(vaultDir string) error {
	discovered, err := DiscoverPacks(vaultDir)
	if err != nil {
		return err
	}
	reader, err := NewLocalReader(vaultDir, 16)
	if err != nil {
		return err
	}
	defer reader.Close()

	packsDir := filepath.Join(vaultDir, "packs")
	m := model.PackManifest{Version: 1}
	for _, dp := range discovered {
		var itemCnt int
		var minTS, maxTS int64
		var rawBytes int64
		blocks := 0
		_ = reader.IterPack(dp.PackFile, func(bIdx, _ int, rec model.Record) error {
			if bIdx+1 > blocks {
				blocks = bIdx + 1
			}
			itemCnt++
			rawBytes += int64(len(rec.Content))
			if rec.TS > 0 {
				if minTS == 0 || rec.TS < minTS {
					minTS = rec.TS
				}
				if rec.TS > maxTS {
					maxTS = rec.TS
				}
			}
			return nil
		})
		var packBytes int64
		if info, err := os.Stat(filepath.Join(packsDir, filepath.FromSlash(dp.PackFile))); err == nil {
			packBytes = info.Size()
		}
		packID := strings.TrimSuffix(filepath.Base(dp.PackFile), ".zstpack")
		m.Packs = append(m.Packs, model.PackEntry{
			PackID:     packID,
			Namespace:  dp.Namespace,
			PackFile:   dp.PackFile,
			BlocksFile: dp.BlocksFile,
			BlockCount: blocks,
			ItemCount:  itemCnt,
			RawBytes:   rawBytes,
			PackBytes:  packBytes,
			MinTS:      minTS,
			MaxTS:      maxTS,
		})
	}
	return SaveManifest(vaultDir, m)
}

// DoctorReport summarizes full-storage integrity verification across all packs and hot files.
type DoctorReport struct {
	PacksChecked    int      `json:"packs_checked"`
	BlocksChecked   int      `json:"blocks_checked"`
	RecordsChecked  int      `json:"records_checked"`
	HotFilesChecked int      `json:"hot_files_checked"`
	HashMismatches  int      `json:"hash_mismatches"`
	Issues          []string `json:"issues,omitempty"`
	Healthy         bool     `json:"healthy"`
}

// Doctor decompresses every block of every .zstpack and validates offsets, JSON integrity, and content SHA-256.
func Doctor(vaultDir string) (DoctorReport, error) {
	var rep DoctorReport
	packsDir := filepath.Join(vaultDir, "packs")

	// 1. Check for orphan .zstpack without .blocks.bin or vice versa
	if _, err := os.Stat(packsDir); err == nil {
		_ = filepath.WalkDir(packsDir, func(p string, d os.DirEntry, werr error) error {
			if werr != nil || d.IsDir() {
				return werr
			}
			if strings.HasSuffix(d.Name(), ".zstpack") {
				bf := strings.TrimSuffix(p, ".zstpack") + ".blocks.bin"
				if _, err := os.Stat(bf); err != nil {
					rep.Issues = append(rep.Issues, fmt.Sprintf("orphan pack missing .blocks.bin: %s", d.Name()))
				}
			}
			return nil
		})
	}

	discovered, err := DiscoverPacks(vaultDir)
	if err != nil {
		return rep, err
	}

	reader, err := NewLocalReader(vaultDir, 16)
	if err != nil {
		return rep, err
	}
	defer reader.Close()

	for _, dp := range discovered {
		rep.PacksChecked++
		maxBlock := -1
		err := reader.IterPack(dp.PackFile, func(blockIdx, itemIdx int, rec model.Record) error {
			if blockIdx > maxBlock {
				rep.BlocksChecked++
				maxBlock = blockIdx
			}
			rep.RecordsChecked++
			if rec.ContentSHA256 != "" && rec.Content != "" {
				actual := ComputeContentSHA256(rec.Content)
				if actual != rec.ContentSHA256 {
					rep.HashMismatches++
					rep.Issues = append(rep.Issues, fmt.Sprintf("SHA256 mismatch in %s[%d:%d] ref=%s", dp.PackFile, blockIdx, itemIdx, rec.RefID))
				}
			}
			return nil
		})
		if err != nil {
			rep.Issues = append(rep.Issues, fmt.Sprintf("corrupt pack %s: %v", dp.PackFile, err))
		}
	}

	// 2. Verify hot/*.jsonl files parse cleanly
	hotDir := filepath.Join(vaultDir, "hot")
	if entries, err := os.ReadDir(hotDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			rep.HotFilesChecked++
			recs, err := ReadHotFile(filepath.Join(hotDir, e.Name()))
			if err != nil {
				rep.Issues = append(rep.Issues, fmt.Sprintf("corrupt hot file %s: %v", e.Name(), err))
				continue
			}
			for _, rec := range recs {
				rep.RecordsChecked++
				if rec.ContentSHA256 != "" && rec.Content != "" {
					if ComputeContentSHA256(rec.Content) != rec.ContentSHA256 {
						rep.HashMismatches++
						rep.Issues = append(rep.Issues, fmt.Sprintf("SHA256 mismatch in hot/%s ref=%s", e.Name(), rec.RefID))
					}
				}
			}
		}
	}

	rep.Healthy = len(rep.Issues) == 0 && rep.HashMismatches == 0
	return rep, nil
}

// Export writes all live (non-tombstoned, latest per ref_id) records as standard JSONL.
func Export(vaultDir, targetNS string, isDeleted IsDeletedFn, out io.Writer) (int, error) {
	w := bufio.NewWriter(out)
	enc := json.NewEncoder(w)
	count := 0
	err := visitLiveRecords(vaultDir, targetNS, isDeleted, func(rec model.Record) error {
		if err := enc.Encode(rec); err != nil {
			return err
		}
		count++
		return nil
	})
	if err != nil {
		return count, err
	}
	return count, w.Flush()
}

// Grep streams & decompresses packs + hot files directly (bypassing FTS5) for 100% lossless regex verification.
func Grep(vaultDir, pattern, targetNS string, caseInsensitive bool, isDeleted IsDeletedFn, limit int) ([]model.Record, error) {
	if caseInsensitive && !strings.HasPrefix(pattern, "(?i)") {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid regex %q: %w", pattern, err)
	}
	stop := errors.New("grep limit reached")
	var matched []model.Record
	err = visitLiveRecords(vaultDir, targetNS, isDeleted, func(rec model.Record) error {
		if re.MatchString(rec.Content) || re.MatchString(rec.Summary) || re.MatchString(rec.SourcePath) {
			matched = append(matched, rec)
			if limit > 0 && len(matched) >= limit {
				return stop
			}
		}
		return nil
	})
	if err != nil && err != stop {
		return nil, err
	}
	return matched, nil
}

// visitLiveRecords resolves replacements before streaming the chosen bodies.
func visitLiveRecords(vaultDir, targetNS string, isDeleted IsDeletedFn, visit func(model.Record) error) error {
	discovered, err := DiscoverPacks(vaultDir)
	if err != nil {
		return err
	}
	reader, err := NewLocalReader(vaultDir, 16)
	if err != nil {
		return err
	}
	defer reader.Close()

	type location struct {
		file, ns    string
		block, item int
		hot         *model.Record
	}
	latest := make(map[string]location)
	var order []string
	seen := make(map[string]bool)

	addRec := func(rec model.Record, fallbackNS string, loc location) {
		ns := rec.Namespace
		if ns == "" {
			if fallbackNS != "" && fallbackNS != "default" {
				ns = fallbackNS
			} else {
				ns = inferRecordNS(rec.SourceType)
			}
			rec.Namespace = ns
		}
		if targetNS != "" && ns != targetNS {
			return
		}
		if isDeleted != nil && isDeleted(rec.RefID, ns, rec.TS) {
			delete(latest, rec.RefID)
			return
		}
		if !seen[rec.RefID] {
			seen[rec.RefID] = true
			order = append(order, rec.RefID)
		}
		loc.ns = ns
		latest[rec.RefID] = loc
	}

	for _, dp := range discovered {
		if targetNS != "" && dp.Namespace != targetNS && dp.Namespace != "default" {
			continue
		}
		if err := reader.IterPack(dp.PackFile, func(block, item int, rec model.Record) error {
			addRec(rec, dp.Namespace, location{file: dp.PackFile, block: block, item: item})
			return nil
		}); err != nil {
			return err
		}
	}

	hotDir := filepath.Join(vaultDir, "hot")
	if entries, err := os.ReadDir(hotDir); err == nil {
		var names []string
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			recs, err := ReadHotFile(filepath.Join(hotDir, name))
			if err != nil {
				return err
			}
			for _, rec := range recs {
				addRec(rec, "", location{hot: &rec})
			}
		}
	}

	for _, id := range order {
		loc, ok := latest[id]
		if !ok {
			continue
		}
		var rec model.Record
		if loc.hot != nil {
			rec = *loc.hot
		} else {
			rec, err = reader.ReadItem(loc.file, loc.block, loc.item)
			if err != nil {
				return err
			}
			if rec.RefID != id {
				return fmt.Errorf("source changed for %s", id)
			}
		}
		rec.Namespace = loc.ns
		if err := visit(rec); err != nil {
			return err
		}
	}
	return nil
}
