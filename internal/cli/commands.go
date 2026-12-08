package cli

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lossless-block-memory/lbm/internal/guard"
	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/pack"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

const Version = "0.4.0"

// Run dispatches CLI arguments and returns a process exit code.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stdout)
		return 0
	}
	cmd := args[0]
	rest := args[1:]

	var err error
	var exitCode int

	switch cmd {
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	case "version", "-v", "--version":
		fmt.Fprintf(stdout, "lbm %s\n", Version)
		return 0
	case "init":
		err = cmdInit(rest, stdout)
	case "brief":
		err = cmdBrief(rest, stdout)
	case "pin":
		err = cmdPin(rest, stdin, stdout)
	case "ingest":
		err = cmdIngest(rest, stdin, stdout)
	case "stash":
		err = cmdStash(rest, stdin, stdout)
	case "tree":
		err = cmdTree(rest, stdout)
	case "search":
		err = cmdSearch(rest, stdout)
	case "recall":
		err = cmdRecall(rest, stdout)
	case "ledger":
		err = cmdLedger(rest, stdin, stdout)
	case "sync":
		err = cmdSync(rest, stdout)
	case "verify":
		exitCode, err = cmdVerify(rest, stdout)
	case "wrap":
		exitCode, err = cmdWrap(rest, stdout, stderr)
	case "hook":
		err = cmdHook(rest, stdin, stdout)
	case "install-hooks":
		err = cmdInstallHooks(rest, stdout)
	case "config":
		err = cmdConfig(rest, stdout)
	case "forget":
		err = cmdForget(rest, stdout)
	case "restore":
		err = cmdRestore(rest, stdout)
	case "move":
		err = cmdMove(rest, stdout)
	case "compact":
		err = cmdCompact(rest, stdout)
	case "doctor":
		exitCode, err = cmdDoctor(rest, stdout)
	case "export":
		err = cmdExport(rest, stdout)
	case "grep":
		err = cmdGrep(rest, stdout)
	case "alias":
		err = cmdAlias(rest, stdout)
	case "digest":
		err = cmdDigest(rest, stdout)
	case "_bg-seal":
		err = cmdBgSeal(rest, stdout)
	default:
		fmt.Fprintf(stderr, "unknown command %q (run `lbm help`)\n", cmd)
		return 2
	}

	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		if exitCode != 0 {
			return exitCode
		}
		return 1
	}
	return exitCode
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `lbm - Lossless Block Memory (portable, zero-dependency agent memory)

Usage:
  lbm <command> [flags] [args]

Commands:
  init      Initialize a project (.lbm/) or global (~/.lbm/global/) vault
  brief     Output pinned specs, task progress, and Memory Map (call at session start)
  pin       Manage pinned specs/rules (add | list | supersede)
  ingest    Import text, notes, JSONL batches, directories, or assets (--link-only / copy)
  stash     Offload large stdin command output to lossless storage, return compact summary
  tree      Display filesystem-like overview of archived memory structure
  search    Fast SQLite FTS5 search across packs, hot logs, ledger, assets & lookup pins
  recall    Exact lossless decompression by ref_id with --around N neighborhood assembly
  ledger    Append-only task queue & decision log (add | import | next | done | decision | status)
  sync           Auto-seal hot logs into immutable .zstpack and rebuild local SQLite FTS5 index (optional --pull/--push)
  verify         Zero-LLM verification of all ref_ids and file hashes cited in a report
  forget         Reversible logical delete of ref_id(s) or a whole namespace drawer (--ns chat|stash|notes|kb)
  restore        Undo a previous forget on ref_id(s) or a namespace drawer
  move           Move record(s) safely to another namespace or mounted vault (--to work/notes)
  compact        Physically repack namespaces to reclaim tombstones/replaced records (old packs -> .cache/trash)
  doctor         Full-storage integrity check: decompress every block and verify all SHA-256 checksums
  export         Export live lossless records as portable JSONL backup (--ns optional)
  grep           Direct full-pack regex scan bypassing FTS5 for exact verification
  alias          Manage zero-dependency synonym groups in aliases.yaml (list|add|remove)
  digest         Package undigested chat records by session for AI consolidation into notes/pins
  wrap           Transparent command wrapper (passthrough <= threshold, auto-stash > threshold)
  hook           Agent lifecycle hook handler (antigravity|codex|claude)
  install-hooks  Install native lifecycle hooks (antigravity|codex|claude|opencode|all)
  config         Manage mounted vaults, cwd routes, and terminology keywords (show|set-global|add-vault|add-route|set-keywords)`)
}

type commonFlags struct {
	vaultPath string
	scope     string
	asJSON    bool
}

func bindCommonFlags(fs *flag.FlagSet, cf *commonFlags) {
	fs.StringVar(&cf.vaultPath, "vault", "", "Explicit path to vault or project directory")
	fs.StringVar(&cf.scope, "scope", "", "Target scope: project | global")
	fs.BoolVar(&cf.asJSON, "json", false, "Output JSON")
}

