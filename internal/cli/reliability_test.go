package cli_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func reviewVault(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	mustRunLBM(t, "", "init", "--dir", d, "--no-inherit")
	return d
}

func TestRapidReplace(t *testing.T) {
	d := reviewVault(t)
	check := func(want string) {
		got := mustRunLBM(t, "", "recall", "--vault", d, "stable")
		if !strings.Contains(got, want) {
			t.Errorf("expected %s, got %s", want, got)
		}
	}
	for i := 1; i <= 10; i++ {
		v := fmt.Sprintf("version-%02d", i)
		mustRunLBM(t, "", "ingest", "--vault", d, "--note", v, "--ref-id", "stable", "--replace", "--seal")
		check(v)
	}
	mustRunLBM(t, "", "compact", "--vault", d)
	check("version-10")
}

func TestStalePosition(t *testing.T) {
	d := reviewVault(t)
	for _, id := range []string{"aaa", "bbb"} {
		mustRunLBM(t, "", "ingest", "--vault", d, "--note", "value-"+id, "--ref-id", id)
	}
	files, _ := filepath.Glob(filepath.Join(d, ".lbm", "hot", "*.jsonl"))
	if len(files) != 1 {
		t.Fatal(files)
	}
	f := files[0]
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	l := strings.Split(strings.TrimSpace(string(b)), "\n")
	if err = os.WriteFile(f, []byte(l[1]+"\n"+l[0]+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err = os.Chtimes(f, old, old); err != nil {
		t.Fatal(err)
	}
	got := mustRunLBM(t, "", "recall", "--vault", d, "aaa")
	if !strings.Contains(got, "value-aaa") {
		t.Fatal(got)
	}
}

func TestDocumentRevision(t *testing.T) {
	d := reviewVault(t)
	f := filepath.Join(d, "policy.md")
	write := func(s string) string {
		if err := os.WriteFile(f, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		return mustRunLBM(t, "", "ingest", "--vault", d, f)
	}
	write("oldpolicy")
	out := write("newpolicy")
	id := strings.Split(strings.Split(out, "first=")[1], "]")[0]
	if got := write("newpolicy"); !strings.Contains(got, "Ingested 0") {
		t.Error(got)
	}
	got := mustRunLBM(t, "", "recall", "--vault", d, id, "--around", "1")
	if strings.Contains(got, "oldpolicy") || strings.Count(got, "newpolicy") != 1 {
		t.Fatal(got)
	}
}

func TestIndependentJSONLBatches(t *testing.T) {
	d := reviewVault(t)
	for _, v := range []string{"apple", "orange"} {
		got := mustRunLBM(t, fmt.Sprintf("{\"content\":%q}\n", v), "ingest", "--vault", d, "--jsonl", "-")
		if !strings.Contains(got, "Ingested 1") {
			t.Fatal(got)
		}
	}
}

func TestCompactRetainsDeletionAfterOldPackReturns(t *testing.T) {
	d := reviewVault(t)
	mustRunLBM(t, "", "ingest", "--vault", d, "--note", "obsolete", "--ref-id", "retired", "--seal")
	files, _ := filepath.Glob(filepath.Join(d, ".lbm", "packs", "notes", "*"))
	if len(files) < 2 {
		t.Fatal(files)
	}
	old := map[string][]byte{}
	for _, p := range files {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		old[p] = b
	}
	mustRunLBM(t, "", "forget", "--vault", d, "retired")
	mustRunLBM(t, "", "compact", "--vault", d)
	for p, b := range old {
		if err := os.WriteFile(p, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	mustRunLBM(t, "", "sync", "--vault", d)
	if code, out, _ := runLBM(t, "", "recall", "--vault", d, "retired"); code == 0 || strings.Contains(out, "obsolete") {
		t.Fatal(out)
	}
}

func TestChecksumMismatch(t *testing.T) {
	d := reviewVault(t)
	mustRunLBM(t, "", "ingest", "--vault", d, "--note", "correct", "--ref-id", "id1")
	files, _ := filepath.Glob(filepath.Join(d, ".lbm", "hot", "*.jsonl"))
	if len(files) != 1 {
		t.Fatal(files)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(files[0], []byte(strings.ReplaceAll(string(data), "correct", "corrupt")), 0600); err != nil {
		t.Fatal(err)
	}
	if code, out, stderr := runLBM(t, "", "recall", "--vault", d, "id1"); code == 0 || strings.Contains(out, "corrupt") || !strings.Contains(stderr, "checksum") {
		t.Fatal(code, out, stderr)
	}
}

func TestLargeEscapedLineAndNextWrite(t *testing.T) {
	d := reviewVault(t)
	f := filepath.Join(d, "long.txt")
	if err := os.WriteFile(f, []byte(strings.Repeat("&", 3000000)), 0600); err != nil {
		t.Fatal(err)
	}
	out := mustRunLBM(t, "", "ingest", "--vault", d, f, "--chunk-bytes", "4096")
	if !strings.Contains(out, "Ingested 733 ") {
		t.Fatal(out)
	}
	mustRunLBM(t, "", "ingest", "--vault", d, "--note", "nextwrite", "--ref-id", "next")
	if got := mustRunLBM(t, "", "recall", "--vault", d, "next"); !strings.Contains(got, "nextwrite") {
		t.Fatal(got)
	}
}
