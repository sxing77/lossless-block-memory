package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lossless-block-memory/lbm/internal/cli"
	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
)

func runLBM(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	code := cli.Run(args, strings.NewReader(stdin), &outBuf, &errBuf)
	return code, outBuf.String(), errBuf.String()
}

func mustRunLBM(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	code, out, errOut := runLBM(t, stdin, args...)
	if code != 0 {
		t.Fatalf("lbm %v failed (code=%d)\nstdout:\n%s\nstderr:\n%s", args, code, out, errOut)
	}
	return out
}

// Scenario 1: 1,700 Tables Classification & Grading + Codex -> Antigravity/OpenCode Handoff + depends_on
func TestScenario1_1700TablesHandoff(t *testing.T) {
	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "tables-project")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}

	mustRunLBM(t, "", "init", "--dir", projDir, "--name", "data-gov-1700", "--no-inherit")

	// Verify AGENTS.md and .lbm/SKILL.md were auto-generated
	if _, err := os.Stat(filepath.Join(projDir, "AGENTS.md")); err != nil {
		t.Fatalf("expected AGENTS.md to exist: %v", err)
	}
	if _, err := os.Stat(filepath.Join(projDir, ".lbm", "SKILL.md")); err != nil {
		t.Fatalf("expected .lbm/SKILL.md to exist: %v", err)
	}

	// Pin base classification rules
	mustRunLBM(t, "", "pin", "add", "--vault", projDir, "--file", "00-rules.md", "--id", "pin_gov_rules", "--priority", "10",
		"分级口径：含手机号/身份证为L3个人敏感信息；财务流水为L3；公共维表为L1。")

	// Generate 1,700 realistic table DDLs + 1,700 ledger tasks
	ddlFile := filepath.Join(tmp, "tables_1700.jsonl")
	tasksFile := filepath.Join(tmp, "tasks_1700.jsonl")
	var ddlBuf, taskBuf bytes.Buffer
	baseTS := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC).Unix()

	for i := 1; i <= 1700; i++ {
		layer := []string{"ods", "dwd", "dim", "ads"}[i%4]
		tblName := fmt.Sprintf("%s_biz_entity_%04d", layer, i)
		extraCol := "amount DECIMAL(18,2) COMMENT '交易金额'"
		if i == 112 {
			tblName = "dwd_pay_callback_log_old"
			extraCol = "user_id VARCHAR(64) COMMENT '脱敏用户ID', callback_payload TEXT COMMENT '支付回调报文'"
		} else if i == 647 {
			tblName = "dwd_pay_callback_log"
			extraCol = "user_id VARCHAR(64) COMMENT '脱敏用户ID', pay_channel VARCHAR(32) COMMENT '支付回调渠道'"
		}
		refID := fmt.Sprintf("c_20261120_%04d", i)
		rec := model.Record{
			RefID:         refID,
			TS:            baseTS + int64(i),
			SourceType:    "table",
			SourcePath:    fmt.Sprintf("ddls/%s/%s.sql", layer, tblName),
			Locator:       tblName,
			ExtractMethod: "native",
			ExtractConf:   1.0,
			SessionID:     "schema_" + layer,
			Seq:           i,
			Tags:          []string{layer, "ddl"},
			Summary:       fmt.Sprintf("Table %s (%s)", tblName, layer),
			Content:       fmt.Sprintf("CREATE TABLE %s (\n  id BIGINT PRIMARY KEY,\n  %s,\n  created_at DATETIME\n);", tblName, extraCol),
		}
		b, _ := json.Marshal(rec)
		ddlBuf.Write(b)
		ddlBuf.WriteByte('\n')

		ev := model.LedgerEvent{
			Kind:   "task",
			TaskID: fmt.Sprintf("t_%04d", i),
			Title:  tblName,
			Status: "pending",
			RefIDs: []string{refID},
		}
		// Test depends_on: task 642 depends on task 641
		if i == 642 {
			ev.DependsOn = []string{"t_0641"}
		}
		tb, _ := json.Marshal(ev)
		taskBuf.Write(tb)
		taskBuf.WriteByte('\n')
	}
	_ = os.WriteFile(ddlFile, ddlBuf.Bytes(), 0o644)
	_ = os.WriteFile(tasksFile, taskBuf.Bytes(), 0o644)

	ingestOut := mustRunLBM(t, "", "ingest", "--vault", projDir, "--jsonl", ddlFile, "--seal")
	t.Logf("Scenario 1 ingest 1700 tables: %s", strings.TrimSpace(ingestOut))
	if !strings.Contains(ingestOut, "Ingested 1700 record(s)") || !strings.Contains(ingestOut, "sealed") {
		t.Fatalf("unexpected ingest output: %s", ingestOut)
	}

	mustRunLBM(t, "", "ledger", "import", "--vault", projDir, tasksFile)

	// Simulate Codex completing tasks 1..640 in batch
	doneFile := filepath.Join(tmp, "codex_done_640.jsonl")
	var doneBuf bytes.Buffer
	for i := 1; i <= 640; i++ {
		ev := model.LedgerEvent{
			Kind:    "task",
			TaskID:  fmt.Sprintf("t_%04d", i),
			Status:  "done",
			Agent:   "codex",
			Payload: map[string]any{"level": "L2", "category": "业务数据"},
		}
		if i == 112 {
			ev.Note = "支付回调日志表，user_id已脱敏，按新口径标L2"
			ev.Payload = map[string]any{"level": "L2", "category": "支付回调日志"}
		}
		b, _ := json.Marshal(ev)
		doneBuf.Write(b)
		doneBuf.WriteByte('\n')
	}
	_ = os.WriteFile(doneFile, doneBuf.Bytes(), 0o644)
	mustRunLBM(t, "", "ledger", "import", "--vault", projDir, doneFile)

	// Codex also appends a newly discovered rule
	mustRunLBM(t, "", "pin", "add", "--vault", projDir, "--file", "00-rules.md", "--append", "--author", "codex",
		"- 新增口径：日志表中已脱敏的 user_id 统一归为 L2。")

	// --- Switch to Antigravity / OpenCode (fresh session) ---
	briefOut := mustRunLBM(t, "", "brief", "--vault", projDir, "--project-only")
	if !strings.Contains(briefOut, "已脱敏的 user_id 统一归为 L2") {
		t.Fatalf("brief missing Codex's appended rule:\n%s", briefOut)
	}
	if !strings.Contains(briefOut, "640/1700 done") {
		t.Fatalf("brief missing accurate progress:\n%s", briefOut)
	}

	// Pull next batch: t_0642 depends on t_0641, so t_0642 MUST be skipped until t_0641 is done!
	nextOut := mustRunLBM(t, "", "ledger", "next", "--vault", projDir, "--limit", "15", "--with-content")
	if !strings.Contains(nextOut, "[t_0641]") || strings.Contains(nextOut, "[t_0642]") || !strings.Contains(nextOut, "[t_0647]") {
		t.Fatalf("expected t_0641 and t_0647 ready, t_0642 blocked by depends_on:\n%s", nextOut)
	}
	if !strings.Contains(nextOut, "CREATE TABLE dwd_pay_callback_log") {
		t.Fatalf("expected --with-content to inline lossless DDL for t_0647:\n%s", nextOut)
	}

	// Complete t_0641 (testing flags AFTER positional arg!) -> t_0642 becomes ready!
	mustRunLBM(t, "", "ledger", "done", "t_0641", "--vault", projDir, "--agent", "antigravity", "--note", "分类完成")
	nextAfter := mustRunLBM(t, "", "ledger", "next", "--vault", projDir, "--limit", "3")
	if !strings.Contains(nextAfter, "[t_0642]") {
		t.Fatalf("expected t_0642 to unblock after t_0641 done:\n%s", nextAfter)
	}

	// Unified search: verify searching "支付回调" hits BOTH the table DDL AND Codex's completed ledger decision for t_0112!
	searchOut := mustRunLBM(t, "", "search", "--vault", projDir, "支付回调")
	if !strings.Contains(searchOut, "c_20261120_0112") || !strings.Contains(searchOut, "t_0112") {
		t.Fatalf("expected unified search to hit both DDL and completed ledger result:\n%s", searchOut)
	}
}

