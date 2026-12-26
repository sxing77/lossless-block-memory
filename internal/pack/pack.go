package pack

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

const ManifestFile = "manifest.json"

// ComputeContentSHA256 returns hex sha256 of content.
func ComputeContentSHA256(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// HotFilePath returns the device-sharded hot jsonl path inside vaultDir (legacy default).
func HotFilePath(vaultDir, deviceID string) string {
	safe := sanitizeID(deviceID)
	if safe == "" {
		safe = "local"
	}
	return filepath.Join(vaultDir, "hot", fmt.Sprintf("active-%s.jsonl", safe))
}

// HotFilePathNS returns the namespace- and device-sharded hot jsonl path inside vaultDir.
func HotFilePathNS(vaultDir, namespace, deviceID string) string {
	safeDev := sanitizeID(deviceID)
	if safeDev == "" {
		safeDev = "local"
	}
	safeNS := sanitizeID(namespace)
	if safeNS == "" {
		return HotFilePath(vaultDir, deviceID)
	}
	return filepath.Join(vaultDir, "hot", fmt.Sprintf("%s--%s.jsonl", safeNS, safeDev))
}

// DiscoveredPack represents a .zstpack discovered directly from disk (zero reliance on manifest.json).
type DiscoveredPack struct {
	Namespace  string // "chat" | "stash" | "notes" | "kb" | "default" (legacy root)
	PackFile   string // relative path under packs/, e.g. "kb/p-20261130-a1b2.zstpack" or legacy "p-20261128-xxxx.zstpack"
	BlocksFile string // relative path under packs/
	ModTime    time.Time
}

// DiscoverPacks walks packs/ (both legacy root and namespace subdirs) to find all immutable .zstpack files.
// Eliminates manifest.json as a single-file multi-device merge conflict point!
func DiscoverPacks(vaultDir string) ([]DiscoveredPack, error) {
	packsDir := filepath.Join(vaultDir, "packs")
	if _, err := os.Stat(packsDir); os.IsNotExist(err) {
		return nil, nil
	}
	var out []DiscoveredPack
	err := filepath.WalkDir(packsDir, func(p string, d os.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return werr
		}
		if !strings.HasSuffix(d.Name(), ".zstpack") {
			return nil
		}
		rel, err := filepath.Rel(packsDir, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		blocksRel := strings.TrimSuffix(relSlash, ".zstpack") + ".blocks.bin"
		if _, err := os.Stat(filepath.Join(packsDir, filepath.FromSlash(blocksRel))); err != nil {
			return nil // skip incomplete pack without blocks.bin
		}
		ns := "default"
		if idx := strings.IndexByte(relSlash, '/'); idx > 0 {
			ns = relSlash[:idx]
		}
		var mt time.Time
		if info, err := d.Info(); err == nil {
			mt = info.ModTime()
		}
		out = append(out, DiscoveredPack{
			Namespace:  ns,
			PackFile:   relSlash,
			BlocksFile: blocksRel,
			ModTime:    mt,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Sort chronologically by pack timestamp (p-YYYYMMDD-HHMMSS-... > legacy p-YYYYMMDD-...)
	// so newer replacements/moves on the same day ALWAYS win deterministically on Rebuild/Compact.
	sort.Slice(out, func(i, j int) bool {
		ki := packSortKey(filepath.Base(out[i].PackFile))
		kj := packSortKey(filepath.Base(out[j].PackFile))
		if ki != kj {
			return ki < kj
		}
		return out[i].PackFile < out[j].PackFile
	})
	return out, nil
}

func packSortKey(base string) string {
	// New format: p-YYYYMMDD-HHMMSS-<hash>.zstpack (len >= 20, dashes at 1, 10, 17)
	if len(base) >= 18 && strings.HasPrefix(base, "p-") && base[10] == '-' && base[17] == '-' && isAllDigits(base[2:10]) && isAllDigits(base[11:17]) {
		return base[2:10] + "-" + base[11:17] + "-" + base[18:]
	}
	// Legacy format: p-YYYYMMDD-<hash>.zstpack -> sorts before any timestamped pack on the same day
	if len(base) >= 12 && strings.HasPrefix(base, "p-") && base[10] == '-' && isAllDigits(base[2:10]) {
		return base[2:10] + "-000000-" + base[11:]
	}
	return base
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Bound scanning by the actual file, allowing recovery of older, escaped
// JSON lines that exceed the ingest limit. Scanner grows only as needed.
func hotScanner(f *os.File) *bufio.Scanner {
	s := bufio.NewScanner(f)
	limit := 16 << 20
	if st, err := f.Stat(); err == nil && st.Size() >= int64(limit) {
		limit = int(min(st.Size(), int64(^uint(0)>>1)-1)) + 1
	}
	s.Buffer(make([]byte, 64<<10), limit)
	return s
}

// CountHotLines counts existing non-empty lines in a hot JSONL file (for incremental indexing offset).
func CountHotLines(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	scanner := hotScanner(f)
	n := 0
	for scanner.Scan() {
		if len(bytes.TrimSpace(scanner.Bytes())) > 0 {
			n++
		}
	}
	return n
}

// AppendHot appends records to namespace- and device-sharded hot JSONL file(s) under a cross-process vault lock
// so concurrent background sealing (`_bg-seal`) can never race with or drop freshly appended hot lines.
func AppendHot(vaultDir, deviceID string, records []model.Record) (string, error) {
	lastPath, _, err := AppendHotWithOffset(vaultDir, deviceID, records)
	return lastPath, err
}

// AppendHotWithOffset atomically counts existing lines and appends records under vault.WithLock,
// returning the written hot file path and the exact 0-based starting line index for incremental indexing.
func AppendHotWithOffset(vaultDir, deviceID string, records []model.Record) (string, int, error) {
	if len(records) == 0 {
		return "", 0, nil
	}
	var path string
	var offset int
	err := vault.WithLock(vaultDir, 15*time.Second, func() error {
		var err error
		path, offset, err = AppendHotLocked(vaultDir, deviceID, records)
		return err
	})
	return path, offset, err
}

// AppendHotLocked requires the caller to hold vault.WithLock through indexing.
func AppendHotLocked(vaultDir, deviceID string, records []model.Record) (string, int, error) {
	var lastPath string
	var startIdx int
	hotDir := filepath.Join(vaultDir, "hot")
	if err := os.MkdirAll(hotDir, 0o755); err != nil {
		return "", 0, err
	}

	byNS := make(map[string][]model.Record)
	var nsOrder []string
	for _, rec := range records {
		// encoding/json replaces invalid byte sequences. Reject before hashing
		// and before writing any part of this batch.
		if !utf8.ValidString(rec.Content) {
			return "", 0, fmt.Errorf("record %q has invalid UTF-8 content", rec.RefID)
		}
		ns := rec.Namespace
		if ns == "" {
			ns = inferRecordNS(rec.SourceType)
			rec.Namespace = ns
		}
		if _, ok := byNS[ns]; !ok {
			nsOrder = append(nsOrder, ns)
		}
		byNS[ns] = append(byNS[ns], rec)
	}

	for _, ns := range nsOrder {
		path := HotFilePathNS(vaultDir, ns, deviceID)
		startIdx = CountHotLines(path)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return "", 0, err
		}
		w := bufio.NewWriter(f)
		for _, rec := range byNS[ns] {
			if rec.ContentSHA256 == "" && rec.Content != "" {
				rec.ContentSHA256 = ComputeContentSHA256(rec.Content)
			}
			if rec.Status == "" {
				rec.Status = "ok"
			}
			line, err := json.Marshal(rec)
			if err != nil {
				f.Close()
				return "", 0, err
			}
			if _, err := w.Write(line); err != nil {
				f.Close()
				return "", 0, err
			}
			if err := w.WriteByte('\n'); err != nil {
				f.Close()
				return "", 0, err
			}
		}
		if err := w.Flush(); err != nil {
			f.Close()
			return "", 0, err
		}
		if err := f.Close(); err != nil {
			return "", 0, err
		}
		lastPath = path
	}
	return lastPath, startIdx, nil
}

func inferRecordNS(sourceType string) string {
	switch strings.ToLower(strings.TrimSpace(sourceType)) {
	case "chat":
		return "chat"
	case "stash":
		return "stash"
	case "note", "notes", "decision":
		return "notes"
	default:
		return "kb"
	}
}

// LoadManifest reads packs/manifest.json (returning an empty manifest if absent).
func LoadManifest(vaultDir string) (model.PackManifest, error) {
	mPath := filepath.Join(vaultDir, "packs", ManifestFile)
	data, err := os.ReadFile(mPath)
	if os.IsNotExist(err) {
		return model.PackManifest{Version: 1}, nil
	}
	if err != nil {
		return model.PackManifest{}, err
	}
	var m model.PackManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return model.PackManifest{}, err
	}
	if m.Version == 0 {
		m.Version = 1
	}
	return m, nil
}

// SaveManifest atomically writes packs/manifest.json.
func SaveManifest(vaultDir string, m model.PackManifest) error {
	packsDir := filepath.Join(vaultDir, "packs")
	if err := os.MkdirAll(packsDir, 0o755); err != nil {
		return err
	}
	m.UpdatedAt = model.NowRFC3339()
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	mPath := filepath.Join(packsDir, ManifestFile)
	tmpPath := mPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpPath, mPath)
}

// ReadHotFile reads all records from a single hot/*.jsonl file.
func ReadHotFile(path string) ([]model.Record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var recs []model.Record
	scanner := hotScanner(f)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var r model.Record
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("parse hot record in %s: %w", path, err)
		}
		recs = append(recs, r)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return recs, nil
}

// SealResult reports what Seal produced.
type SealResult struct {
	SealedFiles  int
	CreatedPacks []model.PackEntry
	TotalItems   int
	RawBytes     int64
	PackBytes    int64
}

// NeedsSeal performs a fast, lock-free check (~0.05ms) to report whether hot/*.jsonl total size
// has reached the vault's seal threshold (cfg.BlockMaxBytes).
func NeedsSeal(vaultDir string, cfg model.Config) bool {
	hotDir := filepath.Join(vaultDir, "hot")
	entries, err := os.ReadDir(hotDir)
	if err != nil {
		return false
	}
	threshold := int64(cfg.BlockMaxBytes)
	if threshold <= 0 {
		threshold = 64 * 1024
	}
	var total int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if info, err := e.Info(); err == nil && info.Size() > 0 {
			total += info.Size()
			if total >= threshold {
				return true
			}
		}
	}
	return false
}

// Seal compresses hot/*.jsonl files into immutable .zstpack + .blocks.bin pairs under a cross-process vault lock.
// If force is false, it only seals when total hot bytes >= cfg.BlockMaxBytes.
func Seal(vaultDir string, cfg model.Config, force bool) (SealResult, error) {
	var res SealResult
	err := vault.WithLock(vaultDir, 15*time.Second, func() error {
		var serr error
		res, serr = sealUnlocked(vaultDir, cfg, force)
		return serr
	})
	return res, err
}

func sealUnlocked(vaultDir string, cfg model.Config, force bool) (SealResult, error) {
	hotDir := filepath.Join(vaultDir, "hot")
	entries, err := os.ReadDir(hotDir)
	if os.IsNotExist(err) {
		return SealResult{}, nil
	}
	if err != nil {
		return SealResult{}, err
	}

	var hotFiles []string
	var totalSize int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil || info.Size() == 0 {
			continue
		}
		hotFiles = append(hotFiles, filepath.Join(hotDir, e.Name()))
		totalSize += info.Size()
	}
	sort.Strings(hotFiles)
	if len(hotFiles) == 0 {
		return SealResult{}, nil
	}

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

	if !force && totalSize < int64(blockMaxBytes) {
		return SealResult{}, nil
	}

	var allRecords []model.Record
	for _, hf := range hotFiles {
		recs, err := ReadHotFile(hf)
		if err != nil {
			return SealResult{}, err
		}
		allRecords = append(allRecords, recs...)
	}
	if len(allRecords) == 0 {
		return SealResult{}, nil
	}

	packsDir := filepath.Join(vaultDir, "packs")
	if err := os.MkdirAll(packsDir, 0o755); err != nil {
		return SealResult{}, err
	}

	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return SealResult{}, err
	}
	defer enc.Close()

	// Group records strictly by namespace so unrelated topics NEVER mix in the same .zstpack!
	byNS := make(map[string][]model.Record)
	for _, rec := range allRecords {
		ns := rec.Namespace
		if ns == "" {
			ns = inferRecordNS(rec.SourceType)
			rec.Namespace = ns
		}
		byNS[ns] = append(byNS[ns], rec)
	}
	var nsKeys []string
	for k := range byNS {
		nsKeys = append(nsKeys, k)
	}
	sort.Strings(nsKeys)

	existing, err := DiscoverPacks(vaultDir)
	if err != nil {
		return SealResult{}, err
	}
	clock := newPackClock(existing)
	res := SealResult{SealedFiles: len(hotFiles)}

	for _, ns := range nsKeys {
		nsRecs := byNS[ns]
		nsPacksDir := filepath.Join(packsDir, ns)
		if err := os.MkdirAll(nsPacksDir, 0o755); err != nil {
			return SealResult{}, err
		}

		// Partition records into packs (each pack <= packMaxBytes raw)
		idx := 0
		for idx < len(nsRecs) {
			var packRecs []model.Record
			var packRawBytes int64
			for idx < len(nsRecs) {
				lineBytes, err := json.Marshal(nsRecs[idx])
				if err != nil {
					return SealResult{}, err
				}
				lineLen := int64(len(lineBytes) + 1)
				if len(packRecs) > 0 && packRawBytes+lineLen > int64(packMaxBytes) {
					break
				}
				packRecs = append(packRecs, nsRecs[idx])
				packRawBytes += lineLen
				idx++
			}

			entry, err := clock.writeOnePack(nsPacksDir, ns, enc, packRecs, blockMaxBytes, blockMaxItems)
			if err != nil {
				return SealResult{}, err
			}
			res.CreatedPacks = append(res.CreatedPacks, entry)
			res.TotalItems += entry.ItemCount
			res.RawBytes += entry.RawBytes
			res.PackBytes += entry.PackBytes
		}
	}

	// Zero-conflict design: do NOT write packs/manifest.json (packs are discovered directly from disk).
	// Archive sealed hot files into .cache/sealed_hot/ (7-day local rolling safety net, never synced to Git).
	if err := archiveSealedHotFiles(vaultDir, hotFiles); err != nil {
		return res, fmt.Errorf("seal succeeded but failed to archive hot files: %w", err)
	}
	return res, nil
}

