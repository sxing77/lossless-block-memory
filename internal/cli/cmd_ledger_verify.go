package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/vault"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

// ---------- 9. ledger ----------

func cmdLedger(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: lbm ledger <add|import|next|done|decision|status> [flags]")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "add":
		fs := flag.NewFlagSet("ledger add", flag.ContinueOnError)
		var cf commonFlags
		var taskID, title, deps, refs, note, agent string
		bindCommonFlags(fs, &cf)
		fs.StringVar(&taskID, "id", "", "Task ID (required)")
		fs.StringVar(&title, "title", "", "Short task title")
		fs.StringVar(&deps, "depends", "", "Comma-separated dependency task IDs")
		fs.StringVar(&refs, "refs", "", "Comma-separated ref_ids")
		fs.StringVar(&note, "note", "", "Optional note")
		fs.StringVar(&agent, "agent", "", "Creator agent")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if taskID == "" {
			return fmt.Errorf("--id is required")
		}
		v, err := resolveFromCommon(cf)
		if err != nil {
			return err
		}
		ev, err := vault.AppendLedgerEvent(v, model.LedgerEvent{
			Kind:      "task",
			TaskID:    taskID,
			Title:     title,
			Status:    "pending",
			DependsOn: splitCSV(deps),
			RefIDs:    splitCSV(refs),
			Note:      note,
			Agent:     agent,
		})
		if err != nil {
			return err
		}
		_, _ = index.Rebuild(v)
		if cf.asJSON {
			return writeJSON(stdout, ev)
		}
		fmt.Fprintf(stdout, "Added task [%s] (%s)\n", taskID, title)
		return nil

	case "import":
		fs := flag.NewFlagSet("ledger import", flag.ContinueOnError)
		var cf commonFlags
		bindCommonFlags(fs, &cf)
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: lbm ledger import <tasks.jsonl|->")
		}
		v, err := resolveFromCommon(cf)
		if err != nil {
			return err
		}
		var r io.Reader
		if fs.Arg(0) == "-" {
			r = stdin
		} else {
			f, err := os.Open(fs.Arg(0))
			if err != nil {
				return err
			}
			defer f.Close()
			r = f
		}
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
		var batch []model.LedgerEvent
		now := model.NowUnix()
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			if !utf8.Valid(line) {
				return fmt.Errorf("invalid UTF-8 in ledger import")
			}
			var ev model.LedgerEvent
			if err := json.Unmarshal(line, &ev); err != nil {
				return err
			}
			if ev.Kind == "" {
				ev.Kind = "task"
			}
			if ev.Status == "" && ev.Kind == "task" {
				ev.Status = "pending"
			}
			if ev.TS == 0 {
				ev.TS = now
			}
			batch = append(batch, ev)
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		if err := vault.AppendLedgerBatch(v, batch); err != nil {
			return err
		}
		if _, err := index.Rebuild(v); err != nil {
			return fmt.Errorf("import saved but indexing failed: %w", err)
		}
		fmt.Fprintf(stdout, "Imported %d ledger event(s)\n", len(batch))
		return nil

	case "next":
		fs := flag.NewFlagSet("ledger next", flag.ContinueOnError)
		var cf commonFlags
		var limit int
		var withContent bool
		bindCommonFlags(fs, &cf)
		fs.IntVar(&limit, "limit", 10, "Number of ready tasks to return")
		fs.BoolVar(&withContent, "with-content", false, "Attach exact lossless content of linked ref_ids")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		v, err := resolveFromCommon(cf)
		if err != nil {
			return err
		}
		events, err := vault.LoadAllLedgerEvents(v)
		if err != nil {
			return err
		}
		sum := vault.FoldLedger(events)
		ready := sum.NextReadyTasks(limit)

		type taskWithContent struct {
			*vault.TaskState
			Recalled []index.RecalledItem `json:"recalled,omitempty"`
		}
		out := make([]taskWithContent, 0, len(ready))
		for _, t := range ready {
			twc := taskWithContent{TaskState: t}
			if withContent && len(t.RefIDs) > 0 {
				if recRes, err := index.Recall(v, t.RefIDs, 0, false); err == nil {
					for _, seg := range recRes.Segments {
						twc.Recalled = append(twc.Recalled, seg.Items...)
					}
				}
			}
			out = append(out, twc)
		}

		if cf.asJSON {
			return writeJSON(stdout, out)
		}
		if len(out) == 0 {
			fmt.Fprintf(stdout, "No ready tasks (done=%d/%d, blocked=%d).\n", sum.Done, sum.TotalTasks, sum.BlockedByDeps)
			return nil
		}
		fmt.Fprintf(stdout, "Next %d ready task(s) (progress: %d/%d done, %d ready, %d blocked):\n",
			len(out), sum.Done, sum.TotalTasks, sum.Ready, sum.BlockedByDeps)
		for _, t := range out {
			refStr := ""
			if len(t.RefIDs) > 0 {
				refStr = " refs=" + strings.Join(t.RefIDs, ",")
			}
			fmt.Fprintf(stdout, "- [%s] %s%s\n", t.TaskID, t.Title, refStr)
			for _, rec := range t.Recalled {
				fmt.Fprintf(stdout, "    --- %s (%s) ---\n    %s\n", rec.RefID, rec.SourcePath, strings.ReplaceAll(rec.Content, "\n", "\n    "))
			}
		}
		return nil

	case "done":
		fs := flag.NewFlagSet("ledger done", flag.ContinueOnError)
		var cf commonFlags
		var agent, status, note, payloadJSON, summary string
		bindCommonFlags(fs, &cf)
		fs.StringVar(&agent, "agent", "", "Agent/user name (e.g. codex, opencode, antigravity)")
		fs.StringVar(&status, "status", "done", "Target status: done | review | blocked | doing")
		fs.StringVar(&note, "note", "", "Completion note")
		fs.StringVar(&summary, "summary", "", "Short summary")
		fs.StringVar(&payloadJSON, "payload", "", "Optional JSON object payload")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: lbm ledger done <task_id> [--agent ...] [--payload '{...}'] [--note '...']")
		}
		taskID := fs.Arg(0)
		var payload map[string]any
		if payloadJSON != "" {
			if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
				return fmt.Errorf("invalid --payload JSON: %w", err)
			}
		}
		v, err := resolveFromCommon(cf)
		if err != nil {
			return err
		}
		ev, err := vault.AppendLedgerEvent(v, model.LedgerEvent{
			Kind:    "task",
			TaskID:  taskID,
			Status:  status,
			Agent:   agent,
			Note:    note,
			Summary: summary,
			Payload: payload,
		})
		if err != nil {
			return err
		}
		_, _ = index.Rebuild(v)
		if cf.asJSON {
			return writeJSON(stdout, ev)
		}
		fmt.Fprintf(stdout, "Updated task [%s] -> %s (by %s, event=%s)\n", taskID, status, agent, ev.ID)
		return nil

	case "decision":
		fs := flag.NewFlagSet("ledger decision", flag.ContinueOnError)
		var cf commonFlags
		var agent, supersedes, note, expires, refs string
		var d model.LedgerEvent
		fs.StringVar(&d.Project, "project", "", "Exact project label")
		fs.StringVar(&d.Source, "source", "unknown", "user | ai | summary | unknown")
		fs.StringVar(&d.Category, "category", "decision", "decision | preference | status")
		fs.StringVar(&d.Topic, "topic", "", "Exclusive decision key within project/category")
		fs.BoolVar(&d.Confirmed, "confirmed", false, "Explicitly attested user confirmation")
		fs.StringVar(&d.Revoke, "revoke", "", "Revoke an event by ID")
		fs.StringVar(&d.Conflicts, "conflicts", "", "Explicit opposing event ID")
		fs.StringVar(&expires, "expires", "", "RFC3339 expiration")
		fs.StringVar(&refs, "refs", "", "Comma-separated evidence refs")
		bindCommonFlags(fs, &cf)
		fs.StringVar(&agent, "agent", "", "Agent/user name")
		fs.StringVar(&supersedes, "supersedes", "", "Older decision event ID being superseded")
		fs.StringVar(&note, "note", "", "Additional detail")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if err := checkProjectFlag(fs); err != nil {
			return err
		}
		sumText := strings.Join(fs.Args(), " ")
		if strings.TrimSpace(sumText) == "" {
			return fmt.Errorf("usage: lbm ledger decision \"<summary>\"")
		}
		v, err := resolveFromCommon(cf)
		if err != nil {
			return err
		}
		d.Kind = "decision"
		d.Agent, d.Summary, d.Note, d.Supersedes = agent, sumText, note, supersedes
		d.RefIDs = splitCSV(refs)
		if expires != "" {
			t, err := time.Parse(time.RFC3339, expires)
			if err != nil || t.Unix() <= 0 {
				return fmt.Errorf("invalid RFC3339 expiry")
			}
			d.ExpiresAt = t.Unix()
		}
		var ev model.LedgerEvent
		err = vault.WithLock(v.RootDir, 15*time.Second, func() error {
			rows, err := vault.LoadAllLedgerEvents(v)
			if err != nil {
				return err
			}
			states := vault.Decisions(rows, model.NowUnix())
			if d.Supersedes != "" && d.Topic == "" {
				d.Topic = states[d.Supersedes].Topic
			}
			if err = vault.ValidateDecision(d, states); err != nil {
				return err
			}
			ev, err = vault.AppendLedgerEvent(v, d)
			return err
		})
		if err != nil {
			return err
		}
		if _, err = index.Rebuild(v); err != nil {
			return fmt.Errorf("saved %s but indexing failed: %w", ev.ID, err)
		}
		if cf.asJSON {
			return writeJSON(stdout, ev)
		}
		fmt.Fprintf(stdout, "Recorded decision [%s]: %s\n", ev.ID, ev.Summary)
		return nil

	case "status":
		fs := flag.NewFlagSet("ledger status", flag.ContinueOnError)
		var cf commonFlags
		bindCommonFlags(fs, &cf)
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		v, err := resolveFromCommon(cf)
		if err != nil {
			return err
		}
		events, err := vault.LoadAllLedgerEvents(v)
		if err != nil {
			return err
		}
		sum := vault.FoldLedger(events)
		if cf.asJSON {
			return writeJSON(stdout, sum)
		}
		fmt.Fprintf(stdout, "Ledger: total=%d | done=%d | ready=%d | pending=%d | blocked=%d | review=%d | decisions=%d\n",
			sum.TotalTasks, sum.Done, sum.Ready, sum.Pending, sum.BlockedByDeps, sum.Review, len(sum.ActiveDecisions))
		return nil

	default:
		return fmt.Errorf("unknown ledger subcommand %q", sub)
	}
}

