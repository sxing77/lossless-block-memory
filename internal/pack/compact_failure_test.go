package pack

import (
	"github.com/lossless-block-memory/lbm/internal/model"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompactBlockedDestination(t *testing.T) {
	d := t.TempDir()
	cfg := model.DefaultConfig("test", "dev")
	if _, err := AppendHot(d, "dev", []model.Record{{Namespace: "notes", RefID: "original", Content: "first"}}); err != nil {
		t.Fatal(err)
	}
	res, err := Seal(d, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a legacy root pack and an unavailable output namespace.
	root := filepath.Join(d, "packs")
	entry := res.CreatedPacks[0]
	for _, p := range []string{entry.PackFile, entry.BlocksFile} {
		if err = os.Rename(filepath.Join(root, p), filepath.Join(root, filepath.Base(p))); err != nil {
			t.Fatal(err)
		}
	}
	dest := filepath.Join(root, "notes")
	if err = os.Remove(dest); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(dest, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Compact(d, cfg, "", false, nil); err == nil {
		t.Fatal("expected publish error")
	}
	if packs, err := DiscoverPacks(d); err != nil || len(packs) != 1 || packs[0].PackFile != filepath.Base(entry.PackFile) {
		t.Fatal("lost original", packs, err)
	}
}

func TestStreamLiveVersions(t *testing.T) {
	d := t.TempDir()
	cfg := model.DefaultConfig("test", "dev")
	for _, body := range []string{"original", "updated", "hot"} {
		if _, err := AppendHot(d, "dev", []model.Record{{RefID: "id", Content: body}}); err != nil {
			t.Fatal(err)
		}
		if body != "hot" {
			if _, err := Seal(d, cfg, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := 0; i < 2; i++ {
		var b strings.Builder
		if n, err := Export(d, "", nil, &b); err != nil || n != 1 || !strings.Contains(b.String(), "hot") {
			t.Fatal(n, err, b.String())
		}
		if got, err := Grep(d, "original|updated", "", false, nil, 1); err != nil || len(got) != 0 {
			t.Fatal(got, err)
		}
		if got, err := Grep(d, "hot", "", false, nil, 1); err != nil || len(got) != 1 {
			t.Fatal(got, err)
		}
		if _, err := Compact(d, cfg, "", false, nil); err != nil {
			t.Fatal(err)
		}
	}
}
