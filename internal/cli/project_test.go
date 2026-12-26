package cli_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

func decision(t *testing.T, d, p, text string, flags ...string) string {
	args := []string{"ledger", "decision", "--vault", d, "--project", p, "--source", "user", "--confirmed", "--json", text}
	var e model.LedgerEvent
	if err := json.Unmarshal([]byte(mustRunLBM(t, "", append(args, flags...)...)), &e); err != nil || e.ID == "" {
		t.Fatal(err)
	}
	return e.ID
}
func view(t *testing.T, d string) map[string][]vault.DecisionView {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(mustRunLBM(t, "", "brief", "--vault", d, "--project", "x", "--json")), &raw); err != nil {
		t.Fatal(err)
	}
	out := map[string][]vault.DecisionView{}
	for _, k := range []string{"decisions", "preferences", "recent_status", "pending", "conflicts"} {
		var v []vault.DecisionView
		if err := json.Unmarshal(raw[k], &v); err != nil {
			t.Fatal(err)
		}
		out[k] = v
	}
	return out
}
func projectHits(t *testing.T, d string, args ...string) []index.SearchHit {
	var r index.SearchResult
	a := append([]string{"search", "--vault", d, "--json"}, args...)
	if err := json.Unmarshal([]byte(mustRunLBM(t, "", a...)), &r); err != nil {
		t.Fatal(err)
	}
	return r.Hits
}
func TestDecisionLifecycle(t *testing.T) {
	d := reviewVault(t)
	a := decision(t, d, "x", "first policy", "--note", "verbatim")
	b := decision(t, d, "x", "second policy", "--supersedes", a)
	c := decision(t, d, "x", "third policy", "--supersedes", b, "--refs", a)
	h := projectHits(t, d, "--project", "x", "policy")
	if len(h) != 1 || h[0].RefID != c || h[0].DecisionState != "active" || h[0].Evidence[0] != a || h[0].Supersedes != b {
		t.Fatal(h)
	}
	r := decision(t, d, "x", "cancel", "--revoke", c)
	e := decision(t, d, "x", "temporary", "--expires", "2001-01-01T00:00:00Z")
	if len(projectHits(t, d, "--project", "x")) != 0 || len(view(t, d)["decisions"]) != 0 {
		t.Fatal("inactive decision resurfaced")
	}
	want := map[string]string{a: "superseded", b: "superseded", c: "revoked", r: "revocation", e: "expired"}
	for _, hit := range projectHits(t, d, "--project", "x", "--history") {
		if want[hit.RefID] != hit.DecisionState {
			t.Fatal(hit)
		}
		delete(want, hit.RefID)
	}
	if len(want) > 0 {
		t.Fatal(want)
	}
	if s := mustRunLBM(t, "", "recall", "--vault", d, a); !strings.Contains(s, "verbatim") {
		t.Fatal(s)
	}
}
func TestProjectConflictAndTrust(t *testing.T) {
	d := reviewVault(t)
	a := decision(t, d, "x", "alpha", "--topic", "price")
	b := decision(t, d, "x", "beta", "--topic", "price")
	if v := view(t, d); len(v["conflicts"]) != 2 || len(v["decisions"]) != 0 {
		t.Fatal(v)
	}
	decision(t, d, "x", "remove", "--revoke", b)
	for _, source := range []string{"ai", "summary"} {
		args := []string{"ledger", "decision", "--vault", d, "--project", "x", "--source", source, "--supersedes", a, "suggested"}
		if code, _, _ := runLBM(t, "", append(args, "--confirmed")...); code == 0 {
			t.Fatal(source)
		}
		mustRunLBM(t, "", args...)
	}
	if code, _, _ := runLBM(t, "", "ledger", "decision", "--vault", d, "--project", "xx", "--source", "user", "--confirmed", "--revoke", a, "bad"); code == 0 {
		t.Fatal("cross-project revoke")
	}
	decision(t, d, "xx", "foreign")
	decision(t, d, "x", "style", "--category", "preference")
	decision(t, d, "x", "work", "--category", "status")
	v := view(t, d)
	if len(v["pending"]) != 2 || len(v["decisions"]) != 1 || v["decisions"][0].ID != a || len(v["recent_status"]) != 1 || len(v["preferences"]) != 1 {
		t.Fatal(v)
	}
	decision(t, d, "x", "explicit", "--conflicts", a)
	if len(view(t, d)["conflicts"]) != 2 {
		t.Fatal("missing conflict")
	}
}
func TestLegacyAndProjectSearch(t *testing.T) {
	d := reviewVault(t)
	mustRunLBM(t, `{"kind":"decision","id":"old","summary":"old rule","ts":100}`, "ledger", "import", "--vault", d, "-")
	if h := projectHits(t, d); len(h) != 1 || h[0].DecisionState != "legacy" {
		t.Fatal(h)
	}
	if !strings.Contains(mustRunLBM(t, "", "brief", "--vault", d), "old rule") {
		t.Fatal("legacy record missing")
	}
	for _, p := range []string{"x", "xx"} {
		mustRunLBM(t, "", "ingest", "--vault", d, "--note", "project evidence", "--project", p, "--ref-id", "note"+p)
	}
	h := projectHits(t, d, "--project", "x", "--limit", "1")
	if len(h) != 1 || h[0].Project != "x" || h[0].RefID != "notex" || h[0].TS == 0 || h[0].Source == "" {
		t.Fatal(h)
	}
	for i := 0; i < 3; i++ {
		mustRunLBM(t, "", "recall", "--vault", d, "notex")
	}
	for _, items := range view(t, d) {
		if len(items) > 0 {
			t.Fatal(items)
		}
	}
}
func TestDecisionBranchAndExpiryBoundary(t *testing.T) {
	var rows []vault.LedgerFileEvent
	for _, pair := range [][2]string{{"a", ""}, {"b", "a"}, {"c", "a"}, {"d", "b"}} {
		rows = append(rows, vault.LedgerFileEvent{Event: model.LedgerEvent{Kind: "decision", ID: pair[0], Supersedes: pair[1], Source: "user", Confirmed: true}})
	}
	rows[2].Event.ExpiresAt = 100
	if s := vault.Decisions(rows, 99); s["d"].State != "conflict" || s["c"].State != "conflict" {
		t.Fatal(s)
	}
	if s := vault.Decisions(rows, 100); s["d"].State != "active" || s["c"].State != "expired" {
		t.Fatal(s)
	}
}

