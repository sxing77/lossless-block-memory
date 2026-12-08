package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lossless-block-memory/lbm/internal/guard"
	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

func runCLIForV05(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	var out, errBuf bytes.Buffer
	code := Run(args, strings.NewReader(stdin), &out, &errBuf)
	if code != 0 {
		t.Fatalf("lbm %v failed (code=%d): stderr=%s stdout=%s", args, code, errBuf.String(), out.String())
	}
	return out.String()
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return string(out)
}

func TestV05_TwoMachineOrderIndependentGitSyncAndFixes(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}

	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	bareRemote := filepath.Join(tmp, "remote.git")
	homePC := filepath.Join(tmp, "home-pc-brain")
	workPC := filepath.Join(tmp, "work-pc-brain")
	_ = os.MkdirAll(fakeHome, 0o755)
	_ = os.MkdirAll(bareRemote, 0o755)
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)

	// 1. Setup bare Git remote + initial vault on Home PC
	runGitTest(t, bareRemote, "init", "--bare", "-b", "main")
	t.Setenv("LBM_DEVICE_ID", "home-pc")
	t.Setenv("LBM_GLOBAL_DIR", homePC)
	runCLIForV05(t, "", "init", "--global", "--dir", homePC, "--name", "shared-brain")
	runGitTest(t, homePC, "init", "-b", "main")
	runGitTest(t, homePC, "config", "user.email", "test@example.com")
	runGitTest(t, homePC, "config", "user.name", "Test")
	runGitTest(t, homePC, "remote", "add", "origin", bareRemote)
	runCLIForV05(t, "", "ingest", "--vault", homePC, "--ref-id", "c_init_1", "--ns", "notes", "--note", "初始共享规则：双机同步测试基线", "--seal")
	runGitTest(t, homePC, "add", "-A")
	runGitTest(t, homePC, "commit", "-m", "init vault")
	runGitTest(t, homePC, "push", "-u", "origin", "main")

	// Verify packs/manifest.json was NOT created (zero-conflict design!)
	if _, err := os.Stat(filepath.Join(homePC, "packs", "manifest.json")); !os.IsNotExist(err) {
		t.Fatalf("packs/manifest.json MUST NOT be created in v0.5 zero-conflict storage")
	}

	// 2. Clone on Work PC
	runGitTest(t, tmp, "clone", bareRemote, workPC)
	runGitTest(t, workPC, "config", "user.email", "test@example.com")
	runGitTest(t, workPC, "config", "user.name", "Test")

	// 3. BOTH machines work OFFLINE concurrently (neither pulls first!):
	//    - Home PC writes notes + chat + seals packs (device=home-pc)
	//    - Work PC writes notes + chat + tombstone + seals packs (device=work-pc)
	t.Setenv("LBM_DEVICE_ID", "home-pc")
	t.Setenv("LBM_GLOBAL_DIR", homePC)
	runCLIForV05(t, "", "ingest", "--vault", homePC, "--ref-id", "c_home_1", "--ns", "notes", "--note", "家里电脑离线记录：周末旅行计划清单", "--seal")
	runCLIForV05(t, "", "ingest", "--vault", homePC, "--ref-id", "c_home_hot", "--ns", "chat", "--type", "chat", "--note", "家里电脑热区未封包消息")

	t.Setenv("LBM_DEVICE_ID", "work-pc")
	t.Setenv("LBM_GLOBAL_DIR", workPC)
	// Confirm Vault.Open dynamically uses work-pc (NOT home-pc!)
	wv, err := vault.Open(workPC, "global")
	if err != nil || wv.Config.DeviceID != "work-pc" {
		t.Fatalf("expected Work PC to derive device_id='work-pc', got %q (err=%v)", wv.Config.DeviceID, err)
	}
	runCLIForV05(t, "", "ingest", "--vault", workPC, "--ref-id", "c_work_1", "--ns", "notes", "--note", "公司电脑离线记录：储能并网调度协议评审结论", "--seal")
	runCLIForV05(t, "", "ingest", "--vault", workPC, "--ref-id", "c_work_hot", "--ns", "chat", "--type", "chat", "--note", "公司电脑热区未封包消息")

	// 4. Order-independent push: Home PC pushes first, then Work PC pushes WITHOUT manual pull first!
	t.Setenv("LBM_DEVICE_ID", "home-pc")
	t.Setenv("LBM_GLOBAL_DIR", homePC)
	runCLIForV05(t, "", "sync", "--vault", homePC, "--push")

	t.Setenv("LBM_DEVICE_ID", "work-pc")
	t.Setenv("LBM_GLOBAL_DIR", workPC)
	workSyncOut := runCLIForV05(t, "", "sync", "--vault", workPC, "--push")
	if !strings.Contains(workSyncOut, "git pulled") || !strings.Contains(workSyncOut, "git pushed") {
		t.Fatalf("expected work-pc sync --push to pull+rebase+push cleanly:\n%s", workSyncOut)
	}
	// Work PC MUST immediately see Home PC's records (both sealed & hot) right after sync --push!
	wSearch := runCLIForV05(t, "", "search", "--vault", workPC, "周末旅行计划清单")
	if !strings.Contains(wSearch, "c_home_1") {
		t.Fatalf("Work PC should immediately see Home PC's c_home_1 after sync --push:\n%s", wSearch)
	}

	// Now Home PC pulls (even with local sync --push / --pull) and MUST see Work PC's records!
	t.Setenv("LBM_DEVICE_ID", "home-pc")
	t.Setenv("LBM_GLOBAL_DIR", homePC)
	runCLIForV05(t, "", "sync", "--vault", homePC, "--pull")
	hSearch := runCLIForV05(t, "", "search", "--vault", homePC, "储能并网调度协议")
	if !strings.Contains(hSearch, "c_work_1") {
		t.Fatalf("Home PC should immediately see Work PC's c_work_1 after sync --pull:\n%s", hSearch)
	}
	// Both vaults MUST pass `lbm doctor` with 0 hash mismatches!
	if docH := runCLIForV05(t, "", "doctor", "--vault", homePC); !strings.Contains(docH, "[HEALTHY]") {
		t.Fatalf("Home PC doctor failed:\n%s", docH)
	}
	if docW := runCLIForV05(t, "", "doctor", "--vault", workPC); !strings.Contains(docW, "[HEALTHY]") {
		t.Fatalf("Work PC doctor failed:\n%s", docW)
	}

	// 5. Same-day `move` pack timestamp ordering: chat -> notes MUST survive Rebuild & Compact!
	runCLIForV05(t, "", "ingest", "--vault", homePC, "--ref-id", "c_sameday_mv", "--ns", "chat", "--type", "chat",
		"--note", "同天搬家顺序验证记录：重要生产调优结论", "--seal")
	time.Sleep(1100 * time.Millisecond) // ensure next-second pack timestamp
	runCLIForV05(t, "", "move", "--vault", homePC, "--to", "notes", "c_sameday_mv")
	runCLIForV05(t, "", "sync", "--vault", homePC, "--seal")
	mvSearch := runCLIForV05(t, "", "search", "--vault", homePC, "--ns", "notes", "同天搬家顺序验证记录")
	if !strings.Contains(mvSearch, "c_sameday_mv") {
		t.Fatalf("expected moved record c_sameday_mv to remain in notes after same-day seal+rebuild:\n%s", mvSearch)
	}

	// 6. Full multi-line Private Key Block redaction + Gemini/Bearer secret redaction
	pemSample := "Config:\n-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAsupersecretbody1234567890\nSECONDLINEOFPRIVATEKEY9876543210\n-----END RSA PRIVATE KEY-----\nAIzaSyDummyKeyValueForRedactionTest12345\nAuthorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.payload.sig\n"
	redacted, cnt := guard.Redact(pemSample)
	if cnt < 3 || strings.Contains(redacted, "supersecretbody") || strings.Contains(redacted, "SECONDLINEOFPRIVATEKEY") ||
		strings.Contains(redacted, "AIzaSyDummy") || strings.Contains(redacted, "eyJhbGci") {
		t.Fatalf("secret guard failed to fully redact multi-line PEM / Gemini / Bearer (cnt=%d):\n%s", cnt, redacted)
	}

	// 7. Per-conversation sharded hook state: two conversations NEVER overwrite each other
	saveConvState(homePC, "conv-alpha", &hookConvState{LastUserInput: "alpha-q", TranscriptOffset: 120, InjectedRefIDs: []string{"r1"}})
	saveConvState(homePC, "conv-beta", &hookConvState{LastUserInput: "beta-q", TranscriptOffset: 450, InjectedRefIDs: []string{"r2"}})
	csA := loadConvState(homePC, "conv-alpha")
	csB := loadConvState(homePC, "conv-beta")
	if csA.TranscriptOffset != 120 || csB.TranscriptOffset != 450 || len(csA.InjectedRefIDs) != 1 || len(csB.InjectedRefIDs) != 1 {
		t.Fatalf("per-conversation hook state shards collided: A=%+v B=%+v", csA, csB)
	}

	// 8. Chinese exact-phrase relevance bonus: intact proper noun beats scattered bigrams
	runCLIForV05(t, "", "ingest", "--vault", homePC, "--ref-id", "c_scattered", "--ns", "notes",
		"--note", "六边形状设计与双旗杆舰队原木模型评估")
	runCLIForV05(t, "", "ingest", "--vault", homePC, "--ref-id", "c_exact_phrase", "--ns", "notes",
		"--note", "今日评审：六边形双旗舰原型视觉升级方案")
	phJSON := runCLIForV05(t, "", "search", "--vault", homePC, "--json", "六边形双旗舰原型")
	var phRes index.SearchResult
	_ = json.Unmarshal([]byte(phJSON), &phRes)
	if len(phRes.Hits) == 0 || phRes.Hits[0].RefID != "c_exact_phrase" {
		t.Fatalf("expected exact Chinese phrase hit c_exact_phrase ranked #1, got: %+v", phRes.Hits)
	}

	// 9. `lbm stats` & `lbm doctor --hooks`
	statsOut := runCLIForV05(t, "", "stats", "--vault", homePC)
	if !strings.Contains(statsOut, "LBM STATS") || !strings.Contains(statsOut, "notes") || !strings.Contains(statsOut, "Git Sync") {
		t.Fatalf("unexpected lbm stats output:\n%s", statsOut)
	}
	hookDocOut := runCLIForV05(t, "", "doctor", "--vault", homePC, "--hooks")
	if !strings.Contains(hookDocOut, "HOOK DIAGNOSTICS") || !strings.Contains(hookDocOut, "Live Auto-Recall Search Probe") {
		t.Fatalf("unexpected lbm doctor --hooks output:\n%s", hookDocOut)
	}

	// 10. Local `lbm ui` HTTP API end-to-end test via httptest (index, stats, note, search, recall, forget)
	hv, err := vault.Open(homePC, "global")
	if err != nil {
		t.Fatal(err)
	}
	mux := newUIHandler(hv, "global")

	// GET /
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "LBM Memory Console") {
		t.Fatalf("UI root page failed: code=%d", rr.Code)
	}
	// POST /api/note
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/note", strings.NewReader(`{"text":"UI界面新建笔记：分布式缓存淘汰策略","ns":"notes","tags":"ui"}`)))
	if rr.Code != 200 {
		t.Fatalf("POST /api/note failed: code=%d body=%s", rr.Code, rr.Body.String())
	}
	var noteResp struct {
		OK    bool   `json:"ok"`
		RefID string `json:"ref_id"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &noteResp)
	if !noteResp.OK || noteResp.RefID == "" {
		t.Fatalf("invalid /api/note response: %s", rr.Body.String())
	}
	// GET /api/search
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/search?q=%E5%88%86%E5%B8%83%E5%BC%8F%E7%BC%93%E5%AD%98", nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), noteResp.RefID) {
		t.Fatalf("GET /api/search failed: code=%d body=%s", rr.Code, rr.Body.String())
	}
	// GET /api/recall
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/recall?ref="+noteResp.RefID, nil))
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), "分布式缓存淘汰策略") {
		t.Fatalf("GET /api/recall failed: code=%d body=%s", rr.Code, rr.Body.String())
	}
	// POST /api/forget
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/forget", strings.NewReader(`{"ref_id":"`+noteResp.RefID+`"}`)))
	if rr.Code != 200 {
		t.Fatalf("POST /api/forget failed: code=%d body=%s", rr.Code, rr.Body.String())
	}
}