// ---------- 11. verify ----------

func cmdVerify(args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	if err := parseFlagsFlexible(fs, args); err != nil {
		return 2, err
	}
	if fs.NArg() == 0 {
		return 2, fmt.Errorf("usage: lbm verify <report.md>")
	}
	v, err := resolveFromCommon(cf)
	if err != nil {
		return 1, err
	}
	rep, err := index.VerifyDocument(v, fs.Arg(0))
	if err != nil {
		return 1, err
	}
	if cf.asJSON {
		if err := writeJSON(stdout, rep); err != nil {
			return 1, err
		}
		if !rep.Passed {
			return 1, nil
		}
		return 0, nil
	}

	statusStr := "PASS"
	if !rep.Passed {
		statusStr = "FAIL"
	}
	fmt.Fprintf(stdout, "=== LBM VERIFY [%s]: %s ===\n", statusStr, rep.TargetFile)
	fmt.Fprintf(stdout, "Total cited refs: %d | valid: %d | invalid: %d | file_issues: %d | ocr_spot_check: %d\n",
		rep.TotalRefs, rep.ValidRefs, rep.InvalidRefs, rep.FileIssues, rep.OCRReviewCount)
	for _, it := range rep.Items {
		if !it.Exists {
			fmt.Fprintf(stdout, "  [INVALID] %s — NOT FOUND in vault (possible hallucination)\n", it.RefID)
			continue
		}
		flags := ""
		if it.FileMissing {
			flags += " [FILE_MISSING]"
		}
		if it.HashMismatch {
			flags += " [HASH_MISMATCH]"
		}
		if it.NeedsReview != "" {
			flags += " [" + it.NeedsReview + "]"
		}
		loc := it.SourcePath
		if it.Locator != "" {
			loc += "#" + it.Locator
		}
		fmt.Fprintf(stdout, "  [OK] %s (%s | %s)%s\n", it.RefID, it.Kind, loc, flags)
	}
	if !rep.Passed {
		return 1, nil
	}
	return 0, nil
}