func resolveFromCommon(cf commonFlags) (*vault.Vault, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return vault.ResolveVault(cf.vaultPath, cf.scope, cwd)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func genRefID(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%s_%s", prefix, time.Now().Format("20060102"), hex.EncodeToString(b[:]))
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	var out []string
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func checkSecretGuard(text string, allowSecret, redact bool) (string, error) {
	findings := guard.Scan(text)
	if len(findings) == 0 {
		return text, nil
	}
	if allowSecret {
		return text, nil
	}
	if redact {
		cleaned, _ := guard.Redact(text)
		return cleaned, nil
	}
	return "", fmt.Errorf("secret guard blocked write: detected %s (use --redact to mask or --allow-secret to override)", guard.FormatFindings(findings))
}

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
	ProjectVault   string              `json:"project_vault,omitempty"`
	GlobalIncluded bool                `json:"global_included"`
	AlwaysPins     []model.Pin         `json:"always_pins"`
	LookupPins     []lookupPinSummary  `json:"lookup_pins,omitempty"`
	PinTokensEst   int                 `json:"pin_tokens_est"`
	PinBudget      int                 `json:"pin_budget"`
	BudgetExceeded bool                `json:"budget_exceeded"`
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
	bindCommonFlags(fs, &cf)
	fs.BoolVar(&projectOnly, "project-only", false, "Exclude Global Brain pins and stats (team isolation)")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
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

// ---------- 4. ingest ----------

func cmdIngest(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("ingest", flag.ContinueOnError)
	var cf commonFlags
	var note, jsonlPath, sourceType, nsFlag, sessionID, speakers, tags, summary, refID, sourcePath, locator, method, status, failReason, supersedesRefs string
	var desc, prompt, ocrText string
	var ts int64
	var seq int
	var conf float64
	var isAsset, linkOnly, forceSeal, allowSecret, redact, replaceDup bool
	var chunkBytes int

	bindCommonFlags(fs, &cf)
	fs.StringVar(&note, "note", "", "Ingest an inline note/text string")
	fs.StringVar(&jsonlPath, "jsonl", "", "Bulk ingest records from JSONL file (or '-' for stdin)")
	fs.StringVar(&sourceType, "type", "doc", "Source type: chat|doc|book|table|note|asset")
	fs.StringVar(&nsFlag, "ns", "", "Fixed namespace drawer: chat|stash|notes|kb (auto-inferred if omitted)")
	fs.StringVar(&sessionID, "session", "", "Session / book / group identifier")
	fs.IntVar(&seq, "seq", 0, "Explicit sequence number within session")
	fs.StringVar(&speakers, "speaker", "", "Comma-separated speakers/entities")
	fs.StringVar(&tags, "tag", "", "Comma-separated tags")
	fs.StringVar(&summary, "summary", "", "Optional 1-line summary")
	fs.StringVar(&refID, "ref-id", "", "Optional explicit ref_id")
	fs.StringVar(&sourcePath, "source-path", "", "Optional source file path metadata")
	fs.StringVar(&locator, "locator", "", "Optional locator (Sheet/Page/Line)")
	fs.StringVar(&method, "method", "native", "Extract method: native|ocr|manual")
	fs.Float64Var(&conf, "conf", 1.0, "Extraction confidence (0.0-1.0)")
	fs.StringVar(&status, "status", "ok", "Record status: ok|unreadable")
	fs.StringVar(&failReason, "fail-reason", "", "Reason when status=unreadable")
	fs.Int64Var(&ts, "ts", 0, "Unix timestamp (defaults to now)")
	fs.BoolVar(&isAsset, "asset", false, "Register target file as a binary/image/document asset with sidecar")
	fs.BoolVar(&linkOnly, "link-only", false, "With --asset: link original file in-place without copying blob")
	fs.StringVar(&desc, "desc", "", "Asset description")
	fs.StringVar(&prompt, "prompt", "", "Asset generation prompt / visual metadata")
	fs.StringVar(&ocrText, "ocr", "", "Asset OCR text")
	fs.IntVar(&chunkBytes, "chunk-bytes", 4096, "Max bytes per chunk when ingesting plain text files")
	fs.BoolVar(&forceSeal, "seal", false, "Immediately seal hot records into .zstpack after ingest")
	fs.BoolVar(&replaceDup, "replace", false, "Overwrite existing records when ref_id already exists with modified content/summary")
	fs.StringVar(&supersedesRefs, "supersedes", "", "Comma-separated older ref_ids to logically retire (forget) upon ingest")
	fs.BoolVar(&allowSecret, "allow-secret", false, "Allow secrets past secret guard")
	fs.BoolVar(&redact, "redact", false, "Redact detected secrets")

	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	if nsFlag != "" {
		validNS, err := vault.NormalizeNamespace(nsFlag, "")
		if err != nil {
			return err
		}
		nsFlag = validNS
	}

	cwd, _ := os.Getwd()
	routeHint := note
	if routeHint == "" && summary != "" {
		routeHint = summary
	}
	v, _, err := vault.ResolveWriteVault(cf.vaultPath, cf.scope, cwd, routeHint)
	if err != nil {
		return err
	}
	if ts == 0 {
		ts = model.NowUnix()
	}

	// Mode A: Asset registration
	if isAsset {
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: lbm ingest --asset [--link-only] [--desc ...] <file>")
		}
		target := fs.Arg(0)
		cleanedOCR, err := checkSecretGuard(ocrText, allowSecret, redact)
		if err != nil {
			return err
		}
		cleanedDesc, err := checkSecretGuard(desc, allowSecret, redact)
		if err != nil {
			return err
		}
		sc, err := vault.RegisterAsset(v, target, vault.AssetOptions{
			LinkOnly:      linkOnly,
			Description:   cleanedDesc,
			Prompt:        prompt,
			OCRText:       cleanedOCR,
			ExtractMethod: method,
			ExtractConf:   conf,
			Status:        status,
			FailReason:    failReason,
			Tags:          splitCSV(tags),
			SourcePath:    sourcePath,
		})
		if err != nil {
			return err
		}
		if _, err := index.Rebuild(v); err != nil {
			return err
		}
		if cf.asJSON {
			return writeJSON(stdout, sc)
		}
		fmt.Fprintf(stdout, "Registered asset [%s] mode=%s status=%s path=%s\n", sc.RefID, sc.Mode, sc.Status, sc.SourcePath)
		return nil
	}

	var recs []model.Record

	// Mode B: Bulk JSONL ingest
	if jsonlPath != "" {
		var r io.Reader
		if jsonlPath == "-" {
			r = stdin
		} else {
			f, err := os.Open(jsonlPath)
			if err != nil {
				return err
			}
			defer f.Close()
			r = f
		}
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
		lineNo := 0
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			lineNo++
			var rec model.Record
			if err := json.Unmarshal(line, &rec); err != nil {
				return fmt.Errorf("jsonl line %d: %w", lineNo, err)
			}
			cleaned, err := checkSecretGuard(rec.Content, allowSecret, redact)
			if err != nil {
				return fmt.Errorf("jsonl line %d: %w", lineNo, err)
			}
			rec.Content = cleaned
			if rec.RefID == "" {
				rec.RefID = fmt.Sprintf("c_%s_%06d", time.Now().Format("20060102"), lineNo)
			}
			if rec.TS == 0 {
				rec.TS = ts
			}
			if rec.SourceType == "" {
				rec.SourceType = sourceType
			}
			if rec.ExtractMethod == "" {
				rec.ExtractMethod = method
			}
			if rec.Status == "" {
				rec.Status = "ok"
			}
			if rec.Seq == 0 {
				rec.Seq = lineNo
			}
			recs = append(recs, rec)
		}
		if err := scanner.Err(); err != nil {
			return err
		}
	} else if note != "" || (fs.NArg() == 0 && status == "unreadable") {
		// Mode C: Inline note or unreadable placeholder
		cleaned, err := checkSecretGuard(note, allowSecret, redact)
		if err != nil {
			return err
		}
		id := refID
		if id == "" {
			id = genRefID("c")
		}
		recs = append(recs, model.Record{
			RefID:         id,
			TS:            ts,
			SourceType:    sourceType,
			SourcePath:    sourcePath,
			Locator:       locator,
			ExtractMethod: method,
			ExtractConf:   conf,
			Status:        status,
			FailReason:    failReason,
			SessionID:     sessionID,
			Seq:           seq,
			Speakers:      splitCSV(speakers),
			Tags:          splitCSV(tags),
			Summary:       summary,
			Content:       cleaned,
		})
	} else if fs.NArg() > 0 {
		// Mode D: Walk text file or directory
		target := fs.Arg(0)
		absTarget, err := filepath.Abs(target)
		if err != nil {
			return err
		}
		info, err := os.Stat(absTarget)
		if err != nil {
			return err
		}
		var files []string
		if info.IsDir() {
			err = filepath.WalkDir(absTarget, func(p string, d os.DirEntry, werr error) error {
				if werr != nil || d.IsDir() {
					if d != nil && d.IsDir() && (d.Name() == ".git" || d.Name() == ".lbm" || d.Name() == "node_modules") {
						return filepath.SkipDir
					}
					return werr
				}
				files = append(files, p)
				return nil
			})
			if err != nil {
				return err
			}
			sort.Strings(files)
		} else {
			files = []string{absTarget}
		}

		for _, fpath := range files {
			raw, err := os.ReadFile(fpath)
			if err != nil {
				return err
			}
			text := string(raw)
			cleaned, err := checkSecretGuard(text, allowSecret, redact)
			if err != nil {
				return fmt.Errorf("%s: %w", fpath, err)
			}
			relPath := filepath.ToSlash(fpath)
			if rel, err := filepath.Rel(v.WorkDir, fpath); err == nil && !strings.HasPrefix(rel, "..") {
				relPath = filepath.ToSlash(rel)
			}
			sid := sessionID
			if sid == "" {
				sid = relPath
			}
			chunks := splitTextChunks(cleaned, chunkBytes)
			for idx, ch := range chunks {
				recs = append(recs, model.Record{
					RefID:         genRefID("c"),
					TS:            ts,
					SourceType:    sourceType,
					SourcePath:    relPath,
					Locator:       fmt.Sprintf("L%d-L%d", ch.startLine, ch.endLine),
					ExtractMethod: method,
					ExtractConf:   conf,
					Status:        "ok",
					SessionID:     sid,
					Seq:           idx + 1,
					Speakers:      splitCSV(speakers),
					Tags:          splitCSV(tags),
					Summary:       summary,
					Content:       ch.text,
				})
			}
		}
	} else {
		// Read from stdin as a single note
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		cleaned, err := checkSecretGuard(string(raw), allowSecret, redact)
		if err != nil {
			return err
		}
		id := refID
		if id == "" {
			id = genRefID("c")
		}
		recs = append(recs, model.Record{
			RefID:         id,
			TS:            ts,
			SourceType:    sourceType,
			SourcePath:    sourcePath,
			Locator:       locator,
			ExtractMethod: method,
			ExtractConf:   conf,
			Status:        status,
			FailReason:    failReason,
			SessionID:     sessionID,
			Seq:           seq,
			Speakers:      splitCSV(speakers),
			Tags:          splitCSV(tags),
			Summary:       summary,
			Content:       cleaned,
		})
	}

	if len(recs) == 0 {
		fmt.Fprintln(stdout, "Ingested 0 records.")
		return nil
	}

	// Assign validated namespace drawer to every record (auto-inferred when --ns omitted)
	for i := range recs {
		if nsFlag != "" {
			recs[i].Namespace = nsFlag
		} else if recs[i].Namespace != "" {
			if n, err := vault.NormalizeNamespace(recs[i].Namespace, recs[i].SourceType); err == nil {
				recs[i].Namespace = n
			} else {
				recs[i].Namespace = vault.InferNamespace(recs[i].SourceType)
			}
		} else {
			// Inline --note defaults to notes drawer even if --type stayed default "doc"
			if note != "" && sourceType == "doc" {
				recs[i].Namespace = vault.NSNotes
			} else {
				recs[i].Namespace = vault.InferNamespace(recs[i].SourceType)
			}
		}
	}

	// Idempotent deduplication by ref_id (prevents physical & FTS bloat on repeated ingestion)
	candidateIDs := make([]string, 0, len(recs))
	for i := range recs {
		if recs[i].ContentSHA256 == "" && recs[i].Content != "" {
			recs[i].ContentSHA256 = pack.ComputeContentSHA256(recs[i].Content)
		}
		candidateIDs = append(candidateIDs, recs[i].RefID)
	}
	existingMap, err := index.LookupExistingRefs(v, candidateIDs)
	if err != nil {
		return err
	}

	var toWrite []model.Record
	seenInBatch := make(map[string]int, len(recs))
	skippedDup := 0
	skippedConflict := 0
	replacedCount := 0

	for _, rec := range recs {
		// Deduplicate within the same batch first
		if prevIdx, ok := seenInBatch[rec.RefID]; ok {
			if replaceDup {
				toWrite[prevIdx] = rec
				replacedCount++
			} else {
				skippedDup++
			}
			continue
		}
		// Check against already-stored vault records
		if ex, exists := existingMap[rec.RefID]; exists {
			sameContent := ex.ContentSHA256 == rec.ContentSHA256
			sameSummary := rec.Summary == "" || ex.Summary == rec.Summary
			if sameContent && sameSummary {
				skippedDup++
				continue
			}
			if !replaceDup {
				skippedConflict++
				continue
			}
			replacedCount++
		}
		seenInBatch[rec.RefID] = len(toWrite)
		toWrite = append(toWrite, rec)
	}

	if len(toWrite) == 0 {
		if cf.asJSON {
			return writeJSON(stdout, map[string]any{
				"ingested":         0,
				"skipped_dup":      skippedDup,
				"skipped_conflict": skippedConflict,
				"replaced":         0,
			})
		}
		msg := fmt.Sprintf("Ingested 0 record(s) (skipped %d duplicate(s)", skippedDup)
		if skippedConflict > 0 {
			msg += fmt.Sprintf(", %d modified conflict(s) — pass --replace to overwrite", skippedConflict)
		}
		msg += ")"
		fmt.Fprintln(stdout, msg)
		return nil
	}

	if _, err := pack.AppendHot(v.RootDir, v.Config.DeviceID, toWrite); err != nil {
		return err
	}
	if oldRefs := splitCSV(supersedesRefs); len(oldRefs) > 0 {
		var tb []vault.TombstoneEvent
		now := model.NowUnix()
		for _, oldID := range oldRefs {
			tb = append(tb, vault.TombstoneEvent{
				TS:     now,
				Op:     "forget",
				RefID:  oldID,
				Reason: "superseded by " + toWrite[0].RefID,
			})
		}
		_ = vault.AppendTombstones(v, tb)
	}
	sealRes, err := pack.Seal(v.RootDir, v.Config, forceSeal)
	if err != nil {
		return err
	}
	syncStats, err := index.Rebuild(v)
	if err != nil {
		return err
	}

	if cf.asJSON {
		return writeJSON(stdout, map[string]any{
			"ingested":         len(toWrite),
			"replaced":         replacedCount,
			"skipped_dup":      skippedDup,
			"skipped_conflict": skippedConflict,
			"first_ref":        toWrite[0].RefID,
			"last_ref":         toWrite[len(toWrite)-1].RefID,
			"sealed":           len(sealRes.CreatedPacks),
			"raw_bytes":        sealRes.RawBytes,
			"pack_bytes":       sealRes.PackBytes,
			"index_ms":         syncStats.DurationMs,
		})
	}

	sealNote := ""
	if len(sealRes.CreatedPacks) > 0 && sealRes.PackBytes > 0 {
		ratio := float64(sealRes.RawBytes) / float64(sealRes.PackBytes)
		sealNote = fmt.Sprintf(" | sealed %d pack(s) (%.2fx compression)", len(sealRes.CreatedPacks), ratio)
	}
	dedupNote := ""
	if replacedCount > 0 || skippedDup > 0 || skippedConflict > 0 {
		var parts []string
		if replacedCount > 0 {
			parts = append(parts, fmt.Sprintf("replaced=%d", replacedCount))
		}
		if skippedDup > 0 {
			parts = append(parts, fmt.Sprintf("skipped_dup=%d", skippedDup))
		}
		if skippedConflict > 0 {
			parts = append(parts, fmt.Sprintf("skipped_conflict=%d (use --replace)", skippedConflict))
		}
		dedupNote = " (" + strings.Join(parts, ", ") + ")"
	}
	fmt.Fprintf(stdout, "Ingested %d record(s)%s [first=%s]%s | indexed in %dms\n",
		len(toWrite), dedupNote, toWrite[0].RefID, sealNote, syncStats.DurationMs)
	return nil
}