func archiveSealedHotFiles(vaultDir string, hotFiles []string) error {
	archiveDir := filepath.Join(vaultDir, ".cache", "sealed_hot")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return err
	}
	stamp := time.Now().Format("20060102-150405.000000000")
	for _, hf := range hotFiles {
		dest := filepath.Join(archiveDir, fmt.Sprintf("%s-%s", stamp, filepath.Base(hf)))
		if err := os.Rename(hf, dest); err != nil {
			// Fallback: copy + remove if rename fails across mount/lock
			data, rerr := os.ReadFile(hf)
			if rerr != nil {
				return rerr
			}
			if werr := os.WriteFile(dest, data, 0o644); werr != nil {
				return werr
			}
			if rmErr := os.Remove(hf); rmErr != nil {
				return rmErr
			}
		}
	}
	// Rolling cleanup: prune sealed_hot backups older than 7 days (keep at most 50 newest)
	entries, err := os.ReadDir(archiveDir)
	if err != nil {
		return nil
	}
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	var kept []os.DirEntry
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(archiveDir, e.Name()))
		} else {
			kept = append(kept, e)
		}
	}
	if len(kept) > 50 {
		sort.Slice(kept, func(i, j int) bool { return kept[i].Name() < kept[j].Name() })
		for _, e := range kept[:len(kept)-50] {
			_ = os.Remove(filepath.Join(archiveDir, e.Name()))
		}
	}
	return nil
}