// Scenario 2: 50 Classical Books + 1,500-entry lookup Glossary + Reference Image Asset (copy mode)
func TestScenario2_50BooksGlossaryAndAssets(t *testing.T) {
	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "books-project")
	_ = os.MkdirAll(projDir, 0o755)
	mustRunLBM(t, "", "init", "--dir", projDir, "--name", "classical-50books", "--no-inherit")

	// Core always-inject style rule (tiny)
	mustRunLBM(t, "", "pin", "add", "--vault", projDir, "--file", "00-style.md", "--id", "pin_style", "--priority", "10", "--inject", "always",
		"文言文翻译规范：保留古韵，官职与专有名词严格按术语表译法，配图采用扁平国风青绿山水。")

	// Huge 1,500-entry lookup glossary (MUST NOT bloat brief!)
	var glossBuf strings.Builder
	glossBuf.WriteString("- 司马青衫 -> 典出白居易《琵琶行》，固定译为「青衫司马（江州司马泪湿青衫）」\n")
	for i := 1; i < 1500; i++ {
		fmt.Fprintf(&glossBuf, "- 专名典故%04d -> 标准译法条目%04d（保留古称）\n", i, i)
	}
	mustRunLBM(t, glossBuf.String(), "pin", "add", "--vault", projDir, "--file", "10-glossary.md", "--id", "pin_glossary", "--priority", "20", "--inject", "lookup")

	// Verify brief stays compact (< 500 tokens!) and lists glossary as lookup table
	briefJSON := mustRunLBM(t, "", "brief", "--vault", projDir, "--project-only", "--json")
	var briefData struct {
		PinTokensEst   int `json:"pin_tokens_est"`
		BudgetExceeded bool `json:"budget_exceeded"`
		LookupPins     []struct {
			ID      string `json:"id"`
			Entries int    `json:"entries"`
		} `json:"lookup_pins"`
	}
	if err := json.Unmarshal([]byte(briefJSON), &briefData); err != nil {
		t.Fatal(err)
	}
	if briefData.BudgetExceeded || briefData.PinTokensEst > 500 {
		t.Fatalf("lookup glossary leaked into always-pin budget! tokens=%d", briefData.PinTokensEst)
	}
	if len(briefData.LookupPins) != 1 || briefData.LookupPins[0].Entries != 1500 {
		t.Fatalf("expected 1 lookup pin with 1500 entries, got %+v", briefData.LookupPins)
	}

	// Ingest 50 books (5 chapters each = 250 chunks)
	booksFile := filepath.Join(tmp, "books_50.jsonl")
	var bb bytes.Buffer
	for b := 1; b <= 50; b++ {
		for ch := 1; ch <= 5; ch++ {
			content := fmt.Sprintf("第%d卷第%d章正文：山河岁月，春秋笔法，录记旧事若干。", b, ch)
			if b == 4 && ch == 9%5 {
				content = "第4卷第4章正文：座中泣下谁最多，江州司马青衫湿。前译定稿：青衫司马泪湿衣襟。"
			}
			if b == 38 && ch == 2 {
				content = "第38卷第2章正文：秋夜闻琵琶声，复引司马青衫之叹，须与前卷相呼应。"
			}
			rec := model.Record{
				RefID:         fmt.Sprintf("c_book%02d_ch%02d", b, ch),
				TS:            1700000000 + int64(b*100+ch),
				SourceType:    "book",
				SourcePath:    fmt.Sprintf("books/book-%02d/ch-%02d.txt", b, ch),
				Locator:       fmt.Sprintf("Book%02d#Ch%02d", b, ch),
				ExtractMethod: "native",
				ExtractConf:   1.0,
				SessionID:     fmt.Sprintf("book_%02d", b),
				Seq:           ch,
				Tags:          []string{"古籍"},
				Content:       content,
			}
			line, _ := json.Marshal(rec)
			bb.Write(line)
			bb.WriteByte('\n')
		}
	}
	_ = os.WriteFile(booksFile, bb.Bytes(), 0o644)
	mustRunLBM(t, "", "ingest", "--vault", projDir, "--jsonl", booksFile, "--seal")

	// Register a reference image asset in copy mode
	imgPath := filepath.Join(tmp, "scholar_ref.png")
	_ = os.WriteFile(imgPath, []byte("\x89PNG\r\n\x1a\nFAKE_IMAGE_BYTES_FOR_TEST"), 0o644)
	assetOut := mustRunLBM(t, "", "ingest", "--vault", projDir, "--asset",
		"--desc", "青衫文士江边听琵琶参考图，扁平国风",
		"--prompt", "flat chinese ink style, scholar in cyan robe by autumn river, muted teal palette",
		"--tag", "人设,国风", imgPath)
	t.Logf("Scenario 2 asset: %s", strings.TrimSpace(assetOut))

	// Recall Book 38 Ch 2 -> MUST auto-attach matched "司马青衫" entry from 1,500-entry lookup glossary!
	recallOut := mustRunLBM(t, "", "recall", "--vault", projDir, "c_book38_ch02")
	if !strings.Contains(recallOut, "Auto-Matched Lookup Glossary Entries") || !strings.Contains(recallOut, "青衫司马（江州司马泪湿青衫）") {
		t.Fatalf("expected recall to auto-attach matched lookup glossary entry:\n%s", recallOut)
	}

	// Search "司马青衫" -> hits both Book 4 and Book 38
	sOut := mustRunLBM(t, "", "search", "--vault", projDir, "--type", "book", "司马青衫")
	if !strings.Contains(sOut, "c_book04_ch04") || !strings.Contains(sOut, "c_book38_ch02") {
		t.Fatalf("expected search for 司马青衫 to hit book 4 and book 38:\n%s", sOut)
	}

	// Search asset by style description
	aSearch := mustRunLBM(t, "", "search", "--vault", projDir, "--type", "asset", "青衫文士 国风")
	if !strings.Contains(aSearch, "scholar_ref.png") {
		t.Fatalf("expected asset search to find scholar_ref.png:\n%s", aSearch)
	}
}

