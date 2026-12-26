package vault

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lossless-block-memory/lbm/internal/model"
)

// LedgerFilePath returns the device- and month-sharded ledger JSONL path.
func LedgerFilePath(v *Vault, ts int64) string {
	t := time.Unix(ts, 0)
	if ts == 0 {
		t = time.Now()
	}
	dev := v.Config.DeviceID
	if dev == "" {
		dev = DefaultDeviceID()
	}
	return filepath.Join(v.RootDir, "ledger", fmt.Sprintf("%s-%s.jsonl", t.Format("2006-01"), dev))
}

func NewEventID(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%d_%s", prefix, time.Now().UnixNano()/1e6, hex.EncodeToString(b[:]))
}

// 0.5 clients interpret every decision as authoritative. Keep lifecycle
// records out of their *.jsonl scan, including mixed ledger imports.
const decisionSuffix = ".decisions"

func appendEvents(v *Vault, events []model.LedgerEvent) error {
	if len(events) == 0 {
		return nil
	}
	ts := events[0].TS
	if ts == 0 {
		ts = model.NowUnix()
	}
	path := LedgerFilePath(v, ts)
	var regular, decisions bytes.Buffer
	for _, ev := range events {
		if ev.TS == 0 {
			ev.TS = ts
		}
		if ev.ID == "" {
			ev.ID = NewEventID("ev")
		}
		line, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if len(line) >= 8<<20 {
			return fmt.Errorf("ledger event %s exceeds 8 MiB", ev.ID)
		}
		dst := &regular
		if ev.Kind == "decision" {
			dst = &decisions
		}
		dst.Write(line)
		dst.WriteByte('\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	for _, batch := range []struct {
		file string
		data *bytes.Buffer
	}{
		{path, &regular}, {strings.TrimSuffix(path, ".jsonl") + decisionSuffix, &decisions},
	} {
		if batch.data.Len() == 0 {
			continue
		}
		f, err := os.OpenFile(batch.file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			return err
		}
		_, err = f.Write(batch.data.Bytes())
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

func AppendLedgerEvent(v *Vault, ev model.LedgerEvent) (model.LedgerEvent, error) {
	if ev.TS == 0 {
		ev.TS = model.NowUnix()
	}
	if ev.ID == "" {
		ev.ID = NewEventID("ev")
	}
	if err := appendEvents(v, []model.LedgerEvent{ev}); err != nil {
		return model.LedgerEvent{}, err
	}
	return ev, nil
}

func AppendLedgerBatch(v *Vault, events []model.LedgerEvent) error {
	return appendEvents(v, events)
}

// LedgerFileEvent pairs an event with its source ledger file and line index.
type LedgerFileEvent struct {
	RelFile string
	ItemIdx int
	Event   model.LedgerEvent
}

// LoadAllLedgerEvents reads both legacy JSONL and lifecycle events sorted chronologically.
func LoadAllLedgerEvents(v *Vault) ([]LedgerFileEvent, error) {
	dir := filepath.Join(v.RootDir, "ledger")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var files []string
	for _, e := range entries {
		if !e.IsDir() && (strings.HasSuffix(e.Name(), ".jsonl") || strings.HasSuffix(e.Name(), decisionSuffix)) && !strings.HasPrefix(e.Name(), "tombstones-") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)

	var all []LedgerFileEvent
	for _, name := range files {
		full := filepath.Join(dir, name)
		rel := filepath.ToSlash(filepath.Join("ledger", name))
		f, err := os.Open(full)
		if err != nil {
			return nil, err
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
		lineIdx := 0
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			var ev model.LedgerEvent
			if err := json.Unmarshal(line, &ev); err != nil {
				f.Close()
				return nil, fmt.Errorf("parse %s line %d: %w", rel, lineIdx, err)
			}
			all = append(all, LedgerFileEvent{RelFile: rel, ItemIdx: lineIdx, Event: ev})
			lineIdx++
		}
		if err := scanner.Err(); err != nil {
			f.Close()
			return nil, err
		}
		f.Close()
	}

	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Event.TS != all[j].Event.TS {
			return all[i].Event.TS < all[j].Event.TS
		}
		if all[i].RelFile != all[j].RelFile {
			return all[i].RelFile < all[j].RelFile
		}
		return all[i].ItemIdx < all[j].ItemIdx
	})
	return all, nil
}

// TaskState holds the folded latest state of a task_id.
type TaskState struct {
	TaskID    string         `json:"task_id"`
	Title     string         `json:"title,omitempty"`
	Status    string         `json:"status"`
	DependsOn []string       `json:"depends_on,omitempty"`
	Agent     string         `json:"agent,omitempty"`
	RefIDs    []string       `json:"ref_ids,omitempty"`
	Summary   string         `json:"summary,omitempty"`
	Payload   map[string]any `json:"payload,omitempty"`
	Note      string         `json:"note,omitempty"`
	Order     int            `json:"-"`
	UpdatedAt int64          `json:"updated_at"`
}

// LedgerSummary aggregates task counts and active decisions.
type LedgerSummary struct {
	Tasks           map[string]*TaskState
	OrderedTasks    []*TaskState
	TotalTasks      int
	Pending         int
	Ready           int
	BlockedByDeps   int
	Doing           int
	Done            int
	Review          int
	ActiveDecisions []model.LedgerEvent
}

// FoldLedger computes current task states (respecting depends_on) and active decisions.
func FoldLedger(events []LedgerFileEvent) LedgerSummary {
	tasks := make(map[string]*TaskState)
	var ordered []*TaskState
	states := Decisions(events, model.NowUnix())
	var rawDecs []model.LedgerEvent

	for _, lfe := range events {
		ev := lfe.Event
		switch ev.Kind {
		case "task":
			if ev.TaskID == "" {
				continue
			}
			st, ok := tasks[ev.TaskID]
			if !ok {
				st = &TaskState{
					TaskID: ev.TaskID,
					Status: "pending",
					Order:  len(ordered),
				}
				tasks[ev.TaskID] = st
				ordered = append(ordered, st)
			}
			if ev.Title != "" {
				st.Title = ev.Title
			}
			if ev.Status != "" {
				st.Status = ev.Status
			}
			if len(ev.DependsOn) > 0 {
				st.DependsOn = ev.DependsOn
			}
			if ev.Agent != "" {
				st.Agent = ev.Agent
			}
			if len(ev.RefIDs) > 0 {
				st.RefIDs = ev.RefIDs
			}
			if ev.Summary != "" {
				st.Summary = ev.Summary
			}
			if len(ev.Payload) > 0 {
				st.Payload = ev.Payload
			}
			if ev.Note != "" {
				st.Note = ev.Note
			}
			st.UpdatedAt = ev.TS
		case "decision":

			rawDecs = append(rawDecs, ev)
		}
	}

	res := LedgerSummary{
		Tasks:        tasks,
		OrderedTasks: ordered,
		TotalTasks:   len(ordered),
	}

	for _, t := range ordered {
		switch t.Status {
		case "done":
			res.Done++
		case "doing":
			res.Doing++
		case "review":
			res.Review++
		case "blocked":
			res.BlockedByDeps++
		default: // pending
			res.Pending++
			if isTaskReady(t, tasks) {
				res.Ready++
			} else {
				res.BlockedByDeps++
			}
		}
	}

	for _, d := range rawDecs {
		if states[d.ID].State == "active" && states[d.ID].Category == "decision" {
			res.ActiveDecisions = append(res.ActiveDecisions, d)
		}
	}
	return res
}

func isTaskReady(t *TaskState, all map[string]*TaskState) bool {
	for _, depID := range t.DependsOn {
		dep, ok := all[depID]
		if !ok || dep.Status != "done" {
			return false
		}
	}
	return true
}

// NextReadyTasks returns up to limit pending tasks whose depends_on are all done.
func (s LedgerSummary) NextReadyTasks(limit int) []*TaskState {
	if limit <= 0 {
		limit = 10
	}
	var out []*TaskState
	for _, t := range s.OrderedTasks {
		if t.Status == "pending" && isTaskReady(t, s.Tasks) {
			out = append(out, t)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}
