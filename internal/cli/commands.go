package cli

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lossless-block-memory/lbm/internal/guard"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

const Version = "0.6.0-rc.2"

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
	case "stats":
		err = cmdStats(rest, stdout)
	case "ui":
		err = cmdUI(rest, stdout)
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

Core Daily Commands:
  brief          [--project LABEL] Session start summary: pinned specs, Active Notes TOC, progress & Memory Map
  search         [--project LABEL] [--history] Federated search (authority + recency + utility + exact-phrase + aliases)
  recall         Lossless decompression by ref_id (--around N, --lines 10-30, --match "<kw>" --context 3)
  ingest         Idempotent import of notes/files/JSONL/assets (--ns, --replace, --supersedes, --seal)
  digest         Package undigested chats + highlight frequently recalled chats for promotion into notes
  sync           Order-independent 0-conflict sync (seal + index rebuild; optional --pull / --push)
  stats          Visual terminal dashboard: 4 drawers, hot memories, pack health & Git sync status
  ui             Launch zero-dependency local web browser (127.0.0.1) to search, read & curate memory

Organization & Multi-Vault:
  init           Initialize a project (.lbm/) or standalone global memory vault
  config         Mount vaults, cwd routes & industry keywords (show|set-global|add-vault|add-route|set-keywords)
  pin            Manage pinned specs/rules (add | list | supersede)
  alias          Zero-rebuild synonym groups in aliases.yaml (list | add | remove)
  tree           Filesystem-like overview of archived memory structure

Safe Maintenance & Diagnostics:
  doctor         Full cold-pack SHA-256 audit (add --hooks to diagnose & benchmark agent hooks)
  forget         Reversible logical delete of ref_id(s) or a namespace drawer
  restore        Undo a previous forget
  move           Safely move record(s) across drawers or vaults (--to work/notes)
  compact        Repack drawers to reclaim tombstones (--dedup-content, --prune-stash 30d)
  export         Export live lossless records as portable JSONL backup
  grep           Direct full-pack regex scan bypassing FTS5

Project / Agent Plumbing:
  stash          Offload large stdin command output to stash drawer with compact preview
  ledger         Append-only task queue & decision log (add | import | next | done | decision | status)
  verify         Zero-LLM verification of all ref_ids and file hashes cited in a report
  install-hooks  Install native lifecycle hooks (antigravity|codex|claude|opencode|all)
  wrap / hook    Internal shell wrapper and agent lifecycle hook handler`)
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
	if !utf8.ValidString(text) {
		return "", fmt.Errorf("invalid UTF-8 input: convert to UTF-8 before writing")
	}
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