type textChunk struct {
	startLine int
	endLine   int
	text      string
}

func splitTextChunks(text string, maxBytes int) []textChunk {
	if maxBytes <= 0 {
		maxBytes = 4096
	}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var chunks []textChunk
	var cur []string
	curBytes := 0
	startLine := 1

	for i, line := range lines {
		lineNo := i + 1
		if len(cur) > 0 && curBytes+len(line)+1 > maxBytes {
			chunks = append(chunks, textChunk{
				startLine: startLine,
				endLine:   lineNo - 1,
				text:      strings.Join(cur, "\n"),
			})
			cur = nil
			curBytes = 0
			startLine = lineNo
		}
		cur = append(cur, line)
		curBytes += len(line) + 1
	}
	if len(cur) > 0 {
		chunks = append(chunks, textChunk{
			startLine: startLine,
			endLine:   len(lines),
			text:      strings.Join(cur, "\n"),
		})
	}
	return chunks
}

// ---------- 5. stash (inspired by context-mode) ----------

func cmdStash(args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("stash", flag.ContinueOnError)
	var cf commonFlags
	var tags, sessionID, summary string
	var headLines, tailLines int
	var allowSecret, redact bool
	bindCommonFlags(fs, &cf)
	fs.StringVar(&tags, "tag", "stash", "Comma-separated tags")
	fs.StringVar(&sessionID, "session", "stash", "Session ID")
	fs.StringVar(&summary, "summary", "", "Optional summary")
	fs.IntVar(&headLines, "head", 3, "Preview head lines")
	fs.IntVar(&tailLines, "tail", 3, "Preview tail lines")
	fs.BoolVar(&allowSecret, "allow-secret", false, "Allow secrets")
	fs.BoolVar(&redact, "redact", true, "Auto-redact secrets (default true for command output)")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	raw, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	text, err := checkSecretGuard(string(raw), allowSecret, redact)
	if err != nil {
		return err
	}
	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}

	lines := strings.Split(strings.ReplaceAll(strings.TrimRight(text, "\n"), "\r\n", "\n"), "\n")
	if summary == "" {
		first := ""
		if len(lines) > 0 {
			first = strings.TrimSpace(lines[0])
		}
		summary = fmt.Sprintf("Stashed output (%d lines, %d bytes): %s", len(lines), len(text), first)
	}

	refID := genRefID("st")
	rec := model.Record{
		RefID:         refID,
		TS:            model.NowUnix(),
		SourceType:    "stash",
		ExtractMethod: "native",
		ExtractConf:   1.0,
		Status:        "ok",
		SessionID:     sessionID,
		Tags:          splitCSV(tags),
		Summary:       summary,
		Content:       text,
	}
	if _, err := pack.AppendHot(v.RootDir, v.Config.DeviceID, []model.Record{rec}); err != nil {
		return err
	}
	_, _ = pack.Seal(v.RootDir, v.Config, false)
	if _, err := index.Rebuild(v); err != nil {
		return err
	}

	if cf.asJSON {
		return writeJSON(stdout, map[string]any{
			"ref_id": refID,
			"lines":  len(lines),
			"bytes":  len(text),
		})
	}

	fmt.Fprintf(stdout, "[STASHED] ref_id=%s (%d lines, %d bytes) — full output stored losslessly (`lbm recall %s`)\n",
		refID, len(lines), len(text), refID)
	if len(lines) <= headLines+tailLines {
		fmt.Fprintln(stdout, text)
		return nil
	}
	for i := 0; i < headLines && i < len(lines); i++ {
		fmt.Fprintln(stdout, lines[i])
	}
	fmt.Fprintf(stdout, "... (%d lines omitted) ...\n", len(lines)-headLines-tailLines)
	for i := len(lines) - tailLines; i < len(lines); i++ {
		if i >= 0 {
			fmt.Fprintln(stdout, lines[i])
		}
	}
	return nil
}

