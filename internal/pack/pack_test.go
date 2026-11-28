package pack

import (
	"fmt"
	"testing"

	"github.com/lossless-block-memory/lbm/internal/model"
)

func TestSealAndLosslessRandomAccess(t *testing.T) {
	dir := t.TempDir()
	cfg := model.DefaultConfig("test", "dev1")
	cfg.BlockMaxItems = 16
	cfg.BlockMaxBytes = 4096

	var orig []model.Record
	for i := 0; i < 100; i++ {
		rec := model.Record{
			RefID:      fmt.Sprintf("c_test_%04d", i),
			TS:         1700000000 + int64(i),
			SourceType: "doc",
			SessionID:  "s1",
			Seq:        i,
			Content:    fmt.Sprintf("Record %04d: 无损压缩测试内容 — 精确还原检查 %d 特殊字符 <>&\"'\\n换行测试", i, i*i),
		}
		orig = append(orig, rec)
	}

	if _, err := AppendHot(dir, "dev1", orig); err != nil {
		t.Fatal(err)
	}
	res, err := Seal(dir, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.CreatedPacks) != 1 || res.TotalItems != 100 {
		t.Fatalf("unexpected seal result: %+v", res)
	}
	if res.PackBytes >= res.RawBytes {
		t.Fatalf("expected compression: raw=%d pack=%d", res.RawBytes, res.PackBytes)
	}

	reader, err := NewLocalReader(dir, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	// Verify 100% byte-level round-trip fidelity on every single item (including block boundaries 0, 15, 16, 99)
	seen := 0
	err = reader.IterPack(res.CreatedPacks[0].PackFile, func(blockIdx, itemIdx int, rec model.Record) error {
		want := orig[seen]
		if rec.RefID != want.RefID || rec.Content != want.Content {
			return fmt.Errorf("mismatch at %d: got (%s, %q), want (%s, %q)", seen, rec.RefID, rec.Content, want.RefID, want.Content)
		}
		// Random-access ReadItem (exercises LRU cache too)
		got, err := reader.ReadItem(res.CreatedPacks[0].PackFile, blockIdx, itemIdx)
		if err != nil {
			return err
		}
		if got.Content != want.Content {
			return fmt.Errorf("ReadItem mismatch at %d", seen)
		}
		seen++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen != 100 {
		t.Fatalf("expected 100 items, saw %d", seen)
	}
}