// Allocate sortable names while holding the vault lock. The z marker sorts
// after legacy hexadecimal suffixes, even on coarse or regressing clocks.
type packClock struct{ last time.Time }

func newPackClock(existing []DiscoveredPack) packClock {
	var c packClock
	for _, dp := range existing {
		name := filepath.Base(dp.PackFile)
		if len(name) < 18 || !strings.HasPrefix(name, "p-") {
			continue
		}
		stamp := name[2:17]
		if len(name) >= 29 && name[17:19] == "-z" && name[28] == '-' {
			stamp += "." + name[19:28]
		}
		if t, err := time.Parse("20060102-150405", stamp); err == nil && t.After(c.last) {
			c.last = t
		}
	}
	return c
}

func (c *packClock) next(now time.Time) string {
	// Use the existing local calendar convention, with a monotonic wall-clock floor.
	t := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), time.UTC)
	if !t.After(c.last) {
		t = c.last.Add(time.Nanosecond)
	}
	c.last = t
	return fmt.Sprintf("p-%s-z%09d", t.Format("20060102-150405"), t.Nanosecond())
}

func (clock *packClock) writeOnePack(nsPacksDir, ns string, enc *zstd.Encoder, recs []model.Record, blockMaxBytes, blockMaxItems int) (model.PackEntry, error) {
	var packBuf bytes.Buffer
	var offsets []uint64
	offsets = append(offsets, 0)

	var blockBuf bytes.Buffer
	blockItems := 0
	var rawTotal int64
	var minTS, maxTS int64

	flushBlock := func() {
		if blockBuf.Len() == 0 {
			return
		}
		compressed := enc.EncodeAll(blockBuf.Bytes(), nil)
		packBuf.Write(compressed)
		offsets = append(offsets, uint64(packBuf.Len()))
		blockBuf.Reset()
		blockItems = 0
	}

	for _, rec := range recs {
		if rec.ContentSHA256 == "" && rec.Content != "" {
			rec.ContentSHA256 = ComputeContentSHA256(rec.Content)
		}
		if rec.TS > 0 {
			if minTS == 0 || rec.TS < minTS {
				minTS = rec.TS
			}
			if rec.TS > maxTS {
				maxTS = rec.TS
			}
		}
		line, err := json.Marshal(rec)
		if err != nil {
			return model.PackEntry{}, err
		}
		lineWithNL := append(line, '\n')
		if blockItems > 0 && (blockItems >= blockMaxItems || blockBuf.Len()+len(lineWithNL) > blockMaxBytes) {
			flushBlock()
		}
		blockBuf.Write(lineWithNL)
		blockItems++
		rawTotal += int64(len(lineWithNL))
	}
	flushBlock()

	packBytes := packBuf.Bytes()
	sum := sha256.Sum256(packBytes)
	hexSum := hex.EncodeToString(sum[:])
	shortHash := hexSum[:8]
	packID := clock.next(time.Now()) + "-" + shortHash
	packFile := packID + ".zstpack"
	blocksFile := packID + ".blocks.bin"

	if err := os.WriteFile(filepath.Join(nsPacksDir, packFile), packBytes, 0o644); err != nil {
		return model.PackEntry{}, err
	}

	// Write uint64 LE offsets
	var offBuf bytes.Buffer
	offBuf.Grow(len(offsets) * 8)
	for _, off := range offsets {
		if err := binary.Write(&offBuf, binary.LittleEndian, off); err != nil {
			return model.PackEntry{}, err
		}
	}
	if err := os.WriteFile(filepath.Join(nsPacksDir, blocksFile), offBuf.Bytes(), 0o644); err != nil {
		return model.PackEntry{}, err
	}

	relPack := packFile
	relBlocks := blocksFile
	if ns != "" && ns != "default" {
		relPack = ns + "/" + packFile
		relBlocks = ns + "/" + blocksFile
	}

	return model.PackEntry{
		PackID:     packID,
		Namespace:  ns,
		PackFile:   relPack,
		BlocksFile: relBlocks,
		BlockCount: len(offsets) - 1,
		ItemCount:  len(recs),
		RawBytes:   rawTotal,
		PackBytes:  int64(len(packBytes)),
		MinTS:      minTS,
		MaxTS:      maxTS,
		SHA256:     hexSum,
		CreatedAt:  model.NowRFC3339(),
	}, nil
}