// ---------- 6. tree (inspired by OpenViking) ----------

func cmdTree(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("tree", flag.ContinueOnError)
	var cf commonFlags
	var depth int
	bindCommonFlags(fs, &cf)
	fs.IntVar(&depth, "depth", 3, "Maximum tree depth")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}
	prefix := ""
	if fs.NArg() > 0 {
		prefix = fs.Arg(0)
	}
	root, err := index.BuildTree(v, prefix, depth)
	if err != nil {
		return err
	}
	if cf.asJSON {
		return writeJSON(stdout, root)
	}
	fmt.Fprint(stdout, index.RenderTree(root))
	return nil
}

// ---------- 7. search ----------

func cmdSearch(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	var cf commonFlags
	var filterQuery, nsFlag, types, speakers, tags, status, session, sinceStr, untilStr string
	var limit int
	var flat, exact bool
	bindCommonFlags(fs, &cf)
	fs.StringVar(&filterQuery, "filter", "", "Secondary FTS filter expression (ANDed with query)")
	fs.StringVar(&nsFlag, "ns", "", "Filter by namespace drawer (chat|stash|notes|kb)")
	fs.StringVar(&types, "type", "", "Comma-separated source types (chat,doc,book,table,asset,ledger,decision,pin,stash)")
	fs.StringVar(&speakers, "speaker", "", "Comma-separated speaker/entity names")
	fs.StringVar(&tags, "tag", "", "Comma-separated tags")
	fs.StringVar(&status, "status", "", "Filter status: ok | unreadable")
	fs.StringVar(&session, "session", "", "Session ID prefix filter")
	fs.StringVar(&sinceStr, "since", "", "Start date (YYYY-MM-DD)")
	fs.StringVar(&untilStr, "until", "", "End date (YYYY-MM-DD)")
	fs.IntVar(&limit, "limit", 30, "Maximum hits")
	fs.BoolVar(&flat, "flat", false, "Print flat list instead of timeline clusters")
	fs.BoolVar(&exact, "exact", false, "Require exact ASCII whole-word matching (disable automatic prefix expansion)")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	if nsFlag != "" {
		cleanNS, err := vault.NormalizeNamespace(nsFlag, "")
		if err != nil {
			return err
		}
		nsFlag = cleanNS
	}

	opts := index.SearchOptions{
		Query:     strings.Join(fs.Args(), " "),
		Filter:    filterQuery,
		Exact:     exact,
		Namespace: nsFlag,
		Types:     splitCSV(types),
		Speakers:  splitCSV(speakers),
		Tags:      splitCSV(tags),
		Status:    status,
		Session:   session,
		Limit:     limit,
		Clustered: !flat,
	}
	if sinceStr != "" {
		if t, err := time.Parse("2006-01-02", sinceStr); err == nil {
			opts.SinceTS = t.Unix()
		}
	}
	if untilStr != "" {
		if t, err := time.Parse("2006-01-02", untilStr); err == nil {
			opts.UntilTS = t.Add(24*time.Hour - time.Second).Unix()
		}
	}

	var res index.SearchResult
	var err error
	if cf.vaultPath != "" {
		v, verr := resolveFromCommon(cf)
		if verr != nil {
			return verr
		}
		res, err = index.Search(v, opts)
	} else {
		// Federated search across project vault (if any) + all mounted readable vaults (e.g. life + work)!
		vaults := resolveReadVaults(cf.scope)
		if len(vaults) == 0 {
			v, verr := resolveFromCommon(cf)
			if verr != nil {
				return verr
			}
			res, err = index.Search(v, opts)
		} else {
			res, err = index.SearchFederated(vaults, opts)
		}
	}
	if err != nil {
		return err
	}
	if cf.asJSON {
		return writeJSON(stdout, res)
	}

	if res.TotalHits == 0 {
		fmt.Fprintln(stdout, "No matches found. Tip: try broadening terms or synonyms.")
		return nil
	}

	if flat || len(res.Clusters) == 0 {
		fmt.Fprintf(stdout, "Found %d hit(s):\n", res.TotalHits)
		for _, h := range res.Hits {
			printHitLine(stdout, h)
		}
		return nil
	}

	fmt.Fprintf(stdout, "Found %d hit(s) across %d timeline cluster(s):\n", res.TotalHits, len(res.Clusters))
	for i, c := range res.Clusters {
		refs := make([]string, 0, len(c.Hits))
		for _, h := range c.Hits {
			refs = append(refs, h.RefID)
		}
		fmt.Fprintf(stdout, "\n%d. [%s | %s] %d hit(s) (refs: %s)\n",
			i+1, c.DateLabel, c.SessionID, len(c.Hits), strings.Join(refs, ", "))
		for _, h := range c.Hits {
			printHitLine(stdout, h)
		}
	}
	return nil
}