func TestInvalidUTF8DoesNotPoisonHot(t *testing.T) {
	d := reviewVault(t)
	for _, args := range [][]string{{"stash"}, {"ingest"}, {"ingest", "--jsonl", "-"}, {"ledger", "import", "-"}} {
		raw := "invalid\xff"
		if len(args) > 1 {
			raw = "{\"content\":\"valid\"}\n{\"content\":\"bad\xff\"}\n"
		}
		if code, _, msg := runLBM(t, raw, append(args, "--vault", d)...); code == 0 || !strings.Contains(msg, "UTF-8") {
			t.Fatalf("%v %d %s", args, code, msg)
		}
	}
	if got := mustRunLBM(t, "", "export", "--vault", d); strings.TrimSpace(got) != "" {
		t.Fatal(got)
	}
	mustRunLBM(t, "valid \ufffd", "stash", "--vault", d)
	mustRunLBM(t, "", "doctor", "--vault", d)
}

func TestBridgeJSONLMetadata(t *testing.T) {
	d := reviewVault(t)
	body := strings.Repeat("word", 1100)
	line := `{"ref_id":"client","content":"` + body + `","type":"note","session":"bridge","tags":["original"]}`
	mustRunLBM(t, line, "ingest", "--vault", d, "--jsonl", "-", "--tag", "original,project:xiaohulu", "--seal")
	hits := projectHits(t, d, "--project", "xiaohulu")
	if len(hits) != 1 || hits[0].SessionID != "bridge" || hits[0].SourceType != "note" || hits[0].Tags != "original,project:xiaohulu" {
		t.Fatal(hits)
	}
	if !strings.Contains(mustRunLBM(t, "", "recall", "--vault", d, "client"), body) {
		t.Fatal("lost body")
	}
	canonical := `{"ref_id":"canonical","source_type":"chat","type":"note","session_id":"real","session":"fallback","content":"other"}`
	mustRunLBM(t, canonical, "ingest", "--vault", d, "--jsonl", "-", "--project", "p")
	if h := projectHits(t, d, "--project", "p"); len(h) != 1 || h[0].SessionID != "real" || h[0].SourceType != "chat" {
		t.Fatal(h)
	}
	if code, _, _ := runLBM(t, line, "ingest", "--vault", d, "--jsonl", "-", "--tag", "project:a,project:b"); code == 0 {
		t.Fatal("conflicting labels accepted")
	}
}

func TestMixedLedgerStorage(t *testing.T) {
	d := reviewVault(t)
	id := decision(t, d, "x", "privatechoice")
	data := `{"kind":"task","id":"regular","task_id":"abc","status":"done","summary":"visible"}
{"kind":"decision","id":"isolated","source":"ai","summary":"reviewonly"}`
	mustRunLBM(t, data, "ledger", "import", "--vault", d, "-")
	dir := filepath.Join(d, ".lbm")
	paths, err := filepath.Glob(filepath.Join(dir, "ledger", "*.jsonl"))
	if err != nil || len(paths) != 1 {
		t.Fatal(paths, err)
	}
	raw, err := os.ReadFile(paths[0])
	if err != nil || strings.Contains(string(raw), "decision") || !strings.Contains(string(raw), "visible") {
		t.Fatal(err, string(raw))
	}
	if _, err := os.Stat(filepath.Join(dir, ".cache", "index.sqlite")); !os.IsNotExist(err) {
		t.Fatal("legacy cache modified")
	}
	mustRunLBM(t, "", "sync", "--vault", d)
	for _, ref := range []string{id, "isolated", "regular"} {
		if !strings.Contains(mustRunLBM(t, "", "recall", "--vault", d, ref), ref) {
			t.Fatal(ref)
		}
	}
}

func TestProtectStashReadOnlyByOlderClient(t *testing.T) {
	d := reviewVault(t)
	mustRunLBM(t, "", "ingest", "--vault", d, "--ns", "stash", "--note", "old", "--ref-id", "kept", "--ts", "100", "--seal")
	db, err := sql.Open("sqlite", filepath.Join(d, ".lbm", ".cache", "index.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("CREATE TABLE access_stats(ref_id TEXT PRIMARY KEY,recall_count INTEGER,last_recalled_ts INTEGER);INSERT INTO access_stats VALUES('kept',1,200)")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	mustRunLBM(t, "", "compact", "--vault", d, "--prune-stash", "30d")
	if !strings.Contains(mustRunLBM(t, "", "recall", "--vault", d, "kept"), "old") {
		t.Fatal("old client recall ignored")
	}
}
