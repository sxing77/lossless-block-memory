package cli_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/pack"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

func TestV04_MFlashKVInspiredPrefetchSlicingTOCUtilityAndBgSeal(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	projDir := filepath.Join(tmp, "mflash-lab")
	_ = os.MkdirAll(fakeHome, 0o755)
	_ = os.MkdirAll(projDir, 0o755)
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("LBM_GLOBAL_DIR", "")

	mustRunLBM(t, "", "init", "--dir", projDir, "--name", "mflash-lab", "--no-inherit")

	now := time.Now().Unix()
	oldTS := now - 45*86400 // 45 days ago

	// 1. Confident Auto-Prefetch:
	//    - Short authoritative note (<= 450 runes) -> FULL PREFETCHED inline in PreInvocation!
	//    - Long authoritative note (> 450 runes)   -> snippet only (never bloats context)!
	shortNote := "逆变器并网故障排查定论：母线过压报警 850V 时优先检查直流侧防雷器击穿与泄放电阻阻值，更换后需空载观察 15 分钟。"
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_note_short", "--ns", "notes", "--ts", int64Str(now-3600),
		"--note", shortNote)

	longBody := "超长架构评审白皮书：" + strings.Repeat("分布式储能调度系统采用双层预测控制与实时边缘协同机制，确保峰谷套利与电网调频稳定运行。", 25)
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_note_long", "--ns", "notes", "--ts", int64Str(now-3600),
		"--note", longBody)

	preShortIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-v04-prefetch-1",
		"cwd":            projDir,
		"lastUserInput":  "逆变器并网故障排查母线过压850V怎么处理",
		"hookEventName":  "PreInvocation",
	})
	preShortOut := mustRunLBM(t, string(preShortIn), "hook", "antigravity", "PreInvocation")
	if !strings.Contains(preShortOut, "FULL PREFETCHED") || !strings.Contains(preShortOut, "泄放电阻阻值") {
		t.Fatalf("expected short authoritative note to be FULL PREFETCHED inline:\n%s", preShortOut)
	}

	preLongIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-v04-prefetch-2",
		"cwd":            projDir,
		"lastUserInput":  "分布式储能调度系统双层预测控制白皮书在哪里",
		"hookEventName":  "PreInvocation",
	})
	preLongOut := mustRunLBM(t, string(preLongIn), "hook", "antigravity", "PreInvocation")
	if strings.Contains(preLongOut, "FULL PREFETCHED") {
		t.Fatalf("long note (>450 runes) MUST NOT be full-prefetched into context:\n%s", preLongOut)
	}
	if !strings.Contains(preLongOut, "c_note_long") {
		t.Fatalf("expected long note ref_id snippet to still appear:\n%s", preLongOut)
	}

	// 2. Token-Zero-Amplification `lbm recall` (--lines, --match + --context, --max-chars)
	var bigLog strings.Builder
	for i := 1; i <= 200; i++ {
		if i == 127 {
			fmt.Fprintf(&bigLog, "LINE %03d: FATAL_ROOT_CAUSE: NVMe queue timeout on channel 7\n", i)
		} else {
			fmt.Fprintf(&bigLog, "LINE %03d: routine telemetry heartbeat ok status=200 payload=abcdef0123456789\n", i)
		}
	}
	bigText := bigLog.String()
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_big_log", "--ns", "stash", "--type", "stash",
		"--ts", int64Str(oldTS), "--note", bigText, "--seal")

	matchOut := mustRunLBM(t, "", "recall", "--vault", projDir, "c_big_log", "--match", "FATAL_ROOT_CAUSE", "--context", "2")
	if !strings.Contains(matchOut, "L125:") || !strings.Contains(matchOut, "L127: LINE 127: FATAL_ROOT_CAUSE") || !strings.Contains(matchOut, "L129:") {
		t.Fatalf("expected --match with --context 2 to show lines 125..129:\n%s", matchOut)
	}
	if strings.Contains(matchOut, "L100:") || len(matchOut) > len(bigText)/5 {
		t.Fatalf("expected dramatic token reduction (>80%%), got %d bytes vs full %d bytes:\n%s", len(matchOut), len(bigText), matchOut)
	}

	linesOut := mustRunLBM(t, "", "recall", "--vault", projDir, "c_big_log", "--lines", "10-12")
	if !strings.Contains(linesOut, "L10:") || !strings.Contains(linesOut, "L12:") || strings.Contains(linesOut, "L13:") {
		t.Fatalf("expected --lines 10-12 exact slice:\n%s", linesOut)
	}

	capOut := mustRunLBM(t, "", "recall", "--vault", projDir, "c_big_log", "--max-chars", "120")
	if !strings.Contains(capOut, "truncated at 120/") {
		t.Fatalf("expected --max-chars truncation guard:\n%s", capOut)
	}

	// 3. Utility-Based Access Stats (Attention-Utility analogue):
	//    Two identical-weight notes -> recall c_util_hot 3 times -> outranks c_util_cold AND survives Rebuild!
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_util_cold", "--ns", "notes", "--ts", int64Str(now-100),
		"--note", "储能电池热失控预警策略对比方案A")
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_util_hot", "--ns", "notes", "--ts", int64Str(now-200),
		"--note", "储能电池热失控预警策略对比方案B")

	for i := 0; i < 3; i++ {
		_ = mustRunLBM(t, "", "recall", "--vault", projDir, "c_util_hot")
	}
	// Rebuild index via `lbm sync` -> access_stats MUST survive Rebuild!
	_ = mustRunLBM(t, "", "sync", "--vault", projDir)

	sJSON := mustRunLBM(t, "", "search", "--vault", projDir, "--json", "储能电池热失控预警策略")
	var sRes index.SearchResult
	if err := json.Unmarshal([]byte(sJSON), &sRes); err != nil {
		t.Fatal(err)
	}
	if len(sRes.Hits) < 2 || sRes.Hits[0].RefID != "c_util_hot" || sRes.Hits[0].RecallCount != 3 {
		t.Fatalf("expected frequently recalled c_util_hot (rc=3) to outrank c_util_cold, got: %+v", sRes.Hits)
	}

	// 4. Resident Notes TOC in `lbm brief` (MFlashKV thin-index analogue)
	briefOut := mustRunLBM(t, "", "brief", "--vault", projDir)
	if !strings.Contains(briefOut, "## Active Notes TOC") || !strings.Contains(briefOut, "c_util_hot") || !strings.Contains(briefOut, "[★3x]") {
		t.Fatalf("expected brief to include Active Notes TOC with c_util_hot and [★3x] badge:\n%s", briefOut)
	}

	// 5. Utility-Aware `lbm digest` (suggests promoting frequently recalled chat to notes/pins)
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_chat_gold", "--ns", "chat", "--type", "chat",
		"--session", "s_gold", "--ts", int64Str(now-600),
		"--note", "黄金对话记录：生产环境数据库连接池最大连接数调优公式与经验值")
	_ = mustRunLBM(t, "", "recall", "--vault", projDir, "c_chat_gold")
	_ = mustRunLBM(t, "", "recall", "--vault", projDir, "c_chat_gold")

	digOut := mustRunLBM(t, "", "digest", "--vault", projDir, "--since", "7d")
	if !strings.Contains(digOut, "Frequently Recalled Chats") || !strings.Contains(digOut, "c_chat_gold") || !strings.Contains(digOut, "★2x") {
		t.Fatalf("expected digest to highlight frequently recalled chat c_chat_gold:\n%s", digOut)
	}

	// 6. Utility-Aware `lbm compact --prune-stash 30d`:
	//    - c_big_log (45d old stash, recalled 3 times!) MUST BE PRESERVED!
	//    - c_junk_stash (45d old stash, 0 recalls) MUST BE PRUNED!
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_junk_stash", "--ns", "stash", "--type", "stash",
		"--ts", int64Str(oldTS), "--note", "无人问津的45天前临时编译输出废日志", "--seal")

	compactOut := mustRunLBM(t, "", "compact", "--vault", projDir, "--prune-stash", "30d")
	if !strings.Contains(compactOut, "dropped=1") {
		t.Fatalf("expected compact --prune-stash 30d to prune exactly 1 untouched old stash (c_junk_stash):\n%s", compactOut)
	}
	// Verify recalled old stash c_big_log still exists while c_junk_stash is gone
	_ = mustRunLBM(t, "", "recall", "--vault", projDir, "c_big_log", "--lines", "1-1")
	junkSearch := mustRunLBM(t, "", "search", "--vault", projDir, "临时编译输出废日志")
	if strings.Contains(junkSearch, "c_junk_stash") {
		t.Fatalf("expected untouched old stash c_junk_stash to be pruned:\n%s", junkSearch)
	}

	// 7. Detached background worker `_bg-seal` + `pack.NeedsSeal`
	v, err := vault.FindProject(projDir)
	if err != nil {
		t.Fatal(err)
	}
	if pack.NeedsSeal(v.RootDir, v.Config) {
		t.Fatalf("expected NeedsSeal=false right after compact")
	}
	bgNoop := mustRunLBM(t, "", "_bg-seal", "--vault", projDir)
	if !strings.Contains(bgNoop, "nothing to seal") {
		t.Fatalf("expected _bg-seal to no-op when hot is below threshold, got: %s", bgNoop)
	}
	// Write a >64KB hot record directly via AppendHot -> NeedsSeal must turn true -> `_bg-seal` seals & reindexes!
	hugePayload := strings.Repeat("Async background seal payload block test line 0123456789.\n", 1400)
	if _, err := pack.AppendHot(v.RootDir, v.Config.DeviceID, []model.Record{{
		RefID:      "c_bg_test",
		Namespace:  vault.NSKB,
		TS:         now,
		SourceType: "doc",
		Status:     "ok",
		Content:    hugePayload,
	}}); err != nil {
		t.Fatal(err)
	}
	if !pack.NeedsSeal(v.RootDir, v.Config) {
		t.Fatalf("expected NeedsSeal=true after appending >64KB to hot/")
	}
	bgSealed := mustRunLBM(t, "", "_bg-seal", "--vault", projDir)
	if !strings.Contains(bgSealed, "sealed 1 pack(s)") {
		t.Fatalf("expected _bg-seal to seal 1 pack, got: %s", bgSealed)
	}
	if pack.NeedsSeal(v.RootDir, v.Config) {
		t.Fatalf("expected NeedsSeal=false after _bg-seal")
	}
	// Verify sealed record is immediately recallable
	bgRecall := mustRunLBM(t, "", "recall", "--vault", projDir, "c_bg_test", "--lines", "1-2")
	if !strings.Contains(bgRecall, "Async background seal payload") {
		t.Fatalf("expected c_bg_test to be recallable after _bg-seal:\n%s", bgRecall)
	}
	// 8. Concurrency & Self-Healing Stress Test:
	//    Concurrent AppendHotWithOffset + Seal must NEVER drop a single record, and Recall must self-heal
	//    if a hot file gets sealed right before reading.
	var wg sync.WaitGroup
	const concurrentWrites = 12
	for i := 0; i < concurrentWrites; i++ {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			ref := fmt.Sprintf("c_race_%02d", idx)
			_, _, err := pack.AppendHotWithOffset(v.RootDir, v.Config.DeviceID, []model.Record{{
				RefID:      ref,
				Namespace:  vault.NSChat,
				TS:         now + int64(idx),
				SourceType: "chat",
				Status:     "ok",
				Content:    fmt.Sprintf("concurrent race payload #%02d", idx),
			}})
			if err != nil {
				t.Errorf("AppendHotWithOffset %s failed: %v", ref, err)
			}
		}()
		if idx%4 == 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = pack.Seal(v.RootDir, v.Config, true)
			}()
		}
	}
	wg.Wait()
	// Verify every single concurrent record survived and is recallable!
	for i := 0; i < concurrentWrites; i++ {
		ref := fmt.Sprintf("c_race_%02d", i)
		out := mustRunLBM(t, "", "recall", "--vault", projDir, ref)
		if !strings.Contains(out, fmt.Sprintf("concurrent race payload #%02d", i)) {
			t.Fatalf("concurrent write %s was lost! recall output:\n%s", ref, out)
		}
	}

	// Final doctor health check
	docOut := mustRunLBM(t, "", "doctor", "--vault", projDir)
	if !strings.Contains(docOut, "[HEALTHY]") || !strings.Contains(docOut, "Hash mismatches: 0") {
		t.Fatalf("expected HEALTHY vault after all v0.4 ops:\n%s", docOut)
	}
}
