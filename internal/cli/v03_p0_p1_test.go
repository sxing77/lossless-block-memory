package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

func TestV03_RankingDedupAliasesSupersedesDigestAndLock(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	projDir := filepath.Join(tmp, "v03-repo")
	_ = os.MkdirAll(fakeHome, 0o755)
	_ = os.MkdirAll(projDir, 0o755)
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("LBM_GLOBAL_DIR", "")

	mustRunLBM(t, "", "init", "--dir", projDir, "--name", "v03-demo", "--no-inherit")

	now := time.Now().Unix()
	oldTS := now - 180*86400 // 6 months ago

	// 1. Drawer authority weighting & recency decay:
	// Same query term "量子计算架构" across stash, old chat, new chat, and curated notes
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_stash_1", "--ns", "stash", "--type", "stash", "--ts", int64Str(now),
		"--note", "临时日志输出：量子计算架构编译测试日志")
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_chat_old", "--ns", "chat", "--type", "chat", "--ts", int64Str(oldTS),
		"--note", "半年前闲聊：量子计算架构相关想法")
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_chat_new", "--ns", "chat", "--type", "chat", "--ts", int64Str(now),
		"--note", "今天刚聊：量子计算架构相关想法")
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_notes_1", "--ns", "notes", "--type", "note", "--ts", int64Str(oldTS),
		"--note", "正式调研结论：量子计算架构选型报告")

	sJSON := mustRunLBM(t, "", "search", "--vault", projDir, "--json", "量子计算架构")
	var sRes index.SearchResult
	if err := json.Unmarshal([]byte(sJSON), &sRes); err != nil {
		t.Fatal(err)
	}
	if len(sRes.Hits) != 4 {
		t.Fatalf("expected 4 ranked hits, got %d", len(sRes.Hits))
	}
	// Expected order: notes (#0) > new chat (#1) > old chat (#2) > stash (#3)
	if sRes.Hits[0].RefID != "c_notes_1" || sRes.Hits[3].RefID != "c_stash_1" {
		t.Fatalf("expected notes ranked #1 and stash ranked last, got: %s, %s, %s, %s",
			sRes.Hits[0].RefID, sRes.Hits[1].RefID, sRes.Hits[2].RefID, sRes.Hits[3].RefID)
	}
	if sRes.Hits[1].RefID != "c_chat_new" || sRes.Hits[2].RefID != "c_chat_old" {
		t.Fatalf("expected recent chat ranked above 6-month-old chat, got: %s before %s",
			sRes.Hits[1].RefID, sRes.Hits[2].RefID)
	}

	// 2. Duplicate content (two different ref_ids, identical text) -> search deduplicates AND compact --dedup-content drops 1!
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_dup_a", "--ns", "chat", "--type", "chat", "--session", "s_dup", "--speaker", "user",
		"--note", "历史遗留重复对话测试：全链路监控指标告警阈值配置")
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_dup_b", "--ns", "chat", "--type", "chat", "--session", "s_dup", "--speaker", "user",
		"--note", "历史遗留重复对话测试：全链路监控指标告警阈值配置", "--seal")

	dupSearchJSON := mustRunLBM(t, "", "search", "--vault", projDir, "--json", "全链路监控指标")
	var dupRes index.SearchResult
	_ = json.Unmarshal([]byte(dupSearchJSON), &dupRes)
	if dupRes.TotalHits != 1 {
		t.Fatalf("expected search result deduplication to return 1 hit instead of 2, got %d", dupRes.TotalHits)
	}

	compactOut := mustRunLBM(t, "", "compact", "--vault", projDir, "--dedup-content")
	if !strings.Contains(compactOut, "dropped=1") {
		t.Fatalf("expected compact --dedup-content to drop 1 duplicate content record:\n%s", compactOut)
	}

	// 3. PreInvocation auto-recall: excludes `stash`, prints [YYYY-MM-DD] date!
	preIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-v03-1",
		"cwd":            projDir,
		"lastUserInput":  "帮我回顾一下量子计算架构选型报告的结论",
		"hookEventName":  "PreInvocation",
	})
	preOut := mustRunLBM(t, string(preIn), "hook", "antigravity", "PreInvocation")
	if strings.Contains(preOut, "c_stash_1") {
		t.Fatalf("PreInvocation MUST exclude stash namespace:\n%s", preOut)
	}
	todayStr := time.Now().Format("2006-01-02")
	if !strings.Contains(preOut, "c_notes_1") || !strings.Contains(preOut, todayStr) {
		t.Fatalf("expected PreInvocation to include c_notes_1 and formatted dates:\n%s", preOut)
	}

	// 4. `lbm ingest --supersedes` retires outdated note cleanly
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_db_v1", "--ns", "notes", "--note", "数据库选型决策：一期暂用 MySQL")
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_db_v2", "--ns", "notes", "--supersedes", "c_db_v1",
		"--note", "数据库选型决策：最终全面迁移 Postgres")
	dbSearch := mustRunLBM(t, "", "search", "--vault", projDir, "数据库选型决策")
	if strings.Contains(dbSearch, "c_db_v1") || !strings.Contains(dbSearch, "c_db_v2") {
		t.Fatalf("expected --supersedes to retire c_db_v1 and keep c_db_v2:\n%s", dbSearch)
	}

	// 5. Zero-dependency aliases.yaml synonym expansion (search + PreInvocation, ZERO index rebuild needed!)
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_syn_1", "--ns", "notes",
		"--note", "混元4模型评测以及核心城区房产投资回报分析", "--seal")
	mustRunLBM(t, "", "alias", "add", "--vault", projDir, "hy4,混元,混元4")
	mustRunLBM(t, "", "alias", "add", "--vault", projDir, "老破小,房产,买房")

	synSearch := mustRunLBM(t, "", "search", "--vault", projDir, "hy4 老破小")
	if !strings.Contains(synSearch, "c_syn_1") {
		t.Fatalf("expected alias expansion 'hy4 老破小' to hit '混元4...房产':\n%s", synSearch)
	}

	preSynIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-v03-2",
		"cwd":            projDir,
		"lastUserInput":  "之前关于老破小和hy4的分析在哪里",
		"hookEventName":  "PreInvocation",
	})
	preSynOut := mustRunLBM(t, string(preSynIn), "hook", "antigravity", "PreInvocation")
	if !strings.Contains(preSynOut, "c_syn_1") {
		t.Fatalf("expected PreInvocation with aliases.yaml to hit c_syn_1:\n%s", preSynOut)
	}

	// 6. `lbm digest` + `--mark-done` watermark
	digOut := mustRunLBM(t, "", "digest", "--vault", projDir, "--since", "7d")
	if !strings.Contains(digOut, "LBM DIGEST PACKAGE") || !strings.Contains(digOut, "c_chat_new") {
		t.Fatalf("expected digest to package recent chats:\n%s", digOut)
	}
	mustRunLBM(t, "", "digest", "--vault", projDir, "--mark-done")
	digAfter := mustRunLBM(t, "", "digest", "--vault", projDir)
	if !strings.Contains(digAfter, "No undigested records") {
		t.Fatalf("expected no undigested records after --mark-done, got:\n%s", digAfter)
	}

	// 7. Cross-process vault lock concurrency test
	vaultRoot := filepath.Join(projDir, ".lbm")
	var wg sync.WaitGroup
	counter := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := vault.WithLock(vaultRoot, 5*time.Second, func() error {
				c := counter
				time.Sleep(5 * time.Millisecond)
				counter = c + 1
				return nil
			}); err != nil {
				t.Errorf("WithLock failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if counter != 8 {
		t.Fatalf("expected lock-serialized counter=8, got %d", counter)
	}
}

func int64Str(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