func resolveReadVaults(scope string) []vault.NamedVault {
	var out []vault.NamedVault
	seen := make(map[string]bool)
	add := func(alias string, v *vault.Vault) {
		if v == nil {
			return
		}
		key := strings.ToLower(filepath.Clean(v.RootDir))
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, vault.NamedVault{Alias: alias, Vault: v})
	}
	if scope != "global" {
		if cwd, err := os.Getwd(); err == nil {
			if pv, err := vault.FindProject(cwd); err == nil {
				add("project", pv)
				if scope == "project" || !pv.Config.InheritGlobal {
					return out
				}
			}
		}
	}
	if scope != "project" {
		for _, nv := range vault.OpenMountedVaults() {
			add(nv.Alias, nv.Vault)
		}
	}
	return out
}

func printHitLine(w io.Writer, h index.SearchHit) {
	meta := h.SourceType
	if h.Namespace != "" && h.Namespace != h.SourceType {
		meta = h.Namespace + "/" + h.SourceType
	}
	if h.SourcePath != "" {
		meta += " | " + h.SourcePath
	}
	if h.Locator != "" {
		meta += "#" + h.Locator
	}
	if h.Speakers != "" {
		meta += " | " + h.Speakers
	}
	if h.Status == "unreadable" {
		meta += " | UNREADABLE"
	} else if h.ExtractMethod == "ocr" {
		meta += fmt.Sprintf(" | OCR:%.2f", h.ExtractConf)
	}
	snippet := h.Summary
	if snippet == "" {
		snippet = h.Preview
	}
	refLabel := h.RefID
	if h.VaultAlias != "" && h.VaultAlias != "project" && h.VaultAlias != "global" {
		refLabel = h.VaultAlias + ":" + h.RefID
	}
	fmt.Fprintf(w, "   - [%s] (%s) %s\n", refLabel, meta, snippet)
}