// Scenario 3: Cross-Year Personal Assistant Chat Assembly + Dual-Brain Isolation + Git Sync Rebuild + Stash + Secret Guard
func TestScenario3_CrossYearChatDualBrainAndGitSync(t *testing.T) {
	tmp := t.TempDir()
	globalDir := filepath.Join(tmp, "global-brain")
	projDir := filepath.Join(tmp, "team-project")
	_ = os.MkdirAll(projDir, 0o755)
	t.Setenv("LBM_GLOBAL_DIR", globalDir)

	mustRunLBM(t, "", "init", "--global", "--name", "my-personal-brain")
	mustRunLBM(t, "", "init", "--dir", projDir, "--name", "team-alpha")

	// Global personal pin vs Project team pin
	mustRunLBM(t, "", "pin", "add", "--scope", "global", "--file", "00-me.md", "--id", "pin_global_me",
		"个人偏好：回答直奔主题，默认使用 Go 与 TypeScript。")
	mustRunLBM(t, "", "pin", "add", "--vault", projDir, "--file", "00-team.md", "--id", "pin_team_v1",
		"团队旧规范：API 走 XML。")
	// Team mate supersedes v1 with v2
	mustRunLBM(t, "", "pin", "add", "--vault", projDir, "--file", "01-team-v2.md", "--id", "pin_team_v2",
		"--supersedes", "pin_team_v1", "--author", "colleague-mac",
		"团队新规范：API 统一走 JSON。")

	// Verify dual-brain merge vs --project-only isolation AND supersedes filtering
	mergedBrief := mustRunLBM(t, "", "brief", "--vault", projDir)
	if !strings.Contains(mergedBrief, "个人偏好：回答直奔主题") || !strings.Contains(mergedBrief, "API 统一走 JSON") {
		t.Fatalf("expected merged brief to include global + active v2:\n%s", mergedBrief)
	}
	if strings.Contains(mergedBrief, "API 走 XML") {
		t.Fatalf("superseded pin_team_v1 should NOT appear in brief:\n%s", mergedBrief)
	}

	teamOnlyBrief := mustRunLBM(t, "", "brief", "--vault", projDir, "--project-only")
	if strings.Contains(teamOnlyBrief, "个人偏好：回答直奔主题") {
		t.Fatalf("--project-only MUST exclude global brain:\n%s", teamOnlyBrief)
	}

	// Secret guard blocks API key, --redact masks it cleanly
	code, _, errOut := runLBM(t, "", "pin", "add", "--vault", projDir, "--file", "bad.md", "my key is sk-proj-1234567890abcdefghijklmnop")
	if code == 0 || !strings.Contains(errOut, "secret guard blocked") {
		t.Fatalf("expected secret guard to block API key, got code=%d err=%s", code, errOut)
	}
	mustRunLBM(t, "", "pin", "add", "--vault", projDir, "--file", "redacted.md", "--redact", "my key is sk-proj-1234567890abcdefghijklmnop")

	// Ingest 80 chat messages across two different years into Global Brain (force multiple blocks across seq boundaries)
	chatFile := filepath.Join(tmp, "chat_multiyear.jsonl")
	var cb bytes.Buffer
	tsMarch := time.Date(2025, 3, 14, 14, 0, 0, 0, time.UTC).Unix()
	tsAug := time.Date(2025, 8, 2, 10, 0, 0, 0, time.UTC).Unix()

	// 40 messages on 2025-03-14 (BlockMaxItems=32 -> crosses block boundary between seq 32 and 33!)
	for i := 1; i <= 40; i++ {
		sp := []string{"成员甲"}
		content := fmt.Sprintf("日常闲聊消息 #%d，讨论项目进度。", i)
		if i == 31 {
			sp = []string{"成员甲"}
			content = "大家注意一下，下周开始财务制度有调整。"
		} else if i == 32 {
			sp = []string{"成员乙"}
			content = "我刚确认了，5万元以上的报销必须附上正式合同编号才能过审。"
		} else if i == 33 {
			sp = []string{"成员甲"}
			content = "收到，那我们把合同扫描件都归档好，避免报销被打回。"
		}
		rec := model.Record{
			RefID:      fmt.Sprintf("c_20250314_%04d", i),
			TS:         tsMarch + int64(i*60),
			SourceType: "chat",
			SessionID:  "group_project",
			Seq:        i,
			Speakers:   sp,
			Tags:       []string{"工作群"},
			Content:    content,
		}
		b, _ := json.Marshal(rec)
		cb.Write(b)
		cb.WriteByte('\n')
	}
	// 20 messages on 2025-08-02 in a different session
	for i := 1; i <= 20; i++ {
		sp := []string{"成员乙"}
		content := fmt.Sprintf("私聊杂项 #%d", i)
		if i == 10 {
			content = "之前说的5万报销补充口径：跨季度的合同也需要补交签收单。"
		}
		rec := model.Record{
			RefID:      fmt.Sprintf("c_20250802_%04d", i),
			TS:         tsAug + int64(i*60),
			SourceType: "chat",
			SessionID:  "dm_member_b",
			Seq:        i,
			Speakers:   sp,
			Tags:       []string{"私聊"},
			Content:    content,
		}
		b, _ := json.Marshal(rec)
		cb.Write(b)
		cb.WriteByte('\n')
	}
	_ = os.WriteFile(chatFile, cb.Bytes(), 0o644)
	mustRunLBM(t, "", "ingest", "--scope", "global", "--jsonl", chatFile, "--seal")

	// Simulate syncing to a NEW computer: delete .cache/index.sqlite completely, then run `lbm sync`
	dbPath := filepath.Join(globalDir, ".cache", index.IndexDBName)
	if err := os.Remove(dbPath); err != nil {
		t.Fatalf("failed to remove cache sqlite: %v", err)
	}
	syncOut := mustRunLBM(t, "", "sync", "--scope", "global")
	t.Logf("Scenario 3 rebuild index on new device: %s", strings.TrimSpace(syncOut))

	// Search without knowing dates! (testing flags AFTER positional query!)
	sOut := mustRunLBM(t, "", "search", "报销 合同 5万", "--scope", "global", "--speaker", "成员甲,成员乙", "--type", "chat")
	if !strings.Contains(sOut, "c_20250314_0032") || !strings.Contains(sOut, "c_20250802_0010") {
		t.Fatalf("expected cross-year chat search to hit both 2025-03-14 and 2025-08-02:\n%s", sOut)
	}

	// Recall with --around 2 across the block boundary (testing flags AFTER positional ref_ids!)
	recOut := mustRunLBM(t, "", "recall", "c_20250314_0032", "c_20250802_0010", "--around", "2", "--scope", "global")
	if !strings.Contains(recOut, "Segment 1: 2025-03-14") || !strings.Contains(recOut, "Segment 2: 2025-08-02") {
		t.Fatalf("expected 2 chronological segments:\n%s", recOut)
	}
	// Verify cross-block neighbor seq 31 AND seq 33 were pulled seamlessly!
	if !strings.Contains(recOut, "下周开始财务制度有调整") || !strings.Contains(recOut, "避免报销被打回") {
		t.Fatalf("expected --around 2 to pull cross-block neighbors (seq 31 and 33):\n%s", recOut)
	}

	// Test `lbm stash` offloading a 200-line log
	var bigLog strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&bigLog, "LOG LINE %03d: compiling module_x ok\n", i)
	}
	stashOut := mustRunLBM(t, bigLog.String(), "stash", "--vault", projDir, "--tag", "build")
	if !strings.Contains(stashOut, "194 lines omitted") || !strings.Contains(stashOut, "ref_id=st_") {
		t.Fatalf("unexpected stash output:\n%s", stashOut)
	}
}

