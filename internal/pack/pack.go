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

	"github.com/klauspost/compress/zstd"
	"github.com/lossless-block-memory/lbm/internal/model"
)

const ManifestFile = "manifest.json"

// ComputeContentSHA256 returns hex sha256 of content.
func ComputeContentSHA256(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// HotFilePath returns the device-sharded hot jsonl path inside vaultDir.
func HotFilePath(vaultDir, deviceID string) string {
	safe := sanitizeID(deviceID)
	if safe == "" {
		safe = "local"
	}
	return filepath.Join(vaultDir, "hot", fmt.Sprintf("active-%s.jsonl", safe))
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

// CountHotLines counts existing non-empty lines in a hot JSONL file (for incremental indexing offset).
func CountHotLines(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	n := 0
	for scanner.Scan() {
		if len(bytes.TrimSpace(scanner.Bytes())) > 0 {
			n++
		}
	}
	return n
}

// AppendHot appends records to the device's hot JSONL file.
func AppendHot(vaultDir, deviceID string, records []model.Record) (string, error) {
	hotDir := filepath.Join(vaultDir, "hot")
	if err := os.MkdirAll(hotDir, 0o755); err != nil {
		return "", err
	}
	path := HotFilePath(vaultDir, deviceID)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return "", err
	}
	defer f.Close()

	w := bufio.NewWriter(f)
	for _, rec := range records {
		if rec.ContentSHA256 == "" && rec.Content != "" {
			rec.ContentSHA256 = ComputeContentSHA256(rec.Content)
		}
		if rec.Status == "" {
			rec.Status = "ok"
		}
		line, err := json.Marshal(rec)
		if err != nil {
			return "", err
		}
		if _, err := w.Write(line); err != nil {
			return "", err
		}
		if err := w.WriteByte('\n'); err != nil {
			return "", err
		}
	}
	if err := w.Flush(); err != nil {
		return "", err
	}
	return path, nil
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
	scanner := bufio.NewScanner(f)
	// Support large single records up to 16MB
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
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

// Seal compresses hot/*.jsonl files into immutable .zstpack + .blocks.bin pairs.
// If force is false, it only seals when total hot bytes >= cfg.BlockMaxBytes.
func Seal(vaultDir string, cfg model.Config, force bool) (SealResult, error) {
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

	manifest, err := LoadManifest(vaultDir)
	if err != nil {
		return SealResult{}, err
	}

	res := SealResult{SealedFiles: len(hotFiles)}

	// Partition records into packs (each pack <= packMaxBytes raw)
	idx := 0
	for idx < len(allRecords) {
		var packRecs []model.Record
		var packRawBytes int64
		for idx < len(allRecords) {
			lineBytes, err := json.Marshal(allRecords[idx])
			if err != nil {
				return SealResult{}, err
			}
			lineLen := int64(len(lineBytes) + 1)
			if len(packRecs) > 0 && packRawBytes+lineLen > int64(packMaxBytes) {
				break
			}
			packRecs = append(packRecs, allRecords[idx])
			packRawBytes += lineLen
			idx++
		}

		entry, err := writeOnePack(packsDir, enc, packRecs, blockMaxBytes, blockMaxItems)
		if err != nil {
			return SealResult{}, err
		}
		manifest.Packs = append(manifest.Packs, entry)
		res.CreatedPacks = append(res.CreatedPacks, entry)
		res.TotalItems += entry.ItemCount
		res.RawBytes += entry.RawBytes
		res.PackBytes += entry.PackBytes
	}

	if err := SaveManifest(vaultDir, manifest); err != nil {
		return SealResult{}, err
	}

	// Archive sealed hot files into .cache/sealed_hot/ (7-day local rolling safety net, never synced to Git)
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
	stamp := time.Now().Format("20060102-150405")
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

func writeOnePack(packsDir string, enc *zstd.Encoder, recs []model.Record, blockMaxBytes, blockMaxItems int) (model.PackEntry, error) {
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
	packID := fmt.Sprintf("p-%s-%s", time.Now().Format("20060102"), shortHash)

	packFile := packID + ".zstpack"
	blocksFile := packID + ".blocks.bin"

	// Ensure unique filename if same second + same content
	if _, err := os.Stat(filepath.Join(packsDir, packFile)); err == nil {
		packID = fmt.Sprintf("p-%s-%s", time.Now().Format("20060102-150405"), hexSum[:8])
		packFile = packID + ".zstpack"
		blocksFile = packID + ".blocks.bin"
	}

	if err := os.WriteFile(filepath.Join(packsDir, packFile), packBytes, 0o644); err != nil {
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
	if err := os.WriteFile(filepath.Join(packsDir, blocksFile), offBuf.Bytes(), 0o644); err != nil {
		return model.PackEntry{}, err
	}

	return model.PackEntry{
		PackID:     packID,
		PackFile:   packFile,
		BlocksFile: blocksFile,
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
