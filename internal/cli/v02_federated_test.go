package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
)

func TestV02_MultiVaultFederationTerminologyRoutingAndSafeOps(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	lifeDir := filepath.Join(tmp, "life-brain")
	workDir := filepath.Join(tmp, "work-brain")
	workWorkspace := filepath.Join(tmp, "company_docs", "energy")
	neutralDir := filepath.Join(tmp, "neutral")
	_ = os.MkdirAll(fakeHome, 0o755)
	_ = os.MkdirAll(workWorkspace, 0o755)
	_ = os.MkdirAll(neutralDir, 0o755)

	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("LBM_GLOBAL_DIR", "")

	// 1. Mount `life` (default) and `work` (with industry terminology keywords + cwd directory route)
	mustRunLBM(t, "", "config", "add-vault", "life", lifeDir, "--init", "--default")
	mustRunLBM(t, "", "config", "add-vault", "work", workDir, "--init", "--keywords", "BMS,PCS,MPPT,储能,售电")
	mustRunLBM(t, "", "config", "add-route", filepath.Join(tmp, "company_docs", "**"), "work")

	cfgShow := mustRunLBM(t, "", "config", "show")
	if !strings.Contains(cfgShow, "life [default]") || !strings.Contains(cfgShow, "keywords=BMS,PCS,MPPT,储能,售电") {
		t.Fatalf("unexpected config show:\n%s", cfgShow)
	}

	// 2. Deterministic terminology auto-routing WITHOUT specifying --vault!
	// Change cwd to neutralDir (no .lbm/ project vault)
	origWD, _ := os.Getwd()
	_ = os.Chdir(neutralDir)
	defer func() { _ = os.Chdir(origWD) }()

	// Life note -> auto-routes to life/notes
	mustRunLBM(t, "", "ingest", "--ref-id", "c_life_fish", "--note", "赛博鱼缸 DIY 调研：ESP32 + 水温传感器方案", "--seal")
	// Work note containing BMS + MPPT -> auto-routes to work/notes!
	mustRunLBM(t, "", "ingest", "--ref-id", "c_work_bms", "--note", "BMS 电池堆均衡策略与 MPPT 功率曲线联调记录", "--seal")

	// Verify physical isolation: c_life_fish is in lifeDir/packs/notes/, c_work_bms is in workDir/packs/notes/
	lifeNotesPacks, _ := os.ReadDir(filepath.Join(lifeDir, "packs", "notes"))
	workNotesPacks, _ := os.ReadDir(filepath.Join(workDir, "packs", "notes"))
	if len(lifeNotesPacks) == 0 || len(workNotesPacks) == 0 {
		t.Fatalf("expected separate packs/notes/ in both life and work vaults: life=%d work=%d", len(lifeNotesPacks), len(workNotesPacks))
	}

	// Verify isolated single-vault search does NOT leak across vaults
	lifeOnly := mustRunLBM(t, "", "search", "--vault", "life", "MPPT")
	if strings.Contains(lifeOnly, "c_work_bms") {
		t.Fatalf("work record leaked into life vault:\n%s", lifeOnly)
	}
	workOnly := mustRunLBM(t, "", "search", "--vault", "work", "赛博鱼缸")
	if strings.Contains(workOnly, "c_life_fish") {
		t.Fatalf("life record leaked into work vault:\n%s", workOnly)
	}

	// 3. Federated search (no --vault) finds BOTH life and work, and federated recall fetches from either!
	fedWork := mustRunLBM(t, "", "search", "MPPT")
	if !strings.Contains(fedWork, "work:c_work_bms") {
		t.Fatalf("expected federated search to find work:c_work_bms:\n%s", fedWork)
	}
	fedLife := mustRunLBM(t, "", "search", "赛博鱼缸")
	if !strings.Contains(fedLife, "life:c_life_fish") {
		t.Fatalf("expected federated search to find life:c_life_fish:\n%s", fedLife)
	}
	fedRecall := mustRunLBM(t, "", "recall", "c_life_fish", "c_work_bms")
	if !strings.Contains(fedRecall, "ESP32") || !strings.Contains(fedRecall, "电池堆均衡策略") {
		t.Fatalf("expected federated recall to pull from both vaults:\n%s", fedRecall)
	}

	// 4. Stop hook terminology split in neutral dir: mixed conversation auto-splits into work/chat and life/chat!
	trPath := filepath.Join(tmp, "mixed_chat.jsonl")
	tr := `{"type":"USER_INPUT","content":"帮我分析一下储能系统 PCS 逆变器的并网保护阈值"}` + "\n" +
		`{"type":"USER_INPUT","content":"对了周末想去郊区露营买个帐篷推荐一下"}` + "\n"
	_ = os.WriteFile(trPath, []byte(tr), 0o644)
	stopIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-mixed-01",
		"cwd":            neutralDir,
		"transcriptPath": trPath,
		"hookEventName":  "Stop",
	})
	mustRunLBM(t, string(stopIn), "hook", "antigravity", "Stop")

	wChat := mustRunLBM(t, "", "search", "--vault", "work", "--ns", "chat", "逆变器")
	if !strings.Contains(wChat, "逆变器") {
		t.Fatalf("expected PCS/储能 chat turn routed into work/chat:\n%s", wChat)
	}
	lChat := mustRunLBM(t, "", "search", "--vault", "life", "--ns", "chat", "露营")
	if !strings.Contains(lChat, "露营") {
		t.Fatalf("expected camping chat turn routed into life/chat:\n%s", lChat)
	}

	// 5. Cyber Fish Tank safety guarantee: ingest 50 KB items into life/kb -> forget --ns kb -> restore -> compact --ns kb
	kbFile := filepath.Join(tmp, "kb_50.jsonl")
	var kbBuf bytes.Buffer
	for i := 1; i <= 50; i++ {
		rec := model.Record{
			RefID:      fmt.Sprintf("c_kb_%03d", i),
			TS:         1796000000 + int64(i),
			SourceType: "doc",
			Summary:    fmt.Sprintf("知识库测试文档 %03d", i),
			Content:    fmt.Sprintf("知识库正文编号 %03d，专用于验证按抽屉清理绝不误伤 notes 分区。", i),
		}
		b, _ := json.Marshal(rec)
		kbBuf.Write(b)
		kbBuf.WriteByte('\n')
	}
	_ = os.WriteFile(kbFile, kbBuf.Bytes(), 0o644)
	mustRunLBM(t, "", "ingest", "--vault", "life", "--jsonl", kbFile, "--ns", "kb", "--seal")

	// Forget entire kb drawer in life
	mustRunLBM(t, "", "forget", "--vault", "life", "--ns", "kb", "--reason", "re-import cleanup")
	kbAfterForget := mustRunLBM(t, "", "search", "--vault", "life", "--ns", "kb", "知识库正文")
	if strings.Contains(kbAfterForget, "c_kb_001") {
		t.Fatalf("expected kb drawer hidden after forget:\n%s", kbAfterForget)
	}
	// Cyber fish tank in life/notes MUST be 100% untouched!
	fishStillAlive := mustRunLBM(t, "", "search", "--vault", "life", "赛博鱼缸")
	if !strings.Contains(fishStillAlive, "c_life_fish") {
		t.Fatalf("cyber fish tank in notes MUST survive forget --ns kb:\n%s", fishStillAlive)
	}

	// Restore kb drawer -> comes right back!
	mustRunLBM(t, "", "restore", "--vault", "life", "--ns", "kb")
	kbRestored := mustRunLBM(t, "", "search", "--vault", "life", "--ns", "kb", "--json", "知识库正文")
	var kbRes index.SearchResult
	_ = json.Unmarshal([]byte(kbRestored), &kbRes)
	if kbRes.TotalHits == 0 {
		t.Fatalf("expected kb drawer restored after `lbm restore --ns kb`")
	}

	// Forget kb again + physically compact --ns kb -> reclaims disk, old pack saved to .cache/trash, fish tank STILL alive!
	mustRunLBM(t, "", "forget", "--vault", "life", "--ns", "kb")
	compactOut := mustRunLBM(t, "", "compact", "--vault", "life", "--ns", "kb")
	if !strings.Contains(compactOut, "dropped=50") {
		t.Fatalf("expected compact to drop 50 kb records:\n%s", compactOut)
	}
	fishAfterCompact := mustRunLBM(t, "", "recall", "--vault", "life", "c_life_fish")
	if !strings.Contains(fishAfterCompact, "ESP32") {
		t.Fatalf("cyber fish tank MUST survive compact --ns kb:\n%s", fishAfterCompact)
	}

	// 6. Cross-vault `lbm move`: move a record from life/notes -> work/notes
	mustRunLBM(t, "", "ingest", "--vault", "life", "--ref-id", "c_misplaced", "--note", "临时记错箱子的售电合同要点", "--seal")
	mustRunLBM(t, "", "move", "c_misplaced", "--vault", "life", "--to", "work/notes")
	if strings.Contains(mustRunLBM(t, "", "search", "--vault", "life", "售电合同要点"), "c_misplaced") {
		t.Fatalf("moved record should be tombstoned in source vault life")
	}
	if !strings.Contains(mustRunLBM(t, "", "search", "--vault", "work", "售电合同要点"), "c_misplaced") {
		t.Fatalf("moved record should exist in destination vault work")
	}

	// 7. Zero manifest.json conflict resilience: delete manifest.json completely -> sync discovers all packs from disk!
	_ = os.Remove(filepath.Join(workDir, "packs", "manifest.json"))
	mustRunLBM(t, "", "sync", "--vault", "work")
	if !strings.Contains(mustRunLBM(t, "", "search", "--vault", "work", "售电合同要点"), "c_misplaced") {
		t.Fatalf("vault should recover 100%% of records without manifest.json via DiscoverPacks")
	}

	// 8. `lbm doctor`, `lbm export`, and `lbm grep`
	docCode, docOut, _ := runLBM(t, "", "doctor", "--vault", "work")
	if docCode != 0 || !strings.Contains(docOut, "DOCTOR [HEALTHY]") {
		t.Fatalf("expected doctor HEALTHY, got code=%d:\n%s", docCode, docOut)
	}

	expFile := filepath.Join(tmp, "work_backup.jsonl")
	expOut := mustRunLBM(t, "", "export", "--vault", "work", "-o", expFile)
	if !strings.Contains(expOut, "Exported") {
		t.Fatalf("unexpected export output: %s", expOut)
	}
	expData, _ := os.ReadFile(expFile)
	if !strings.Contains(string(expData), "c_work_bms") || !strings.Contains(string(expData), "c_misplaced") {
		t.Fatalf("export missing live work records:\n%s", string(expData))
	}

	grepOut := mustRunLBM(t, "", "grep", "MPPT.*功率", "--vault", "work")
	if !strings.Contains(grepOut, "c_work_bms") {
		t.Fatalf("expected direct full-pack grep to match c_work_bms:\n%s", grepOut)
	}
}
