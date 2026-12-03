package cli_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

func TestV031_LongSessionAntiEchoDedupCapAndHotFTS(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	projDir := filepath.Join(tmp, "solar-controller")
	_ = os.MkdirAll(fakeHome, 0o755)
	_ = os.MkdirAll(projDir, 0o755)
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("LBM_GLOBAL_DIR", "")

	mustRunLBM(t, "", "init", "--dir", projDir, "--name", "solar-controller", "--no-inherit")

	now := time.Now().Unix()

	// Seed 5 records matching "光伏逆变器防孤岛保护":
	// - 1 record from CURRENT session ("agy_sess1111") archived just now -> MUST be muted!
	// - 4 records from PAST sessions -> subject to hard global cap of 3 & per-session dedup!
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_self_recent", "--ns", "chat", "--type", "chat",
		"--session", "agy_sess1111", "--ts", int64Str(now-60),
		"--note", "当前会话刚聊过：光伏逆变器防孤岛保护测试参数已确认")
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_past_1", "--ns", "notes", "--type", "note",
		"--session", "agy_old00001", "--ts", int64Str(now-86400),
		"--note", "历史调研一：光伏逆变器防孤岛保护标准 GB/T 19964 核心条款")
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_past_2", "--ns", "kb", "--type", "doc",
		"--session", "agy_old00002", "--ts", int64Str(now-172800),
		"--note", "历史文档二：光伏逆变器防孤岛保护被动检测与主动移频对比")
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_past_3", "--ns", "chat", "--type", "chat",
		"--session", "agy_old00003", "--ts", int64Str(now-259200),
		"--note", "历史讨论三：光伏逆变器防孤岛保护现场并网验收记录")
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--ref-id", "c_past_4", "--ns", "chat", "--type", "chat",
		"--session", "agy_old00004", "--ts", int64Str(now-345600),
		"--note", "历史讨论四：光伏逆变器防孤岛保护实验室仿真波形数据")

	// 1. Trivial acknowledgement prompts MUST NOT trigger auto-recall (even with workspace name in cwd)
	for _, ack := range []string{"好，修复吧", "可以，继续吧", "ok, go ahead", "好的，没问题", "lgtm"} {
		ackIn, _ := json.Marshal(map[string]any{
			"conversationId": "sess1111-abcd",
			"cwd":            projDir,
			"lastUserInput":  ack,
			"hookEventName":  "PreInvocation",
		})
		ackOut := strings.TrimSpace(mustRunLBM(t, string(ackIn), "hook", "antigravity", "PreInvocation"))
		if ackOut != "{}" {
			t.Fatalf("expected trivial ack %q to return {}, got:\n%s", ack, ackOut)
		}
	}

	// 2. Topical turn in sess1111:
	//    - MUST NOT self-recall c_self_recent (agy_sess1111 within 6h)
	//    - MUST enforce global cap of 3 hits max (not 4)
	turn1In, _ := json.Marshal(map[string]any{
		"conversationId": "sess1111-abcd",
		"cwd":            projDir,
		"lastUserInput":  "帮我核对光伏逆变器防孤岛保护的验收条款",
		"hookEventName":  "PreInvocation",
	})
	turn1Out := mustRunLBM(t, string(turn1In), "hook", "antigravity", "PreInvocation")
	if strings.Contains(turn1Out, "c_self_recent") {
		t.Fatalf("PreInvocation MUST mute current session's recent turns (c_self_recent):\n%s", turn1Out)
	}
	if !strings.Contains(turn1Out, "c_past_1") || !strings.Contains(turn1Out, "c_past_2") || !strings.Contains(turn1Out, "c_past_3") {
		t.Fatalf("expected top 3 past hits (c_past_1..3) in turn1:\n%s", turn1Out)
	}
	if strings.Contains(turn1Out, "c_past_4") {
		t.Fatalf("expected global cap of 3 hits (c_past_4 should be capped):\n%s", turn1Out)
	}

	// 3. Follow-up turn in the SAME session on the same topic:
	//    - c_past_1..3 were already injected in turn1 -> MUST NOT be re-injected!
	//    - Only unseen c_past_4 may appear now!
	turn2In, _ := json.Marshal(map[string]any{
		"conversationId": "sess1111-abcd",
		"cwd":            projDir,
		"lastUserInput":  "继续分析光伏逆变器防孤岛保护的细节",
		"hookEventName":  "PreInvocation",
	})
	turn2Out := mustRunLBM(t, string(turn2In), "hook", "antigravity", "PreInvocation")
	if strings.Contains(turn2Out, "c_past_1") || strings.Contains(turn2Out, "c_past_2") || strings.Contains(turn2Out, "c_past_3") {
		t.Fatalf("already-injected ref_ids MUST NOT be repeated in same session:\n%s", turn2Out)
	}
	if !strings.Contains(turn2Out, "c_past_4") {
		t.Fatalf("expected remaining unseen hit c_past_4 in turn2:\n%s", turn2Out)
	}

	// 4. Third turn in SAME session: all 4 past refs have been shown -> returns empty {} (zero bloat!)
	turn3In, _ := json.Marshal(map[string]any{
		"conversationId": "sess1111-abcd",
		"cwd":            projDir,
		"lastUserInput":  "再确认一遍光伏逆变器防孤岛保护参数",
		"hookEventName":  "PreInvocation",
	})
	turn3Out := strings.TrimSpace(mustRunLBM(t, string(turn3In), "hook", "antigravity", "PreInvocation"))
	if turn3Out != "{}" {
		t.Fatalf("expected {} once all matching refs were already injected in session, got:\n%s", turn3Out)
	}

	// 5. Brand-new session (sess2222) CAN recall c_past_1..3 fresh!
	freshIn, _ := json.Marshal(map[string]any{
		"conversationId": "sess2222-efgh",
		"cwd":            projDir,
		"lastUserInput":  "帮我核对光伏逆变器防孤岛保护的验收条款",
		"hookEventName":  "PreInvocation",
	})
	freshOut := mustRunLBM(t, string(freshIn), "hook", "antigravity", "PreInvocation")
	if !strings.Contains(freshOut, "c_past_1") {
		t.Fatalf("expected brand-new session to recall c_past_1 fresh:\n%s", freshOut)
	}

	// 6. Claude/Codex PreCompact resets per-session injected_ref_ids so post-compact recall works again!
	ccTurn1, _ := json.Marshal(map[string]any{
		"session_id": "cc-sess-999",
		"cwd":        projDir,
		"prompt":     "核对光伏逆变器防孤岛保护标准",
	})
	ccOut1 := mustRunLBM(t, string(ccTurn1), "hook", "claude", "UserPromptSubmit")
	if !strings.Contains(ccOut1, "c_past_1") {
		t.Fatalf("expected Claude UserPromptSubmit to recall c_past_1:\n%s", ccOut1)
	}
	// Repeat in same session -> c_past_1 should NOT be repeated
	ccTurn2, _ := json.Marshal(map[string]any{
		"session_id": "cc-sess-999",
		"cwd":        projDir,
		"prompt":     "再看一下光伏逆变器防孤岛保护标准",
	})
	ccOut2 := mustRunLBM(t, string(ccTurn2), "hook", "claude", "UserPromptSubmit")
	if strings.Contains(ccOut2, "c_past_1") {
		t.Fatalf("expected Claude UserPromptSubmit to skip already-injected c_past_1:\n%s", ccOut2)
	}
	// Trigger PreCompact -> resets injected_ref_ids for cc-sess-999
	ccCompact, _ := json.Marshal(map[string]any{
		"session_id": "cc-sess-999",
		"cwd":        projDir,
	})
	_ = mustRunLBM(t, string(ccCompact), "hook", "claude", "PreCompact")
	// Post-compact turn -> c_past_1 CAN be recalled again!
	ccOut3 := mustRunLBM(t, string(ccTurn1), "hook", "claude", "UserPromptSubmit")
	if !strings.Contains(ccOut3, "c_past_1") {
		t.Fatalf("expected post-PreCompact Claude turn to re-recall c_past_1:\n%s", ccOut3)
	}

	// 7. PreToolUse lightweight whitelist skips wrapping `git add .` (avoid nested shell overhead)
	//    while still wrapping chained commands (`git status; go test ./...`)!
	skipIn, _ := json.Marshal(map[string]any{
		"cwd": projDir,
		"toolCall": map[string]any{
			"id":   "t1",
			"name": "run_command",
			"args": map[string]any{"CommandLine": "git add README.md"},
		},
	})
	skipOut := mustRunLBM(t, string(skipIn), "hook", "antigravity", "PreToolUse")
	if strings.Contains(skipOut, "wrap") {
		t.Fatalf("expected lightweight 'git add' to bypass lbm wrap:\n%s", skipOut)
	}
	chainIn, _ := json.Marshal(map[string]any{
		"cwd": projDir,
		"toolCall": map[string]any{
			"id":   "t2",
			"name": "run_command",
			"args": map[string]any{"CommandLine": "git status; go test ./..."},
		},
	})
	chainOut := mustRunLBM(t, string(chainIn), "hook", "antigravity", "PreToolUse")
	if !strings.Contains(chainOut, "wrap") {
		t.Fatalf("expected chained command to still be wrapped:\n%s", chainOut)
	}

	// 8. AppendHotRecords O(1) insert + existing ref_id update leaves zero duplicate FTS rows
	v, err := vault.FindProject(projDir)
	if err != nil {
		t.Fatal(err)
	}
	recNew := model.Record{
		RefID:      "c_hot_fts_1",
		Namespace:  vault.NSNotes,
		TS:         now,
		SourceType: "note",
		Status:     "ok",
		Content:    "初版增量索引唯一关键词Alpha999",
	}
	if err := index.AppendHotRecords(v, "hot/test.jsonl", 0, []model.Record{recNew}); err != nil {
		t.Fatal(err)
	}
	recUpdated := recNew
	recUpdated.Content = "修订版增量索引唯一关键词Beta888"
	if err := index.AppendHotRecords(v, "hot/test.jsonl", 1, []model.Record{recUpdated}); err != nil {
		t.Fatal(err)
	}
	resOld, err := index.Search(v, index.SearchOptions{Query: "Alpha999"})
	if err != nil {
		t.Fatal(err)
	}
	if resOld.TotalHits != 0 {
		t.Fatalf("expected stale FTS token Alpha999 to be removed on update, got %d hits", resOld.TotalHits)
	}
	resNew, err := index.Search(v, index.SearchOptions{Query: "Beta888"})
	if err != nil {
		t.Fatal(err)
	}
	if resNew.TotalHits != 1 {
		t.Fatalf("expected exactly 1 hit for Beta888, got %d", resNew.TotalHits)
	}
}
