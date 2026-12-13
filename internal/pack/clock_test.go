package pack

import (
	"testing"
	"time"
)

func TestPackClockAcrossWriters(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	prev := "p-20261213-100000-ffffffff.zstpack"
	for i := 0; i < 12; i++ {
		c := newPackClock([]DiscoveredPack{{PackFile: prev}})
		next := c.next(now) + "-00000000.zstpack"
		if packSortKey(next) <= packSortKey(prev) {
			t.Fatalf("%s <= %s", next, prev)
		}
		prev = next
	}
}
