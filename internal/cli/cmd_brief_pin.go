package cli

import (
	"flag"
	"fmt"
	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/vault"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---------- 1. init ----------

func cmdInit(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	var name string
	var dir string
	var isGlobal bool
	var noInherit bool
	var noTemplates bool
	var withHooks bool
	fs.StringVar(&name, "name", "", "Vault name")
	fs.StringVar(&dir, "dir", "", "Target project directory (default: current directory)")
	fs.BoolVar(&isGlobal, "global", false, "Initialize Global Brain (~/.lbm/global or $LBM_GLOBAL_DIR)")
	fs.BoolVar(&noInherit, "no-inherit", false, "Set inherit_global: false in lbm.yaml")
	fs.BoolVar(&noTemplates, "no-templates", false, "Skip generating SKILL.md and AGENTS.md")
	fs.BoolVar(&withHooks, "with-hooks", false, "Also install portable project-level hooks for Antigravity, Codex, Claude Code, and OpenCode")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	var rootDir, scope string
	if isGlobal {
		if dir != "" {
			absDir, err := filepath.Abs(dir)
			if err != nil {
				return err
			}
			rootDir = absDir
		} else {
			gdir, err := vault.DefaultGlobalDir()
			if err != nil {
				return err
			}
			rootDir = gdir
		}
		scope = "global"
		if name == "" {
			if dir != "" {
				name = filepath.Base(rootDir)
			} else {
				name = "global-brain"
			}
		}
	} else {
		if dir == "" {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			dir = cwd
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		rootDir = filepath.Join(absDir, vault.ProjectDirName)
		scope = "project"
		if name == "" {
			name = filepath.Base(absDir)
		}
	}

	v, err := vault.Init(rootDir, name, scope, !noInherit)
	if err != nil {
		return err
	}
	if !noTemplates {
		if err := vault.WriteTemplates(v); err != nil {
			return err
		}
	}
	if _, err := index.Rebuild(v); err != nil {
		return err
	}
	if isGlobal && dir != "" {
		if _, err := vault.SetGlobalDir(v.RootDir); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Initialized standalone global memory vault %q at %s (set as active global_dir)\n", v.Config.Name, v.RootDir)
	} else {
		fmt.Fprintf(stdout, "Initialized %s vault %q at %s\n", scope, v.Config.Name, v.RootDir)
	}
	if withHooks && scope == "project" {
		hookArgs := []string{"all", "--dir", v.WorkDir, "--portable"}
		if noInherit {
			hookArgs = append(hookArgs, "--project-only")
		}
		if err := cmdInstallHooks(hookArgs, stdout); err != nil {
			return err
		}
	}
	return nil
}

// ---------- 2. brief ----------

type briefOutput struct {
	Legacy         []vault.DecisionView `json:"legacy_decisions,omitempty"`
	ProjectVault   string               `json:"project_vault,omitempty"`
	GlobalIncluded bool                 `json:"global_included"`
	AlwaysPins     []model.Pin          `json:"always_pins"`
	LookupPins     []lookupPinSummary   `json:"lookup_pins,omitempty"`
	PinTokensEst   int                  `json:"pin_tokens_est"`
	PinBudget      int                  `json:"pin_budget"`
	BudgetExceeded bool                 `json:"budget_exceeded"`
	TaskStats      *taskStatsBrief      `json:"task_stats,omitempty"`
	Decisions      []model.LedgerEvent  `json:"decisions,omitempty"`
	NotesTOC       []index.NoteTOCEntry `json:"notes_toc,omitempty"`
	ProjectMap     index.MemoryMapInfo  `json:"project_map"`
	GlobalMap      *index.MemoryMapInfo `json:"global_map,omitempty"`
}

type lookupPinSummary struct {
	ID      string `json:"id"`
	Vault   string `json:"vault"`
	Entries int    `json:"entries"`
	RelPath string `json:"rel_path"`
}

type taskStatsBrief struct {
	Total   int `json:"total"`
	Done    int `json:"done"`
	Ready   int `json:"ready"`
	Pending int `json:"pending"`
	Blocked int `json:"blocked"`
	Review  int `json:"review"`
}

func cmdBrief(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("brief", flag.ContinueOnError)
	var cf commonFlags
	var projectOnly bool
	project := fs.String("project", "", "Exact project label in the selected vault")
	bindCommonFlags(fs, &cf)
	fs.BoolVar(&projectOnly, "project-only", false, "Exclude Global Brain pins and stats (team isolation)")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}

	if err := checkProjectFlag(fs); err != nil {
		return err
	}
	if *project != "" {
		return projectBrief(v, *project, cf.asJSON, stdout)
	}
	var allPins []model.Pin
	var globalVault *vault.Vault
	includeGlobal := v.Scope == "project" && !projectOnly && v.Config.InheritGlobal
	if includeGlobal {
		gv, gerr := vault.OpenGlobal()
		if gerr == nil && gv != nil {
			globalVault = gv
			if gpins, err := vault.LoadPins(gv); err == nil {
				allPins = append(allPins, gpins...)
			}
		} else {
			includeGlobal = false
		}
	}

	ppins, err := vault.LoadPins(v)
	if err != nil {
		return err
	}
	allPins = append(allPins, ppins...)

	alwaysPins, lookupPins := vault.ActivePins(allPins)

	totalPinTokens := 0
	for _, p := range alwaysPins {
		totalPinTokens += vault.EstimateTokens(p.Body)
	}

	var lookupSummaries []lookupPinSummary
	for _, lp := range lookupPins {
		cnt := 0
		for _, line := range strings.Split(lp.Body, "\n") {
			t := strings.TrimSpace(line)
			if t != "" && !strings.HasPrefix(t, "#") {
				cnt++
			}
		}
		lookupSummaries = append(lookupSummaries, lookupPinSummary{
			ID:      lp.Meta.ID,
			Vault:   lp.Vault,
			Entries: cnt,
			RelPath: lp.RelPath,
		})
	}

	events, err := vault.LoadAllLedgerEvents(v)
	if err != nil {
		return err
	}
	lSummary := vault.FoldLedger(events)
	states := vault.Decisions(events, model.NowUnix())
	var legacy []vault.DecisionView
	for _, row := range events {
		if d := states[row.Event.ID]; d.State == "legacy" {
			legacy = append(legacy, d)
		}
	}

	projMap, err := index.BuildMemoryMap(v)
	if err != nil {
		return err
	}

	out := briefOutput{
		ProjectVault:   v.Config.Name,
		GlobalIncluded: includeGlobal,
		AlwaysPins:     alwaysPins,
		LookupPins:     lookupSummaries,
		PinTokensEst:   totalPinTokens,
		PinBudget:      v.Config.PinTokenBudget,
		BudgetExceeded: totalPinTokens > v.Config.PinTokenBudget,
		Decisions:      lSummary.ActiveDecisions,
		Legacy:         legacy,
		ProjectMap:     projMap,
	}
	if lSummary.TotalTasks > 0 {
		out.TaskStats = &taskStatsBrief{
			Total:   lSummary.TotalTasks,
			Done:    lSummary.Done,
			Ready:   lSummary.Ready,
			Pending: lSummary.Pending,
			Blocked: lSummary.BlockedByDeps,
			Review:  lSummary.Review,
		}
	}
	if globalVault != nil {
		if gmap, err := index.BuildMemoryMap(globalVault); err == nil {
			out.GlobalMap = &gmap
		}
	}

	// Resident ultra-thin Notes TOC (MFlashKV thin-index analogue: ~200 tokens so agents know
	// curated notes exist and can `lbm recall <ref_id>` directly without blind guessing).
	seenTOC := make(map[string]bool)
	appendTOC := func(entries []index.NoteTOCEntry) {
		for _, e := range entries {
			if seenTOC[e.RefID] || len(out.NotesTOC) >= 10 {
				continue
			}
			seenTOC[e.RefID] = true
			out.NotesTOC = append(out.NotesTOC, e)
		}
	}
	appendTOC(index.ListNotesTOC(v, v.Scope, 10))
	if globalVault != nil && len(out.NotesTOC) < 10 {
		appendTOC(index.ListNotesTOC(globalVault, "global", 10-len(out.NotesTOC)))
	}

	if cf.asJSON {
		return writeJSON(stdout, out)
	}

	// Render compact LLM-friendly brief
	modeLabel := "project+global"
	if !includeGlobal {
		if v.Scope == "global" {
			modeLabel = "global"
		} else {
			modeLabel = "project-only"
		}
	}
	fmt.Fprintf(stdout, "=== LBM BRIEF: %s (%s) ===\n", v.Config.Name, modeLabel)

	if len(alwaysPins) > 0 {
		fmt.Fprintf(stdout, "\n## Pinned Specs (~%d/%d tokens)\n", out.PinTokensEst, out.PinBudget)
		if out.BudgetExceeded {
			fmt.Fprintf(stdout, "[WARN] Always-pin budget exceeded (~%d > %d tokens). Consider marking large glossaries as `inject: lookup`.\n", out.PinTokensEst, out.PinBudget)
		}
		for _, p := range alwaysPins {
			supNote := ""
			if len(p.Meta.Supersedes) > 0 {
				supNote = fmt.Sprintf(" [supersedes: %s]", strings.Join(p.Meta.Supersedes, ","))
			}
			fmt.Fprintf(stdout, "\n### [%s:%s] %s%s\n%s\n", p.Vault, p.Meta.ID, p.RelPath, supNote, p.Body)
		}
	} else {
		fmt.Fprintln(stdout, "\n## Pinned Specs\n(none)")
	}

	if len(lookupSummaries) > 0 {
		fmt.Fprintln(stdout, "\n## Lookup Tables (on-demand via `lbm search --type pin` or auto-attached on `lbm recall`)")
		for _, ls := range lookupSummaries {
			fmt.Fprintf(stdout, "- [%s:%s] %s (%d entries)\n", ls.Vault, ls.ID, ls.RelPath, ls.Entries)
		}
	}

	if out.TaskStats != nil {
		pct := float64(out.TaskStats.Done) * 100.0 / float64(out.TaskStats.Total)
		fmt.Fprintf(stdout, "\n## Task Ledger\n- Progress: %d/%d done (%.1f%%) | ready=%d | pending=%d | blocked=%d | review=%d\n",
			out.TaskStats.Done, out.TaskStats.Total, pct, out.TaskStats.Ready, out.TaskStats.Pending, out.TaskStats.Blocked, out.TaskStats.Review)
	}

	if len(out.Legacy) > 0 {
		fmt.Fprintln(stdout, "\n## Legacy decisions (confirmation unknown)")
		for _, d := range out.Legacy[max(0, len(out.Legacy)-10):] {
			fmt.Fprintf(stdout, "- [%s] %s\n", d.ID, d.Summary)
		}
	}
	if len(out.Decisions) > 0 {
		fmt.Fprintln(stdout, "\n## Active Decisions")
		start := 0
		if len(out.Decisions) > 10 {
			start = len(out.Decisions) - 10
		}
		for _, d := range out.Decisions[start:] {
			fmt.Fprintf(stdout, "- [%s] (%s) %s\n", d.ID, d.Agent, d.Summary)
		}
	}

	if len(out.NotesTOC) > 0 {
		fmt.Fprintln(stdout, "\n## Active Notes TOC (direct `lbm recall <ref_id>`)")
		for _, e := range out.NotesTOC {
			d := "undated"
			if e.TS > 0 {
				d = time.Unix(e.TS, 0).Format("2006-01-02")
			}
			badge := ""
			if e.RecallCount >= 2 {
				badge = fmt.Sprintf(" [★%dx]", e.RecallCount)
			}
			fmt.Fprintf(stdout, "- [%s:%s | %s] %s%s\n", e.Vault, e.RefID, d, e.Title, badge)
		}
	}

	fmt.Fprintln(stdout, "\n## Memory Map")
	printMemoryMapLine(stdout, strings.ToUpper(v.Scope), projMap)
	if out.GlobalMap != nil {
		printMemoryMapLine(stdout, "GLOBAL", *out.GlobalMap)
	}
	return nil
}

func printMemoryMapLine(w io.Writer, label string, m index.MemoryMapInfo) {
	if m.TotalChunks == 0 {
		fmt.Fprintf(w, "- [%s] empty (0 items)\n", label)
		return
	}
	var typeParts []string
	typeKeys := make([]string, 0, len(m.ByType))
	for k := range m.ByType {
		typeKeys = append(typeKeys, k)
	}
	sort.Strings(typeKeys)
	for _, k := range typeKeys {
		typeParts = append(typeParts, fmt.Sprintf("%s:%d", k, m.ByType[k]))
	}
	span := ""
	if m.MinTS > 0 && m.MaxTS > 0 {
		span = fmt.Sprintf(" | span: %s~%s", time.Unix(m.MinTS, 0).Format("2006-01-02"), time.Unix(m.MaxTS, 0).Format("2006-01-02"))
	}
	fmt.Fprintf(w, "- [%s] total=%d (%s)%s\n", label, m.TotalChunks, strings.Join(typeParts, ", "), span)
	if len(m.TopSpeakers) > 0 {
		fmt.Fprintf(w, "  speakers: %s\n", strings.Join(m.TopSpeakers, ", "))
	}
	if len(m.TopSessions) > 0 {
		fmt.Fprintf(w, "  sessions: %s\n", strings.Join(m.TopSessions, ", "))
	}
	if m.Unreadable > 0 {
		fmt.Fprintf(w, "  [ALERT] unreadable=%d files/items pending manual review (`lbm search --status unreadable`)\n", m.Unreadable)
	}
}

// ---------- 3. pin ----------

func cmdPin(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: lbm pin <add|list|supersede> [flags]")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "add":
		fs := flag.NewFlagSet("pin add", flag.ContinueOnError)
		var cf commonFlags
		var fileName, id, inject, author, supersedes, tags string
		var priority int
		var appendMode, allowSecret, redact bool
		bindCommonFlags(fs, &cf)
		fs.StringVar(&fileName, "file", "00-rules.md", "Pin markdown file name inside pins/")
		fs.StringVar(&id, "id", "", "Pin ID")
		fs.IntVar(&priority, "priority", 50, "Priority (lower renders first)")
		fs.StringVar(&inject, "inject", "always", "Injection mode: always | lookup")
		fs.StringVar(&author, "author", "", "Author or agent name")
		fs.StringVar(&supersedes, "supersedes", "", "Comma-separated old pin IDs superseded by this pin")
		fs.StringVar(&tags, "tag", "", "Comma-separated tags")
		fs.BoolVar(&appendMode, "append", false, "Append to existing pin file body")
		fs.BoolVar(&allowSecret, "allow-secret", false, "Allow writing text that triggers secret guard")
		fs.BoolVar(&redact, "redact", false, "Automatically redact secrets before writing")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}

		body := strings.Join(fs.Args(), " ")
		if strings.TrimSpace(body) == "" {
			raw, err := io.ReadAll(stdin)
			if err != nil {
				return err
			}
			body = string(raw)
		}
		if strings.TrimSpace(body) == "" {
			return fmt.Errorf("pin content is empty")
		}
		body, err := checkSecretGuard(body, allowSecret, redact)
		if err != nil {
			return err
		}

		v, err := resolveFromCommon(cf)
		if err != nil {
			return err
		}
		meta := model.PinFrontmatter{
			ID:         id,
			Priority:   priority,
			Scope:      v.Scope,
			Inject:     inject,
			Status:     "active",
			Supersedes: splitCSV(supersedes),
			Author:     author,
			Tags:       splitCSV(tags),
		}
		p, err := vault.WritePin(v, fileName, meta, body, appendMode)
		if err != nil {
			return err
		}
		if _, err := index.Rebuild(v); err != nil {
			return err
		}
		if cf.asJSON {
			return writeJSON(stdout, p)
		}
		fmt.Fprintf(stdout, "Saved pin [%s] (%s, inject=%s) -> %s\n", p.Meta.ID, p.Meta.Status, p.Meta.Inject, p.RelPath)
		return nil

	case "list":
		fs := flag.NewFlagSet("pin list", flag.ContinueOnError)
		var cf commonFlags
		bindCommonFlags(fs, &cf)
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		v, err := resolveFromCommon(cf)
		if err != nil {
			return err
		}
		pins, err := vault.LoadPins(v)
		if err != nil {
			return err
		}
		if cf.asJSON {
			return writeJSON(stdout, pins)
		}
		for _, p := range pins {
			fmt.Fprintf(stdout, "- [%s] %s (priority=%d, inject=%s, status=%s, ~%d tok)\n",
				p.Meta.ID, p.RelPath, p.Meta.Priority, p.Meta.Inject, p.Meta.Status, vault.EstimateTokens(p.Body))
		}
		return nil

	case "supersede":
		fs := flag.NewFlagSet("pin supersede", flag.ContinueOnError)
		var cf commonFlags
		var byID string
		bindCommonFlags(fs, &cf)
		fs.StringVar(&byID, "by", "", "New pin ID superseding the old one (optional)")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: lbm pin supersede <old_pin_id> [--by <new_id>]")
		}
		oldID := fs.Arg(0)
		v, err := resolveFromCommon(cf)
		if err != nil {
			return err
		}
		pins, err := vault.LoadPins(v)
		if err != nil {
			return err
		}
		found := false
		for _, p := range pins {
			if p.Meta.ID == oldID {
				p.Meta.Status = "superseded"
				if _, err := vault.WritePin(v, filepath.Base(p.FilePath), p.Meta, p.Body, false); err != nil {
					return err
				}
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("pin %q not found", oldID)
		}
		_, _ = index.Rebuild(v)
		fmt.Fprintf(stdout, "Marked pin [%s] as superseded (by=%s)\n", oldID, byID)
		return nil

	default:
		return fmt.Errorf("unknown pin subcommand %q (expected add|list|supersede)", sub)
	}
}