// ---------- 8. recall ----------

func cmdRecall(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("recall", flag.ContinueOnError)
	var cf commonFlags
	var around, contextLines, maxChars int
	var linesSpec, matchExpr string
	var noLookup bool
	bindCommonFlags(fs, &cf)
	fs.IntVar(&around, "around", 0, "Include +-N neighboring items from the same session")
	fs.BoolVar(&noLookup, "no-lookup", false, "Skip auto-attaching matched lookup glossary entries")
	fs.StringVar(&linesSpec, "lines", "", "Slice recalled content to 1-indexed line range (e.g. 10-30, 50-, -20)")
	fs.StringVar(&matchExpr, "match", "", "Filter recalled content to lines matching substring (case-insensitive)")
	fs.IntVar(&contextLines, "context", 3, "Context lines before/after each --match hit (default: 3)")
	fs.IntVar(&maxChars, "max-chars", 0, "Optional maximum characters per recalled item")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return fmt.Errorf("usage: lbm recall <ref_id...> [--around N] [--lines 10-30] [--match <kw> --context 3] [--max-chars N]")
	}
	var res index.RecallResult
	if cf.vaultPath != "" {
		v, err := resolveFromCommon(cf)
		if err != nil {
			return err
		}
		res, err = index.Recall(v, fs.Args(), around, !noLookup)
		if err != nil {
			return err
		}
		index.RecordRecallHits(v, fs.Args())
	} else {
		// Federated recall: automatically locate which mounted vault holds the ref_ids
		vaults := resolveReadVaults(cf.scope)
		if len(vaults) <= 1 {
			v, err := resolveFromCommon(cf)
			if err != nil {
				return err
			}
			res, err = index.Recall(v, fs.Args(), around, !noLookup)
			if err != nil {
				return err
			}
			index.RecordRecallHits(v, fs.Args())
		} else {
			var lastErr error
			foundAny := false
			for _, id := range fs.Args() {
				matched := false
				for _, nv := range vaults {
					sub, err := index.Recall(nv.Vault, []string{id}, around, !noLookup)
					if err == nil {
						index.RecordRecallHits(nv.Vault, []string{id})
						res.Segments = append(res.Segments, sub.Segments...)
						res.MatchedLookups = append(res.MatchedLookups, sub.MatchedLookups...)
						matched = true
						foundAny = true
						break
					}
					lastErr = err
				}
				if !matched {
					return fmt.Errorf("ref_id %q not found in any mounted vault: %v", id, lastErr)
				}
			}
			if !foundAny && lastErr != nil {
				return lastErr
			}
		}
	}

	// Apply optional Token-Zero-Amplification slicing (--lines / --match / --max-chars)
	sliceNotes := make(map[string]string)
	if linesSpec != "" || matchExpr != "" || maxChars > 0 {
		for si := range res.Segments {
			for ii := range res.Segments[si].Items {
				it := &res.Segments[si].Items[ii]
				sliced, note, err := sliceRecalledContent(it.Content, linesSpec, matchExpr, contextLines, maxChars)
				if err != nil {
					return err
				}
				it.Content = sliced
				if note != "" {
					sliceNotes[it.RefID] = note
				}
			}
		}
	}

	if cf.asJSON {
		return writeJSON(stdout, res)
	}

	for i, seg := range res.Segments {
		timeLabel := "undated"
		if seg.StartTS > 0 {
			startStr := time.Unix(seg.StartTS, 0).Format("2006-01-02 15:04")
			if seg.EndTS > seg.StartTS {
				timeLabel = fmt.Sprintf("%s ~ %s", startStr, time.Unix(seg.EndTS, 0).Format("15:04"))
			} else {
				timeLabel = startStr
			}
		}
		fmt.Fprintf(stdout, "=== Segment %d: %s (%s) ===\n", i+1, timeLabel, seg.SessionID)
		for _, it := range seg.Items {
			mark := ""
			if it.MatchedTarget {
				mark = " <-- HIT"
			}
			prov := fmt.Sprintf("ref:%s", it.RefID)
			if it.SourcePath != "" {
				prov += " | " + it.SourcePath
			}
			if it.Locator != "" {
				prov += "#" + it.Locator
			}
			if it.ExtractMethod != "" {
				if it.ExtractMethod == "ocr" {
					prov += fmt.Sprintf(" | ocr:%.2f", it.ExtractConf)
				} else {
					prov += " | " + it.ExtractMethod
				}
			}
			if sn := sliceNotes[it.RefID]; sn != "" {
				prov += " | " + sn
			}
			speakerPrefix := ""
			if len(it.Speakers) > 0 {
				speakerPrefix = "[" + strings.Join(it.Speakers, ",") + "] "
			}
			fmt.Fprintf(stdout, "[%s]%s\n%s%s\n\n", prov, mark, speakerPrefix, it.Content)
		}
	}

	if len(res.MatchedLookups) > 0 {
		fmt.Fprintln(stdout, "=== Auto-Matched Lookup Glossary Entries ===")
		for _, m := range res.MatchedLookups {
			fmt.Fprintf(stdout, "- %s\n", m)
		}
	}
	return nil
}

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
		_, _ = index.Rebuild(v)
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
		var agent, supersedes, note string
		bindCommonFlags(fs, &cf)
		fs.StringVar(&agent, "agent", "", "Agent/user name")
		fs.StringVar(&supersedes, "supersedes", "", "Older decision event ID being superseded")
		fs.StringVar(&note, "note", "", "Additional detail")
		if err := parseFlagsFlexible(fs, rest); err != nil {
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
		ev, err := vault.AppendLedgerEvent(v, model.LedgerEvent{
			Kind:       "decision",
			Agent:      agent,
			Summary:    sumText,
			Note:       note,
			Supersedes: supersedes,
		})
		if err != nil {
			return err
		}
		_, _ = index.Rebuild(v)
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

// ---------- 10. sync ----------

func cmdSync(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	var cf commonFlags
	var forceSeal, gitPull, gitPush bool
	var commitMsg string
	bindCommonFlags(fs, &cf)
	fs.BoolVar(&forceSeal, "seal", false, "Force sealing hot JSONL into immutable .zstpack regardless of size")
	fs.BoolVar(&gitPull, "pull", false, "Run `git pull --rebase` in the vault repository before rebuilding index")
	fs.BoolVar(&gitPush, "push", false, "Commit and push vault changes to Git remote after syncing")
	fs.StringVar(&commitMsg, "message", "", "Optional commit message for --push")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}

	gitWorkDir := v.WorkDir
	if v.Scope == "global" {
		gitWorkDir = v.RootDir
	}

	if gitPull {
		if err := runGit(gitWorkDir, "pull", "--rebase", "--autostash"); err != nil {
			return fmt.Errorf("git pull failed in %s: %w", gitWorkDir, err)
		}
	}

	sealRes, err := pack.Seal(v.RootDir, v.Config, forceSeal)
	if err != nil {
		return err
	}
	stats, err := index.Rebuild(v)
	if err != nil {
		return err
	}

	pushed := false
	if gitPush {
		if err := runGit(gitWorkDir, "add", "-A"); err != nil {
			return fmt.Errorf("git add failed: %w", err)
		}
		// Only commit if there are staged changes
		if err := runGitQuiet(gitWorkDir, "diff", "--cached", "--quiet"); err != nil {
			msg := commitMsg
			if msg == "" {
				msg = fmt.Sprintf("lbm sync (%s @ %s)", v.Config.DeviceID, time.Now().Format("2006-01-02 15:04"))
			}
			if err := runGit(gitWorkDir, "commit", "-m", msg); err != nil {
				return fmt.Errorf("git commit failed: %w", err)
			}
			if err := runGit(gitWorkDir, "pull", "--rebase"); err != nil {
				return fmt.Errorf("git pull --rebase before push failed: %w", err)
			}
			if err := runGit(gitWorkDir, "push"); err != nil {
				return fmt.Errorf("git push failed: %w", err)
			}
			pushed = true
		}
	}

	if cf.asJSON {
		return writeJSON(stdout, map[string]any{
			"seal":   sealRes,
			"index":  stats,
			"pulled": gitPull,
			"pushed": pushed,
		})
	}
	fmt.Fprintf(stdout, "Synced %q in %dms (packs=%d, hot=%d, ledger=%d, assets=%d, lookup_pins=%d, unreadable=%d",
		v.Config.Name, stats.DurationMs, stats.PackItems, stats.HotItems, stats.LedgerItems, stats.AssetItems, stats.PinItems, stats.Unreadable)
	if len(sealRes.CreatedPacks) > 0 && sealRes.PackBytes > 0 {
		ratio := float64(sealRes.RawBytes) / float64(sealRes.PackBytes)
		fmt.Fprintf(stdout, " | sealed %d pack(s), %.2fx", len(sealRes.CreatedPacks), ratio)
	}
	if gitPull {
		fmt.Fprint(stdout, " | git pulled")
	}
	if pushed {
		fmt.Fprint(stdout, " | git pushed")
	}
	fmt.Fprintln(stdout, ")")
	return nil
}

