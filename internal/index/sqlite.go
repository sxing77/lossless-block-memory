package index

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/pack"
	"github.com/lossless-block-memory/lbm/internal/tokenizer"
	"github.com/lossless-block-memory/lbm/internal/vault"
	_ "modernc.org/sqlite"
)

// Do not expose lifecycle rows to older clients through their search cache.
const IndexDBName = "index-v2.sqlite"

// DBPath returns the path to .cache/index-v2.sqlite inside a vault.
func DBPath(v *VaultAlias) string {
	return filepath.Join(v.RootDir, ".cache", IndexDBName)
}

type VaultAlias = vault.Vault

// Open opens (and ensures schema on) the derived SQLite FTS5 index database.
func Open(v *vault.Vault) (*sql.DB, error) {
	cacheDir := filepath.Join(v.RootDir, ".cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(cacheDir, IndexDBName)
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)", filepath.ToSlash(dbPath))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := initSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func initSchema(db *sql.DB) error {
	schema := `
CREATE TABLE IF NOT EXISTS chunks (
    ref_id         TEXT PRIMARY KEY,
    kind           TEXT NOT NULL,
    namespace      TEXT DEFAULT 'kb',
    pack_file      TEXT NOT NULL,
    block_idx      INTEGER NOT NULL,
    item_idx       INTEGER NOT NULL,
    ts             INTEGER DEFAULT 0,
    source_type    TEXT DEFAULT '',
    source_path    TEXT DEFAULT '',
    locator        TEXT DEFAULT '',
    extract_method TEXT DEFAULT '',
    extract_conf   REAL DEFAULT 1.0,
    status         TEXT DEFAULT 'ok',
    fail_reason    TEXT DEFAULT '',
    session_id     TEXT DEFAULT '',
    seq            INTEGER DEFAULT 0,
    speakers       TEXT DEFAULT '',
    tags           TEXT DEFAULT '',
    summary        TEXT DEFAULT '',
    content_sha256 TEXT DEFAULT '',
    preview        TEXT DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_chunks_session_seq ON chunks(session_id, seq);
CREATE INDEX IF NOT EXISTS idx_chunks_ts ON chunks(ts);
CREATE INDEX IF NOT EXISTS idx_chunks_type ON chunks(source_type);
CREATE INDEX IF NOT EXISTS idx_chunks_status ON chunks(status);
CREATE INDEX IF NOT EXISTS idx_chunks_kind ON chunks(kind);

CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(
    ref_id UNINDEXED,
    tokens,
    tokenize = 'unicode61'
);

CREATE TABLE IF NOT EXISTS meta_kv (
    k TEXT PRIMARY KEY,
    v TEXT
);

CREATE TABLE IF NOT EXISTS access_stats (
    ref_id           TEXT PRIMARY KEY,
    recall_count     INTEGER DEFAULT 0,
    last_recalled_ts INTEGER DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_access_recall ON access_stats(recall_count DESC, last_recalled_ts DESC);
`
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	// Seamless migration for pre-v0.2 index.sqlite databases lacking `namespace` column
	var colCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chunks') WHERE name = 'namespace'`).Scan(&colCount)
	if colCount == 0 {
		if _, err := db.Exec(`ALTER TABLE chunks ADD COLUMN namespace TEXT DEFAULT 'kb'`); err != nil {
			return err
		}
	}
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_chunks_ns ON chunks(namespace)`)
	return nil
}

// RebuildStats summarizes a full index rebuild.
type RebuildStats struct {
	PackItems   int
	HotItems    int
	LedgerItems int
	AssetItems  int
	PinItems    int
	Unreadable  int
	DurationMs  int64
}

// Seed recall counters once. Only counters are portable across versions,
// never FTS rows or record offsets. The legacy cache may be absent.
func seedLegacyStats(v *vault.Vault, tx *sql.Tx) error {
	var initialized int
	if err := tx.QueryRow("SELECT count(*) FROM meta_kv WHERE k='last_sync'").Scan(&initialized); err != nil || initialized != 0 {
		return err
	}
	stmt, err := tx.Prepare("INSERT OR IGNORE INTO access_stats(ref_id,recall_count,last_recalled_ts) VALUES(?,?,?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	return visitLegacyStats(v, func(id string, n, ts int64) error {
		_, err := stmt.Exec(id, n, ts)
		return err
	})
}

func visitLegacyStats(v *vault.Vault, visit func(string, int64, int64) error) error {
	path := filepath.Join(v.RootDir, ".cache", "index.sqlite")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	legacy, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer legacy.Close()
	var tables int
	if err := legacy.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='table' AND name='access_stats'").Scan(&tables); err != nil || tables == 0 {
		return err
	}
	rows, err := legacy.Query("SELECT ref_id,recall_count,last_recalled_ts FROM access_stats WHERE recall_count>0")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n, ts int64
		if err := rows.Scan(&id, &n, &ts); err != nil {
			return err
		}
		if err := visit(id, n, ts); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Rebuild reconstructs .cache/index-v2.sqlite cleanly under a cross-process vault lock.
func Rebuild(v *vault.Vault) (RebuildStats, error) {
	var stats RebuildStats
	err := vault.WithLock(v.RootDir, 15*time.Second, func() error {
		var rerr error
		stats, rerr = rebuildUnlocked(v)
		return rerr
	})
	return stats, err
}

func rebuildUnlocked(v *vault.Vault) (RebuildStats, error) {
	start := time.Now()
	cacheDir := filepath.Join(v.RootDir, ".cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return RebuildStats{}, err
	}

	// Rebuild cleanly in-place inside a single transaction (fast and Windows file-lock friendly)
	db, err := Open(v)
	if err != nil {
		return RebuildStats{}, err
	}
	defer db.Close()

	tx, err := db.Begin()
	if err != nil {
		return RebuildStats{}, err
	}
	defer tx.Rollback()

	if err := seedLegacyStats(v, tx); err != nil {
		return RebuildStats{}, fmt.Errorf("read legacy recall statistics: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM chunks; DELETE FROM chunks_fts;`); err != nil {
		return RebuildStats{}, err
	}

	stmtChunk, err := tx.Prepare(`
INSERT OR REPLACE INTO chunks (
    ref_id, kind, namespace, pack_file, block_idx, item_idx, ts, source_type, source_path,
    locator, extract_method, extract_conf, status, fail_reason, session_id, seq,
    speakers, tags, summary, content_sha256, preview
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return RebuildStats{}, err
	}
	defer stmtChunk.Close()

	stmtDelFTSByRowID, err := tx.Prepare(`DELETE FROM chunks_fts WHERE rowid = ?`)
	if err != nil {
		return RebuildStats{}, err
	}
	defer stmtDelFTSByRowID.Close()

	stmtFTS, err := tx.Prepare(`INSERT INTO chunks_fts (ref_id, tokens) VALUES (?, ?)`)
	if err != nil {
		return RebuildStats{}, err
	}
	defer stmtFTS.Close()

	tombstones, err := vault.LoadTombstones(v)
	if err != nil {
		return RebuildStats{}, err
	}

	// Track ref_id -> chunks_fts rowid in memory for O(1) deduplication (avoids O(N^2) UNINDEXED scan)
	ftsRowIDs := make(map[string]int64)
	var stats RebuildStats

	insertRow := func(
		refID, kind, namespace, packFile string, blockIdx, itemIdx int,
		ts int64, sourceType, sourcePath, locator, method string, conf float64,
		status, failReason, sessionID string, seq int,
		speakers, tags, summary, sha, preview, indexText string,
	) error {
		if namespace == "" {
			namespace = vault.InferNamespace(sourceType)
		}
		if (kind == "pack" || kind == "hot") && tombstones.IsDeleted(refID, namespace, ts) {
			return nil
		}
		if status == "" {
			status = "ok"
		}
		if status == "unreadable" {
			stats.Unreadable++
		}
		if _, err := stmtChunk.Exec(
			refID, kind, namespace, packFile, blockIdx, itemIdx, ts, sourceType, sourcePath,
			locator, method, conf, status, failReason, sessionID, seq,
			speakers, tags, summary, sha, preview,
		); err != nil {
			return err
		}
		if prevRowID, exists := ftsRowIDs[refID]; exists {
			if _, err := stmtDelFTSByRowID.Exec(prevRowID); err != nil {
				return err
			}
		}
		toks := tokenizer.TokenizeForIndex(indexText)
		res, err := stmtFTS.Exec(refID, toks)
		if err != nil {
			return err
		}
		if rid, err := res.LastInsertId(); err == nil {
			ftsRowIDs[refID] = rid
		}
		return nil
	}

	// 1. Sealed packs discovered directly from packs/ & packs/<ns>/ (zero reliance on manifest.json!)
	discoveredPacks, err := pack.DiscoverPacks(v.RootDir)
	if err != nil {
		return RebuildStats{}, err
	}
	reader, err := pack.NewLocalReader(v.RootDir, 32)
	if err != nil {
		return RebuildStats{}, err
	}
	defer reader.Close()

	for _, dp := range discoveredPacks {
		err := reader.IterPack(dp.PackFile, func(blockIdx, itemIdx int, rec model.Record) error {
			if rec.Namespace == "" && dp.Namespace != "" && dp.Namespace != "default" {
				rec.Namespace = dp.Namespace
			}
			stats.PackItems++
			return insertRecord(insertRow, "pack", dp.PackFile, blockIdx, itemIdx, rec)
		})
		if err != nil {
			return RebuildStats{}, fmt.Errorf("index pack %s: %w", dp.PackFile, err)
		}
	}

	// 2. Unsealed hot/*.jsonl
	hotDir := filepath.Join(v.RootDir, "hot")
	if entries, err := os.ReadDir(hotDir); err == nil {
		var names []string
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			rel := filepath.ToSlash(filepath.Join("hot", name))
			recs, err := pack.ReadHotFile(filepath.Join(hotDir, name))
			if err != nil {
				return RebuildStats{}, err
			}
			for i, rec := range recs {
				stats.HotItems++
				if err := insertRecord(insertRow, "hot", rel, -1, i, rec); err != nil {
					return RebuildStats{}, err
				}
			}
		}
	}

	// 3. Ledger events (decisions + task results/notes)
	ledgerEvents, err := vault.LoadAllLedgerEvents(v)
	if err != nil {
		return RebuildStats{}, err
	}
	for _, lfe := range ledgerEvents {
		ev := lfe.Event
		if ev.Kind == "task" && ev.Status == "pending" && ev.Summary == "" && ev.Note == "" && len(ev.Payload) == 0 {
			// Skip bare pending stubs if they carry no extra text beyond task_id/title; still index if title exists
			if ev.Title == "" {
				continue
			}
		}
		payloadText := ""
		if len(ev.Payload) > 0 {
			if b, err := json.Marshal(ev.Payload); err == nil {
				payloadText = string(b)
			}
		}
		summary := ev.Summary
		if summary == "" {
			if ev.TaskID != "" {
				summary = fmt.Sprintf("[%s:%s] %s %s", ev.TaskID, ev.Status, ev.Title, ev.Note)
			} else {
				summary = ev.Note
			}
		}
		summary = strings.TrimSpace(summary)
		indexText := strings.Join([]string{
			ev.TaskID, ev.Title, ev.Status, ev.Agent, ev.Summary, ev.Note, payloadText,
			strings.Join(ev.RefIDs, " "),
		}, " ")
		stype := "ledger"
		if ev.Kind == "decision" {
			stype = "decision"
		}
		stats.LedgerItems++
		if err := insertRow(
			ev.ID, "ledger", "notes", lfe.RelFile, -1, lfe.ItemIdx,
			ev.TS, stype, lfe.RelFile, ev.TaskID, "manual", 1.0,
			"ok", "", "ledger/"+ev.Kind, lfe.ItemIdx,
			ev.Agent, ev.Kind+","+ev.Status, truncatePreview(summary, 160), "",
			truncatePreview(strings.TrimSpace(summary+" "+payloadText), 240),
			indexText,
		); err != nil {
			return RebuildStats{}, err
		}
	}

	// 4. Assets sidecars
	assets, err := vault.LoadAllAssets(v)
	if err != nil {
		return RebuildStats{}, err
	}
	for i, sc := range assets {
		summary := sc.Description
		if summary == "" {
			summary = sc.FileName
		}
		if sc.Status == "unreadable" && sc.FailReason != "" {
			summary = fmt.Sprintf("[UNREADABLE] %s (%s)", sc.FileName, sc.FailReason)
		}
		indexText := strings.Join([]string{
			sc.SourcePath, sc.FileName, sc.Description, sc.Prompt, sc.OCRText,
			strings.Join(sc.Tags, " "), sc.FailReason,
		}, " ")
		preview := strings.TrimSpace(sc.Description)
		if preview == "" {
			preview = truncatePreview(sc.OCRText, 200)
		}
		if preview == "" {
			preview = sc.SourcePath
		}
		stats.AssetItems++
		if err := insertRow(
			sc.RefID, "asset", "kb", filepath.ToSlash(filepath.Join("assets", "sidecars", sc.SHA256+".json")), -1, i,
			sc.CreatedAt, "asset", sc.SourcePath, sc.MediaType, sc.ExtractMethod, sc.ExtractConf,
			sc.Status, sc.FailReason, filepath.ToSlash(filepath.Dir(sc.SourcePath)), i,
			"", strings.Join(sc.Tags, ","), truncatePreview(summary, 160), sc.SHA256,
			truncatePreview(preview, 240), indexText,
		); err != nil {
			return RebuildStats{}, err
		}
	}

	// 5. Lookup pins (large glossaries / entity tables indexed so `lbm search --type pin` finds them)
	pins, err := vault.LoadPins(v)
	if err != nil {
		return RebuildStats{}, err
	}
	_, lookupPins := vault.ActivePins(pins)
	for _, p := range lookupPins {
		lines := strings.Split(p.Body, "\n")
		for lineNo, rawLine := range lines {
			line := strings.TrimSpace(rawLine)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			refID := fmt.Sprintf("pin_%s_%d", p.Meta.ID, lineNo+1)
			stats.PinItems++
			if err := insertRow(
				refID, "pin_lookup", "notes", p.RelPath, -1, lineNo,
				0, "pin", p.RelPath, fmt.Sprintf("L%d", lineNo+1), "manual", 1.0,
				"ok", "", p.Meta.ID, lineNo+1,
				p.Meta.Author, strings.Join(p.Meta.Tags, ","), truncatePreview(line, 160), "",
				truncatePreview(line, 240), p.Meta.ID+" "+line,
			); err != nil {
				return RebuildStats{}, err
			}
		}
	}

	if _, err := tx.Exec(`INSERT OR REPLACE INTO meta_kv(k, v) VALUES ('last_sync', ?)`, model.NowRFC3339()); err != nil {
		return RebuildStats{}, err
	}

	if err := tx.Commit(); err != nil {
		return RebuildStats{}, err
	}
	now := time.Now()
	_ = os.Chtimes(filepath.Join(cacheDir, IndexDBName), now, now)
	stats.DurationMs = time.Since(start).Milliseconds()
	return stats, nil
}

func insertRecord(
	fn func(refID, kind, namespace, packFile string, blockIdx, itemIdx int, ts int64, sourceType, sourcePath, locator, method string, conf float64, status, failReason, sessionID string, seq int, speakers, tags, summary, sha, preview, indexText string) error,
	kind, packFile string, blockIdx, itemIdx int, rec model.Record,
) error {
	ns := rec.Namespace
	if ns == "" {
		ns = vault.InferNamespace(rec.SourceType)
	}
	speakers := strings.Join(rec.Speakers, ",")
	tags := strings.Join(rec.Tags, ",")
	summary := rec.Summary
	if summary == "" {
		summary = truncatePreview(rec.Content, 140)
	}
	if rec.Status == "unreadable" && summary == "" {
		summary = fmt.Sprintf("[UNREADABLE] %s (%s)", rec.SourcePath, rec.FailReason)
	}
	conf := rec.ExtractConf
	if conf == 0 && rec.ExtractMethod == "native" {
		conf = 1.0
	}
	// Crucial: index source_path + locator + speakers + tags + summary + content all together!
	indexText := strings.Join([]string{
		rec.SourcePath, rec.Locator, rec.SessionID, speakers, tags, rec.Summary, rec.Content, rec.FailReason,
	}, " ")
	preview := truncatePreview(rec.Content, 240)
	if preview == "" {
		preview = summary
	}
	return fn(
		rec.RefID, kind, ns, packFile, blockIdx, itemIdx,
		rec.TS, rec.SourceType, rec.SourcePath, rec.Locator, rec.ExtractMethod, conf,
		rec.Status, rec.FailReason, rec.SessionID, rec.Seq,
		speakers, tags, truncatePreview(summary, 160), rec.ContentSHA256, preview, indexText,
	)
}

func truncatePreview(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

// EnsureIndex opens the versioned index, automatically rebuilding if missing OR if any source file
// (pins/, hot/, ledger/, packs/, assets/sidecars/) was modified more recently than index.sqlite
// (e.g., synced from another computer via cloud drive or git pull).
func EnsureIndex(v *vault.Vault) (*sql.DB, error) {
	dbPath := filepath.Join(v.RootDir, ".cache", IndexDBName)
	info, err := os.Stat(dbPath)
	if os.IsNotExist(err) {
		if _, err := Rebuild(v); err != nil {
			return nil, err
		}
		return Open(v)
	}
	if err != nil {
		return nil, err
	}
	if !isVaultNewerThan(v.RootDir, info.ModTime()) {
		db, err := Open(v)
		if err != nil {
			return nil, err
		}
		var ready int
		err = db.QueryRow("SELECT count(*) FROM meta_kv WHERE k='last_sync'").Scan(&ready)
		if err == nil && ready > 0 {
			return db, nil
		}
		db.Close()
		if err != nil {
			return nil, err
		}
	}

	if _, err := Rebuild(v); err != nil {
		return nil, err
	}
	return Open(v)
}

func isVaultNewerThan(rootDir string, dbModTime time.Time) bool {
	dirs := []string{
		"pins",
		"hot",
		"ledger",
		"packs",
		filepath.Join("assets", "sidecars"),
	}
	newer := false
	for _, rel := range dirs {
		full := filepath.Join(rootDir, rel)
		_ = filepath.WalkDir(full, func(_ string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || newer {
				return nil
			}
			if info, err := d.Info(); err == nil && info.ModTime().After(dbModTime) {
				newer = true
				return filepath.SkipAll
			}
			return nil
		})
		if newer {
			return true
		}
	}
	return false
}

// AppendHotRecords incrementally inserts newly appended hot records into index.sqlite
// in O(K) (~2-5ms) under a cross-process vault lock.
func AppendHotRecords(v *vault.Vault, hotRelFile string, startItemIdx int, recs []model.Record) error {
	if len(recs) == 0 {
		return nil
	}
	return vault.WithLock(v.RootDir, 10*time.Second, func() error {
		return appendHotRecordsUnlocked(v, hotRelFile, startItemIdx, recs)
	})
}

func appendHotRecordsUnlocked(v *vault.Vault, hotRelFile string, startItemIdx int, recs []model.Record) error {
	db, err := Open(v)
	if err != nil {
		return err
	}
	var ready int
	if err := db.QueryRow("SELECT count(*) FROM meta_kv WHERE k='last_sync'").Scan(&ready); err != nil {
		db.Close()
		return err
	}
	if ready == 0 {
		db.Close()
		_, err := rebuildUnlocked(v)
		return err
	}
	defer db.Close()

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmtChunk, err := tx.Prepare(`
INSERT OR REPLACE INTO chunks (
    ref_id, kind, namespace, pack_file, block_idx, item_idx, ts, source_type, source_path,
    locator, extract_method, extract_conf, status, fail_reason, session_id, seq,
    speakers, tags, summary, content_sha256, preview
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmtChunk.Close()

	stmtExists, err := tx.Prepare(`SELECT 1 FROM chunks WHERE ref_id = ? LIMIT 1`)
	if err != nil {
		return err
	}
	defer stmtExists.Close()

	stmtDelFTS, err := tx.Prepare(`DELETE FROM chunks_fts WHERE ref_id = ?`)
	if err != nil {
		return err
	}
	defer stmtDelFTS.Close()

	stmtFTS, err := tx.Prepare(`INSERT INTO chunks_fts (ref_id, tokens) VALUES (?, ?)`)
	if err != nil {
		return err
	}
	defer stmtFTS.Close()

	insertRow := func(
		refID, kind, namespace, packFile string, blockIdx, itemIdx int,
		ts int64, sourceType, sourcePath, locator, method string, conf float64,
		status, failReason, sessionID string, seq int,
		speakers, tags, summary, sha, preview, indexText string,
	) error {
		if namespace == "" {
			namespace = vault.InferNamespace(sourceType)
		}
		if status == "" {
			status = "ok"
		}
		var exists int
		alreadyExists := stmtExists.QueryRow(refID).Scan(&exists) == nil
		if _, err := stmtChunk.Exec(
			refID, kind, namespace, packFile, blockIdx, itemIdx, ts, sourceType, sourcePath,
			locator, method, conf, status, failReason, sessionID, seq,
			speakers, tags, summary, sha, preview,
		); err != nil {
			return err
		}
		if alreadyExists {
			// Only scan UNINDEXED chunks_fts when replacing an existing ref_id; brand-new appends stay O(1)!
			_, _ = stmtDelFTS.Exec(refID)
		}
		toks := tokenizer.TokenizeForIndex(indexText)
		if _, err := stmtFTS.Exec(refID, toks); err != nil {
			return err
		}
		return nil
	}

	for i, rec := range recs {
		if err := insertRecord(insertRow, "hot", hotRelFile, -1, startItemIdx+i, rec); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	now := time.Now()
	_ = os.Chtimes(filepath.Join(v.RootDir, ".cache", IndexDBName), now, now)
	return nil
}

// ExistingRefInfo holds lightweight metadata for dedup checks during ingest.
type ExistingRefInfo struct {
	ContentSHA256 string
	Summary       string
}

// LookupExistingRefs returns a map of ref_id -> ExistingRefInfo for any ref_ids already present in chunks.
func LookupExistingRefs(v *vault.Vault, refIDs []string) (map[string]ExistingRefInfo, error) {
	out := make(map[string]ExistingRefInfo)
	if len(refIDs) == 0 {
		return out, nil
	}
	db, err := EnsureIndex(v)
	if err != nil {
		return out, err
	}
	defer db.Close()

	// Query in batches of 500 to stay well under SQLite variable limits
	const batchSize = 500
	for start := 0; start < len(refIDs); start += batchSize {
		end := start + batchSize
		if end > len(refIDs) {
			end = len(refIDs)
		}
		batch := refIDs[start:end]
		ph := make([]string, len(batch))
		args := make([]any, len(batch))
		for i, id := range batch {
			ph[i] = "?"
			args[i] = id
		}
		q := "SELECT ref_id, content_sha256, summary FROM chunks WHERE ref_id IN (" + strings.Join(ph, ",") + ")"
		rows, err := db.Query(q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, sha, sum string
			if err := rows.Scan(&id, &sha, &sum); err == nil {
				out[id] = ExistingRefInfo{ContentSHA256: sha, Summary: sum}
			}
		}
		rows.Close()
	}
	return out, nil
}

// MemoryMapInfo holds compact aggregate stats for `lbm brief`.
type MemoryMapInfo struct {
	TotalChunks int            `json:"total_chunks"`
	ByType      map[string]int `json:"by_type"`
	TopSpeakers []string       `json:"top_speakers,omitempty"`
	TopSessions []string       `json:"top_sessions,omitempty"`
	MinTS       int64          `json:"min_ts,omitempty"`
	MaxTS       int64          `json:"max_ts,omitempty"`
	Unreadable  int            `json:"unreadable"`
}

// BuildMemoryMap computes a compact Memory Map summary directly from SQLite.
func BuildMemoryMap(v *vault.Vault) (MemoryMapInfo, error) {
	db, err := EnsureIndex(v)
	if err != nil {
		return MemoryMapInfo{}, err
	}
	defer db.Close()

	info := MemoryMapInfo{
		ByType: make(map[string]int),
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM chunks`).Scan(&info.TotalChunks)
	_ = db.QueryRow(`SELECT COUNT(*) FROM chunks WHERE status = 'unreadable'`).Scan(&info.Unreadable)
	_ = db.QueryRow(`SELECT COALESCE(MIN(ts), 0), COALESCE(MAX(ts), 0) FROM chunks WHERE ts > 0`).Scan(&info.MinTS, &info.MaxTS)

	rows, err := db.Query(`SELECT source_type, COUNT(*) FROM chunks WHERE source_type != '' GROUP BY source_type ORDER BY COUNT(*) DESC`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var t string
			var c int
			if err := rows.Scan(&t, &c); err == nil {
				info.ByType[t] = c
			}
		}
	}

	// Top speakers
	spCounts := make(map[string]int)
	sRows, err := db.Query(`SELECT speakers FROM chunks WHERE speakers != '' AND kind IN ('pack','hot')`)
	if err == nil {
		defer sRows.Close()
		for sRows.Next() {
			var sp string
			if err := sRows.Scan(&sp); err == nil {
				for _, part := range strings.Split(sp, ",") {
					p := strings.TrimSpace(part)
					if p != "" {
						spCounts[p]++
					}
				}
			}
		}
	}
	info.TopSpeakers = topNKeys(spCounts, 8)

	// Top sessions
	sesRows, err := db.Query(`SELECT session_id, COUNT(*) FROM chunks WHERE session_id != '' AND kind IN ('pack','hot') GROUP BY session_id ORDER BY COUNT(*) DESC LIMIT 8`)
	if err == nil {
		defer sesRows.Close()
		for sesRows.Next() {
			var sid string
			var cnt int
			if err := sesRows.Scan(&sid, &cnt); err == nil {
				info.TopSessions = append(info.TopSessions, fmt.Sprintf("%s(%d)", sid, cnt))
			}
		}
	}

	return info, nil
}

func topNKeys(m map[string]int, n int) []string {
	type kv struct {
		k string
		v int
	}
	arr := make([]kv, 0, len(m))
	for k, v := range m {
		arr = append(arr, kv{k, v})
	}
	sort.Slice(arr, func(i, j int) bool {
		if arr[i].v != arr[j].v {
			return arr[i].v > arr[j].v
		}
		return arr[i].k < arr[j].k
	})
	if len(arr) > n {
		arr = arr[:n]
	}
	out := make([]string, len(arr))
	for i, x := range arr {
		out[i] = x.k
	}
	return out
}

// NoteTOCEntry represents one compact resident-index entry for `lbm brief` (MFlashKV-inspired thin index).
type NoteTOCEntry struct {
	RefID       string `json:"ref_id"`
	Vault       string `json:"vault,omitempty"`
	Namespace   string `json:"namespace"`
	TS          int64  `json:"ts"`
	RecallCount int    `json:"recall_count,omitempty"`
	Title       string `json:"title"`
}

// HotChatCandidate represents a chat record recalled repeatedly, suitable for promotion into notes/pins.
type HotChatCandidate struct {
	RefID       string `json:"ref_id"`
	TS          int64  `json:"ts"`
	SessionID   string `json:"session_id,omitempty"`
	RecallCount int    `json:"recall_count"`
	Preview     string `json:"preview"`
}

// RecordRecallHits increments local access utility counts for explicitly recalled target ref_ids.
// Stored in derived .cache/index-v2.sqlite (survives Rebuild, zero Git sync pollution).
func RecordRecallHits(v *vault.Vault, refIDs []string) {
	if v == nil || len(refIDs) == 0 {
		return
	}
	db, err := Open(v)
	if err != nil {
		return
	}
	defer db.Close()

	tx, err := db.Begin()
	if err != nil {
		return
	}
	stmt, err := tx.Prepare(`
INSERT INTO access_stats (ref_id, recall_count, last_recalled_ts)
VALUES (?, 1, ?)
ON CONFLICT(ref_id) DO UPDATE SET
    recall_count = recall_count + 1,
    last_recalled_ts = excluded.last_recalled_ts`)
	if err != nil {
		_ = tx.Rollback()
		return
	}
	defer stmt.Close()

	now := time.Now().Unix()
	seen := make(map[string]bool, len(refIDs))
	for _, id := range refIDs {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		_, _ = stmt.Exec(id, now)
	}
	_ = tx.Commit()
}

// LoadRecallCounts protects items read by either client from --prune-stash.
// Legacy counts may already be seeded, so use max rather than adding them.
func LoadRecallCounts(v *vault.Vault) (map[string]int, error) {
	out := make(map[string]int)
	db, err := EnsureIndex(v)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT ref_id,recall_count FROM access_stats WHERE recall_count>0")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var count int
		if err := rows.Scan(&id, &count); err != nil {
			return nil, err
		}
		out[id] = count
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	err = visitLegacyStats(v, func(id string, n, _ int64) error {
		out[id] = max(out[id], int(n))
		return nil
	})
	return out, err
}

// ListNotesTOC returns a compact resident table-of-contents of active notes/decisions
// prioritized by recall utility and recency for `lbm brief`.
func ListNotesTOC(v *vault.Vault, vaultLabel string, limit int) []NoteTOCEntry {
	if v == nil {
		return nil
	}
	if limit <= 0 {
		limit = 10
	}
	db, err := EnsureIndex(v)
	if err != nil {
		return nil
	}
	defer db.Close()

	rows, err := db.Query(`
SELECT c.ref_id, c.namespace, c.ts, COALESCE(a.recall_count, 0) AS rc, c.summary, c.preview
FROM chunks c
LEFT JOIN access_stats a ON a.ref_id = c.ref_id
WHERE c.namespace = 'notes' AND c.kind IN ('pack','hot') AND c.status = 'ok'
ORDER BY rc DESC, c.ts DESC
LIMIT ?`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []NoteTOCEntry
	for rows.Next() {
		var e NoteTOCEntry
		var sum, pre string
		if err := rows.Scan(&e.RefID, &e.Namespace, &e.TS, &e.RecallCount, &sum, &pre); err != nil {
			continue
		}
		title := strings.TrimSpace(sum)
		if title == "" {
			title = strings.TrimSpace(pre)
		}
		title = strings.Join(strings.Fields(title), " ")
		runes := []rune(title)
		if len(runes) > 52 {
			title = string(runes[:52]) + "..."
		}
		e.Vault = vaultLabel
		e.Title = title
		out = append(out, e)
	}
	return out
}

// ListHotChatCandidates returns frequently recalled chat records (recall_count >= minRecalls)
// so `lbm digest` can suggest promoting them into durable notes or pins.
func ListHotChatCandidates(v *vault.Vault, minRecalls, limit int) []HotChatCandidate {
	if v == nil {
		return nil
	}
	if minRecalls <= 0 {
		minRecalls = 2
	}
	if limit <= 0 {
		limit = 5
	}
	db, err := EnsureIndex(v)
	if err != nil {
		return nil
	}
	defer db.Close()

	rows, err := db.Query(`
SELECT c.ref_id, c.ts, c.session_id, a.recall_count, c.summary, c.preview
FROM chunks c
JOIN access_stats a ON a.ref_id = c.ref_id
WHERE c.namespace = 'chat' AND c.kind IN ('pack','hot') AND a.recall_count >= ?
ORDER BY a.recall_count DESC, a.last_recalled_ts DESC
LIMIT ?`, minRecalls, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []HotChatCandidate
	for rows.Next() {
		var h HotChatCandidate
		var sum, pre string
		if err := rows.Scan(&h.RefID, &h.TS, &h.SessionID, &h.RecallCount, &sum, &pre); err != nil {
			continue
		}
		txt := strings.TrimSpace(pre)
		if txt == "" {
			txt = strings.TrimSpace(sum)
		}
		txt = strings.Join(strings.Fields(txt), " ")
		r := []rune(txt)
		if len(r) > 90 {
			txt = string(r[:90]) + "..."
		}
		h.Preview = txt
		out = append(out, h)
	}
	return out
}
