package cli_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	_ "modernc.org/sqlite"
)

// Reproduces lbm-storage-design-issues.md:
// 1. Re-ingesting identical 200 records skips duplicates (0 physical growth, 0 FTS duplication)
// 2. Re-ingesting modified summaries without --replace skips conflicts safely
// 3. Re-ingesting with --replace updates cleanly and Rebuild keeps chunks == chunks_fts == 200 (no double hits!)
// 4. Sealed hot files are archived to .cache/sealed_hot/ instead of silently deleted
func TestBugfix_IdempotentIngestReplaceAndFTSDedup(t *testing.T) {
	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "dedup-repo")
	_ = os.MkdirAll(projDir, 0o755)
	mustRunLBM(t, "", "init", "--dir", projDir, "--name", "dedup-test", "--no-inherit")

	writeBatch := func(path, sumPrefix string) {
		var buf bytes.Buffer
		for i := 1; i <= 200; i++ {
			rec := model.Record{
				RefID:      fmt.Sprintf("c_y_%03d", i),
				TS:         1795900000 + int64(i),
				SourceType: "doc",
				SessionID:  "kb_batch",
				Seq:        i,
				Summary:    fmt.Sprintf("%s 条目%d", sumPrefix, i),
				Content:    fmt.Sprintf("知识库原文内容编号 %03d，用于幂等去重与 FTS 唯一性回归验证。", i),
			}
			b, _ := json.Marshal(rec)
			buf.Write(b)
			buf.WriteByte('\n')
		}
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	batchV1 := filepath.Join(tmp, "v1.jsonl")
	batchV2 := filepath.Join(tmp, "v2.jsonl")
	writeBatch(batchV1, "初版摘要")
	writeBatch(batchV2, "修正后摘要")

	// 1. First ingest + seal
	out1 := mustRunLBM(t, "", "ingest", "--vault", projDir, "--jsonl", batchV1, "--seal")
	if !strings.Contains(out1, "Ingested 200 record(s)") {
		t.Fatalf("unexpected 1st ingest output: %s", out1)
	}

	// Check sealed_hot retention safety net
	sealedHot, err := os.ReadDir(filepath.Join(projDir, ".lbm", ".cache", "sealed_hot"))
	if err != nil || len(sealedHot) == 0 {
		t.Fatalf("expected sealed hot backup in .cache/sealed_hot/, err=%v count=%d", err, len(sealedHot))
	}

	// 2. Second ingest of IDENTICAL batch -> MUST skip all 200!
	out2 := mustRunLBM(t, "", "ingest", "--vault", projDir, "--jsonl", batchV1, "--seal")
	if !strings.Contains(out2, "Ingested 0 record(s)") || !strings.Contains(out2, "skipped 200 duplicate") {
		t.Fatalf("expected 200 duplicates skipped, got: %s", out2)
	}

	// 3. Re-ingest modified summaries WITHOUT --replace -> MUST skip conflicts and preserve v1!
	outConflict := mustRunLBM(t, "", "ingest", "--vault", projDir, "--jsonl", batchV2, "--seal")
	if !strings.Contains(outConflict, "Ingested 0 record(s)") || !strings.Contains(outConflict, "200 modified conflict") {
		t.Fatalf("expected 200 modified conflicts skipped without --replace, got: %s", outConflict)
	}

	// 4. Re-ingest modified summaries WITH --replace -> MUST update to v2 and keep chunks_fts == 200!
	outReplace := mustRunLBM(t, "", "ingest", "--vault", projDir, "--jsonl", batchV2, "--replace", "--seal")
	if !strings.Contains(outReplace, "Ingested 200 record(s)") || !strings.Contains(outReplace, "replaced=200") {
		t.Fatalf("expected 200 replaced with --replace, got: %s", outReplace)
	}

	// Force full Rebuild via `lbm sync` and directly verify SQLite row counts: chunks == chunks_fts == 200!
	mustRunLBM(t, "", "sync", "--vault", projDir)
	dbPath := filepath.Join(projDir, ".lbm", ".cache", index.IndexDBName)
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var chunkCount, ftsCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM chunks`).Scan(&chunkCount)
	_ = db.QueryRow(`SELECT COUNT(*) FROM chunks_fts`).Scan(&ftsCount)
	if chunkCount != 200 || ftsCount != 200 {
		t.Fatalf("expected chunks=200 and chunks_fts=200 (zero FTS duplication), got chunks=%d fts=%d", chunkCount, ftsCount)
	}

	// Search for 条目7 -> MUST return exactly 1 hit with updated v2 summary!
	sJSON := mustRunLBM(t, "", "search", "--vault", projDir, "--json", "条目7")
	var sRes index.SearchResult
	if err := json.Unmarshal([]byte(sJSON), &sRes); err != nil {
		t.Fatal(err)
	}
	if sRes.TotalHits != 1 || sRes.Hits[0].RefID != "c_y_007" || !strings.Contains(sRes.Hits[0].Summary, "修正后摘要") {
		t.Fatalf("expected exactly 1 updated hit for c_y_007, got: %+v", sRes.Hits)
	}
}

// Reproduces lbm-fts-issues.md:
// - MPP matches mpp, mppt, mppt_power (exact hit ranked high, zero index bloat)
// - --exact restricts MPP to exact whole-word only
// - explicit mpp* wildcard works even with --exact
// - BMS matches BMSStack and bmsstack; PCS matches PCSDevice
// - RDS matches rds and NEVER false-matches records
func TestBugfix_FTSAbbreviationsCamelCaseAndWildcard(t *testing.T) {
	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "fts-repo")
	_ = os.MkdirAll(projDir, 0o755)
	mustRunLBM(t, "", "init", "--dir", projDir, "--name", "fts-test", "--no-inherit")

	docs := []model.Record{
		{RefID: "c_fts_01", TS: 1795900001, SourceType: "note", Content: "光伏逆变器 MPP 跟踪算法调研笔记"},
		{RefID: "c_fts_02", TS: 1795900002, SourceType: "doc", Content: "字段 mppt_power 与 mppt_avg 记录功率曲线"},
		{RefID: "c_fts_03", TS: 1795900003, SourceType: "doc", Content: "采集表包含 mppt 电压电流采样"},
		{RefID: "c_fts_04", TS: 1795900004, SourceType: "doc", Content: "储能系统 BMSStack 状态机与 PCSDevice 接口定义"},
		{RefID: "c_fts_05", TS: 1795900005, SourceType: "doc", Content: "储能告警 bmsstack 温度异常"},
		{RefID: "c_fts_06", TS: 1795900006, SourceType: "doc", Content: "阿里云 RDS 数据库连接池配置"},
		{RefID: "c_fts_07", TS: 1795900007, SourceType: "doc", Content: "分页接口返回 PageResult 与 records 列表"},
	}
	fPath := filepath.Join(tmp, "fts_docs.jsonl")
	var buf bytes.Buffer
	for _, d := range docs {
		b, _ := json.Marshal(d)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	_ = os.WriteFile(fPath, buf.Bytes(), 0o644)
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--jsonl", fPath, "--seal")

	searchIDs := func(args ...string) []string {
		full := append([]string{"search", "--vault", projDir, "--json"}, args...)
		out := mustRunLBM(t, "", full...)
		var res index.SearchResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, 0, len(res.Hits))
		for _, h := range res.Hits {
			ids = append(ids, h.RefID)
		}
		return ids
	}

	// 1. Default search "MPP" hits all 3 (mpp + mppt_power + mppt)
	mppIDs := searchIDs("MPP")
	if len(mppIDs) != 3 {
		t.Fatalf("expected MPP to match 3 records (mpp/mppt/mppt_power), got %v", mppIDs)
	}

	// 2. Exact search "MPP" --exact hits ONLY c_fts_01
	mppExact := searchIDs("--exact", "MPP")
	if len(mppExact) != 1 || mppExact[0] != "c_fts_01" {
		t.Fatalf("expected --exact MPP to hit only c_fts_01, got %v", mppExact)
	}

	// 3. Explicit wildcard "mpp*" --exact hits all 3
	mppWild := searchIDs("--exact", "mpp*")
	if len(mppWild) != 3 {
		t.Fatalf("expected explicit mpp* to hit 3 records, got %v", mppWild)
	}

	// 4. BMS hits BOTH BMSStack (CamelCase) and bmsstack (lowercase prefix)
	bmsIDs := searchIDs("BMS")
	if len(bmsIDs) != 2 {
		t.Fatalf("expected BMS to hit 2 records (BMSStack & bmsstack), got %v", bmsIDs)
	}

	// 5. PCS hits PCSDevice (CamelCase split)
	pcsIDs := searchIDs("PCS")
	if len(pcsIDs) != 1 || pcsIDs[0] != "c_fts_04" {
		t.Fatalf("expected PCS to hit c_fts_04, got %v", pcsIDs)
	}

	// 6. RDS hits c_fts_06 and NEVER false-matches records (c_fts_07)
	rdsIDs := searchIDs("RDS")
	if len(rdsIDs) != 1 || rdsIDs[0] != "c_fts_06" {
		t.Fatalf("expected RDS to hit only c_fts_06 (not records), got %v", rdsIDs)
	}
}

// Reproduces the Stop hook duplicate archiving bug when .cache/hook_state.json is lost/migrated
func TestBugfix_StopHookDeterministicDedupAfterCacheReset(t *testing.T) {
	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "stop-dedup")
	_ = os.MkdirAll(projDir, 0o755)
	mustRunLBM(t, "", "init", "--dir", projDir, "--name", "stop-dedup", "--no-inherit")

	trPath := filepath.Join(tmp, "transcript.jsonl")
	tr := `{"type":"USER_INPUT","content":"这是一条用于验证迁移后不重复归档的唯一测试提问 xyz987"}` + "\n" +
		`{"type":"PLANNER_RESPONSE","content":"收到，已记录唯一测试回复 xyz987。"}` + "\n"
	_ = os.WriteFile(trPath, []byte(tr), 0o644)

	stopIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-migrate-01",
		"cwd":            projDir,
		"transcriptPath": trPath,
		"hookEventName":  "Stop",
	})

	// Run Stop once -> archives 2 turns
	mustRunLBM(t, string(stopIn), "hook", "antigravity", "Stop")

	// Simulate vault migration where .cache/hook_state.json is deleted!
	_ = os.Remove(filepath.Join(projDir, ".lbm", ".cache", "hook_state.json"))

	// Run Stop again on the exact same transcript -> MUST NOT duplicate!
	mustRunLBM(t, string(stopIn), "hook", "antigravity", "Stop")

	sJSON := mustRunLBM(t, "", "search", "--vault", projDir, "--json", "xyz987")
	var sRes index.SearchResult
	_ = json.Unmarshal([]byte(sJSON), &sRes)
	if sRes.TotalHits != 2 {
		t.Fatalf("expected exactly 2 unique turns (no duplicates after cache reset), got %d: %+v", sRes.TotalHits, sRes.Hits)
	}
}