func runGit(dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runGitQuiet(dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return cmd.Run()
}

// ---------- 12. config ----------

func cmdConfig(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		args = []string{"show"}
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "show":
		gdir, err := vault.DefaultGlobalDir()
		if err != nil {
			return err
		}
		uc, _ := vault.LoadUserConfig()
		envVal := os.Getenv("LBM_GLOBAL_DIR")
		source := "default (~/.lbm/global)"
		if envVal != "" {
			source = "env $LBM_GLOBAL_DIR"
		} else if uc.DefaultVault != "" || uc.GlobalDir != "" {
			source = "~/.lbm/config.yaml"
		}
		fmt.Fprintf(stdout, "Active default global memory folder: %s\n", gdir)
		fmt.Fprintf(stdout, "Resolved via: %s\n", source)
		if len(uc.Vaults) > 0 {
			fmt.Fprintln(stdout, "\nMounted Vaults (federated read):")
			var names []string
			for k := range uc.Vaults {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, k := range names {
				ve := uc.Vaults[k]
				defMark := ""
				if k == uc.DefaultVault {
					defMark = " [default]"
				}
				kwStr := ""
				if len(ve.Keywords) > 0 {
					kwStr = " | keywords=" + strings.Join(ve.Keywords, ",")
				}
				fmt.Fprintf(stdout, "  - %s%s: %s (read=%v%s)\n", k, defMark, ve.Path, ve.Readable(), kwStr)
			}
		}
		if len(uc.Routes) > 0 {
			fmt.Fprintln(stdout, "\nDirectory Write Routes:")
			for _, r := range uc.Routes {
				fmt.Fprintf(stdout, "  - %s -> %s\n", r.Match, r.Vault)
			}
		}
		return nil

	case "add-vault":
		fs := flag.NewFlagSet("config add-vault", flag.ContinueOnError)
		var doInit, setDefault bool
		var keywords string
		fs.BoolVar(&doInit, "init", false, "Initialize vault folder if not yet initialized")
		fs.BoolVar(&setDefault, "default", false, "Set as default write vault")
		fs.StringVar(&keywords, "keywords", "", "Comma-separated industry terminology keywords for auto-routing")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return fmt.Errorf("usage: lbm config add-vault <name> <dir> [--init] [--default] [--keywords 'BMS,PCS,MPPT']")
		}
		name := fs.Arg(0)
		dir := fs.Arg(1)
		absDir, err := vault.AddVault(name, dir, splitCSV(keywords), setDefault)
		if err != nil {
			return err
		}
		if doInit {
			v, err := vault.Init(absDir, name, "global", false)
			if err != nil {
				return err
			}
			_, _ = index.Rebuild(v)
		}
		fmt.Fprintf(stdout, "Mounted vault %q -> %s\n", name, absDir)
		return nil

	case "add-route":
		fs := flag.NewFlagSet("config add-route", flag.ContinueOnError)
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return fmt.Errorf("usage: lbm config add-route <dir-pattern> <vault-name>")
		}
		if err := vault.AddRoute(fs.Arg(0), fs.Arg(1)); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Added route: %s -> %s\n", fs.Arg(0), fs.Arg(1))
		return nil

	case "set-keywords":
		fs := flag.NewFlagSet("config set-keywords", flag.ContinueOnError)
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return fmt.Errorf("usage: lbm config set-keywords <vault-name> <kw1,kw2,...>")
		}
		kws := splitCSV(fs.Arg(1))
		if err := vault.SetVaultKeywords(fs.Arg(0), kws); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Updated terminology routing keywords for %q: %s\n", fs.Arg(0), strings.Join(kws, ", "))
		return nil

	case "set-global":
		fs := flag.NewFlagSet("config set-global", flag.ContinueOnError)
		var doInit bool
		var name string
		fs.BoolVar(&doInit, "init", false, "Initialize the folder as a standalone memory vault if not already initialized")
		fs.StringVar(&name, "name", "", "Vault name when used with --init")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: lbm config set-global <local-memory-dir> [--init] [--name <name>]")
		}
		target := fs.Arg(0)
		absDir, err := vault.SetGlobalDir(target)
		if err != nil {
			return err
		}
		if doInit {
			if name == "" {
				name = filepath.Base(absDir)
			}
			v, err := vault.Init(absDir, name, "global", false)
			if err != nil {
				return err
			}
			_, _ = index.Rebuild(v)
			fmt.Fprintf(stdout, "Initialized & pointed global memory -> %s\n", absDir)
			return nil
		}
		fmt.Fprintf(stdout, "Pointed global memory -> %s (takes effect immediately across all agents)\n", absDir)
		return nil

	default:
		return fmt.Errorf("unknown config subcommand %q (expected show | set-global)", sub)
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