// Scenario 4: 8,000 Finance/Tax Files (--link-only, directory-path FTS5, unreadable tracking, tree, lbm verify)
func TestScenario4_8000FinanceFilesAndVerify(t *testing.T) {
	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "finance-tax-8000")
	_ = os.MkdirAll(projDir, 0o755)
	mustRunLBM(t, "", "init", "--dir", projDir, "--name", "tax-audit-8000", "--no-inherit")

	// Pin B-city entity mapping
	mustRunLBM(t, "", "pin", "add", "--vault", projDir, "--file", "00-city-b.md", "--id", "pin_city_b",
		"B市分公司税号：91320111MA12345678；房东：B市科创园物业有限公司；经办人：经办人A。")

	// Generate 8,000 finance/tax records (mix of native, OCR, parent-dir-only clues, and 32 unreadable files)
	finFile := filepath.Join(tmp, "finance_8000.jsonl")
	var fb bytes.Buffer
	baseTS := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC).Unix()

	for i := 1; i <= 8000; i++ {
		rec := model.Record{
			RefID:         fmt.Sprintf("c_fin_%05d", i),
			TS:            baseTS + int64(i*3600),
			SourceType:    "doc",
			SourcePath:    fmt.Sprintf("2023/本部日常/voucher_%05d.xlsx", i),
			Locator:       "Sheet1!A1",
			ExtractMethod: "native",
			ExtractConf:   1.0,
			Status:        "ok",
			SessionID:     "2023/本部日常",
			Seq:           i,
			Content:       fmt.Sprintf("本部日常记账凭证编号 %05d，办公用品采购 120 元。", i),
		}
		switch {
		case i == 1001:
			// Tax declaration with NO "B市" text — only tax ID!
			rec.SourcePath = "2023/税务申报/vat_2023q2.pdf"
			rec.Locator = "Page 1"
			rec.SessionID = "2023/税务申报"
			rec.Content = "增值税及附加税申报表 纳税人识别号：91320111MA12345678 应纳税额：128,450.00元"
		case i == 2500:
			// Scanned receipt named IMG_001.jpg — "B市" ONLY appears in parent directory path!
			rec.SourcePath = "2023年B市房租/IMG_001.jpg"
			rec.Locator = "OCR"
			rec.ExtractMethod = "ocr"
			rec.ExtractConf = 0.86
			rec.SessionID = "2023年B市房租"
			rec.Content = "收款收据 金额 45000元 科创园物业 三季度办公场地租赁"
		case i > 8000-32:
			// 32 encrypted / unreadable files (MUST NOT be silently ignored)
			rec.SourcePath = fmt.Sprintf("2023/B市加密归档/secret_%02d.xlsx", i-(8000-32))
			rec.Status = "unreadable"
			rec.FailReason = "password-protected Excel workbook"
			rec.Content = ""
			rec.Tags = []string{"encrypted"}
		}
		b, _ := json.Marshal(rec)
		fb.Write(b)
		fb.WriteByte('\n')
	}
	_ = os.WriteFile(finFile, fb.Bytes(), 0o644)

	t0 := time.Now()
	ingestOut := mustRunLBM(t, "", "ingest", "--vault", projDir, "--jsonl", finFile, "--seal")
	t.Logf("Scenario 4 ingest+seal+index 8000 files in %v: %s", time.Since(t0), strings.TrimSpace(ingestOut))

	// Register a real external file using --link-only (verify NO blob copy created!)
	extFile := filepath.Join(tmp, "external_bank_slip.pdf")
	_ = os.WriteFile(extFile, []byte("%PDF-1.4 BANK SLIP 45000 RMB TO KECHUANGYUAN"), 0o644)
	linkOut := mustRunLBM(t, "", "ingest", "--vault", projDir, "--asset", "--link-only",
		"--desc", "2023年9月15日工行8842向B市科创园物业转账45000元银行回单",
		"--method", "ocr", "--conf", "0.91", "--json", extFile)
	var linkedAsset model.AssetSidecar
	if err := json.Unmarshal([]byte(linkOut), &linkedAsset); err != nil {
		t.Fatal(err)
	}
	blobs, _ := os.ReadDir(filepath.Join(projDir, ".lbm", "assets", "blobs"))
	if len(blobs) != 0 {
		t.Fatalf("--link-only MUST NOT copy file into assets/blobs/, found %d files", len(blobs))
	}

	// 1. Brief MUST alert unreadable=32
	briefOut := mustRunLBM(t, "", "brief", "--vault", projDir, "--project-only")
	if !strings.Contains(briefOut, "unreadable=32") {
		t.Fatalf("brief missing unreadable=32 alert:\n%s", briefOut)
	}

	// 2. Search "增值税 OR 完税证明" with tax ID filter hits c_fin_01001 even without "B市"
	tSearch := time.Now()
	sTax := mustRunLBM(t, "", "search", "--vault", projDir, "--filter", "B市 OR 91320111MA12345678", "增值税 OR 完税证明")
	t.Logf("Scenario 4 search over 8000 files took %v", time.Since(tSearch))
	if !strings.Contains(sTax, "c_fin_01001") {
		t.Fatalf("expected tax ID filter search to hit c_fin_01001:\n%s", sTax)
	}

	// 3. Search "B市" hits IMG_001.jpg PURELY via parent directory name in source_path!
	sDir := mustRunLBM(t, "", "search", "--vault", projDir, "B市 科创园物业")
	if !strings.Contains(sDir, "c_fin_02500") {
		t.Fatalf("expected parent directory name in source_path to match B市:\n%s", sDir)
	}

	// 4. Search --status unreadable finds all 32 encrypted files
	sUnr := mustRunLBM(t, "", "search", "--vault", projDir, "--status", "unreadable", "--limit", "50", "--json")
	var unrRes index.SearchResult
	_ = json.Unmarshal([]byte(sUnr), &unrRes)
	if unrRes.TotalHits != 32 {
		t.Fatalf("expected 32 unreadable hits, got %d", unrRes.TotalHits)
	}

	// 5. Tree view works cleanly
	treeOut := mustRunLBM(t, "", "tree", "--vault", projDir, "--depth", "2")
	if !strings.Contains(treeOut, "2023年B市房租") || !strings.Contains(treeOut, "32 unreadable") {
		t.Fatalf("unexpected tree output:\n%s", treeOut)
	}

	// 6. Verify PASS on truthful report (and flags OCR spot-check!)
	goodReport := filepath.Join(tmp, "good_tax_report.md")
	_ = os.WriteFile(goodReport, []byte(fmt.Sprintf(
		"# B市税务核查清单\n- 2023Q2 增值税申报表 (`c_fin_01001`)\n- 2023Q3 房租扫描收据 (`c_fin_02500`)\n- 银行转账回单 (`%s`)\n- 依据铁律 (`ref: pin_city_b`)\n",
		linkedAsset.RefID,
	)), 0o644)
	code, vOut, _ := runLBM(t, "", "verify", "--vault", projDir, goodReport)
	if code != 0 || !strings.Contains(vOut, "VERIFY [PASS]") || !strings.Contains(vOut, "ocr_spot_check: 2") {
		t.Fatalf("expected verify PASS with 2 OCR spot checks, got code=%d:\n%s", code, vOut)
	}

	// 7. Verify FAIL when AI hallucinates a fake ref_id!
	badReport := filepath.Join(tmp, "hallucinated_report.md")
	_ = os.WriteFile(badReport, []byte("- 2023Q3 发票 (`c_fin_01001`)\n- 伪造的完税证明 (`c_20261128_deadbeef`)\n"), 0o644)
	code, vBadOut, _ := runLBM(t, "", "verify", "--vault", projDir, badReport)
	if code == 0 || !strings.Contains(vBadOut, "VERIFY [FAIL]") || !strings.Contains(vBadOut, "[INVALID] c_20261128_deadbeef") {
		t.Fatalf("expected verify to catch hallucinated ref_id, got code=%d:\n%s", code, vBadOut)
	}

	// 8. Verify catches tampered/modified --link-only external file on disk!
	_ = os.WriteFile(extFile, []byte("TAMPERED CONTENT"), 0o644)
	code, vTamperOut, _ := runLBM(t, "", "verify", "--vault", projDir, goodReport)
	if code == 0 || !strings.Contains(vTamperOut, "HASH_MISMATCH") {
		t.Fatalf("expected verify to detect tampered --link-only file, got code=%d:\n%s", code, vTamperOut)
	}
}
