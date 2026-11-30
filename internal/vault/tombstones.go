package vault

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lossless-block-memory/lbm/internal/model"
)

// TombstoneEvent represents a reversible logical delete/restore in ledger/tombstones-<dev>.jsonl.
type TombstoneEvent struct {
	ID        string `json:"id"`
	TS        int64  `json:"ts"`
	Op        string `json:"op"`                  // forget | restore | forget_ns | restore_ns
	RefID     string `json:"ref_id,omitempty"`    // for forget | restore
	Namespace string `json:"namespace,omitempty"` // for forget_ns | restore_ns
	BeforeTS  int64  `json:"before_ts,omitempty"` // for forget_ns: tombstones records with TS <= BeforeTS
	Reason    string `json:"reason,omitempty"`
}

// TombstoneState is the folded active tombstone view for a vault.
type TombstoneState struct {
	DeletedRefs     map[string]bool
	RestoredRefs    map[string]int64 // tracks explicit restore ts overriding older forget_ns
	DeletedNSBefore map[string]int64
}

// IsDeleted checks whether a record (refID, namespace, ts) is logically deleted.
func (s TombstoneState) IsDeleted(refID, ns string, recTS int64) bool {
	if s.DeletedRefs[refID] {
		return true
	}
	if cutoff, ok := s.DeletedNSBefore[ns]; ok && cutoff > 0 {
		if recTS <= cutoff {
			if restoredAt, ok2 := s.RestoredRefs[refID]; ok2 && restoredAt >= cutoff {
				return false
			}
			return true
		}
	}
	return false
}

func tombstoneFilePath(v *Vault) string {
	dev := v.Config.DeviceID
	if dev == "" {
		dev = DefaultDeviceID()
	}
	return filepath.Join(v.RootDir, "ledger", fmt.Sprintf("tombstones-%s.jsonl", dev))
}

// AppendTombstones appends one or more tombstone events to the device-sharded tombstones file.
func AppendTombstones(v *Vault, events []TombstoneEvent) error {
	if len(events) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(v.RootDir, "ledger"), 0o755); err != nil {
		return err
	}
	path := tombstoneFilePath(v)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	w := bufio.NewWriter(f)
	now := model.NowUnix()
	for _, ev := range events {
		if ev.TS == 0 {
			ev.TS = now
		}
		if ev.ID == "" {
			ev.ID = NewEventID("tb")
		}
		line, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if _, err := w.Write(line); err != nil {
			return err
		}
		if err := w.WriteByte('\n'); err != nil {
			return err
		}
	}
	return w.Flush()
}

// LoadTombstones reads and folds all ledger/tombstones-*.jsonl files chronologically.
func LoadTombstones(v *Vault) (TombstoneState, error) {
	st := TombstoneState{
		DeletedRefs:     make(map[string]bool),
		RestoredRefs:    make(map[string]int64),
		DeletedNSBefore: make(map[string]int64),
	}
	dir := filepath.Join(v.RootDir, "ledger")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return st, nil
	}
	if err != nil {
		return st, err
	}

	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "tombstones-") && strings.HasSuffix(e.Name(), ".jsonl") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)

	type fileEv struct {
		file string
		line int
		ev   TombstoneEvent
	}
	var all []fileEv
	for _, name := range files {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return st, err
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
		lineNo := 0
		for scanner.Scan() {
			raw := bytes.TrimSpace(scanner.Bytes())
			if len(raw) == 0 {
				continue
			}
			var ev TombstoneEvent
			if err := json.Unmarshal(raw, &ev); err == nil {
				all = append(all, fileEv{file: name, line: lineNo, ev: ev})
			}
			lineNo++
		}
		f.Close()
	}

	sort.SliceStable(all, func(i, j int) bool {
		if all[i].ev.TS != all[j].ev.TS {
			return all[i].ev.TS < all[j].ev.TS
		}
		if all[i].file != all[j].file {
			return all[i].file < all[j].file
		}
		return all[i].line < all[j].line
	})

	for _, item := range all {
		ev := item.ev
		switch ev.Op {
		case "forget":
			if ev.RefID != "" {
				st.DeletedRefs[ev.RefID] = true
			}
		case "restore":
			if ev.RefID != "" {
				delete(st.DeletedRefs, ev.RefID)
				st.RestoredRefs[ev.RefID] = ev.TS
			}
		case "forget_ns":
			if ev.Namespace != "" {
				cutoff := ev.BeforeTS
				if cutoff == 0 {
					cutoff = ev.TS
				}
				if cutoff > st.DeletedNSBefore[ev.Namespace] {
					st.DeletedNSBefore[ev.Namespace] = cutoff
				}
			}
		case "restore_ns":
			if ev.Namespace != "" {
				delete(st.DeletedNSBefore, ev.Namespace)
			}
		}
	}
	return st, nil
}

// ClearTombstoneFiles archives tombstones-*.jsonl into .cache/trash after a full physical compact.
func ClearTombstoneFiles(v *Vault, targetNS string) error {
	if targetNS != "" {
		// Only clear all tombstone files during a full-vault compact; for single-ns compact keep ref tombstones safe
		return nil
	}
	dir := filepath.Join(v.RootDir, "ledger")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	trashDir := filepath.Join(v.RootDir, ".cache", "trash", "compact-"+time.Now().Format("20060102-150405"))
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "tombstones-") && strings.HasSuffix(e.Name(), ".jsonl") {
			_ = os.MkdirAll(trashDir, 0o755)
			_ = os.Rename(filepath.Join(dir, e.Name()), filepath.Join(trashDir, e.Name()))
		}
	}
	return nil
}
