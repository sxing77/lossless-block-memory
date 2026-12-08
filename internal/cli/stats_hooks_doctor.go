package cli

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/pack"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

// ---------- lbm stats (visual terminal dashboard) ----------

type drawerStat struct {
	Namespace string `json:"namespace"`
	Records   int    `json:"records"`
	Packs     int    `json:"packs"`
	PackBytes int64  `json:"pack_bytes"`
}

type topRecalledEntry struct {
	RefID       string `json:"ref_id"`
	Namespace   string `json:"namespace"`
	RecallCount int    `json:"recall_count"`
	Preview     string `json:"preview"`
}

type gitSyncSummary struct {
	IsGitRepo       bool   `json:"is_git_repo"`
	Branch          string `json:"branch,omitempty"`
	UncommittedCnt  int    `json:"uncommitted_count"`
	UnpushedCommits int    `json:"unpushed_commits"`
}

type vaultStatsReport struct {
	Vault        string             `json:"vault"`
	Scope        string             `json:"scope"`
	RootDir      string             `json:"root_dir"`
	DeviceID     string             `json:"device_id"`
	TotalRecords int                `json:"total_records"`
	Last7Days    int                `json:"last_7_days"`
	TotalPacks   int                `json:"total_packs"`
	TotalBytes   int64              `json:"total_pack_bytes"`
	Drawers      []drawerStat       `json:"drawers"`
	TopRecalled  []topRecalledEntry `json:"top_recalled,omitempty"`
	Git          gitSyncSummary     `json:"git"`
}

func collectVaultStats(v *vault.Vault) (vaultStatsReport, error) {
	rep := vaultStatsReport{
		Vault:    v.Config.Name,
		Scope:    v.Scope,
		RootDir:  v.RootDir,
		DeviceID: v.Config.DeviceID,
	}

	db, err := index.EnsureIndex(v)
	if err != nil {
		return rep, err
	}
	defer db.Close()

	nsCounts := make(map[string]int)
	rows, err := db.Query(`SELECT namespace, COUNT(*) FROM chunks WHERE kind IN ('pack','hot') GROUP BY namespace`)
	if err == nil {
		for rows.Next() {
			var ns string
			var cnt int
			if err := rows.Scan(&ns, &cnt); err == nil {
				if ns == "" {
					ns = "kb"
				}
				nsCounts[ns] += cnt
				rep.TotalRecords += cnt
			}
		}
		rows.Close()
	}

	since7d := time.Now().Add(-7 * 24 * time.Hour).Unix()
	_ = db.QueryRow(`SELECT COUNT(*) FROM chunks WHERE kind IN ('pack','hot') AND ts >= ?`, since7d).Scan(&rep.Last7Days)

	// Top 5 most-recalled golden memories
	tRows, err := db.Query(`
SELECT c.ref_id, c.namespace, a.recall_count, c.summary, c.preview
FROM chunks c
JOIN access_stats a ON a.ref_id = c.ref_id
WHERE a.recall_count > 0
ORDER BY a.recall_count DESC, a.last_recalled_ts DESC
LIMIT 5`)
	if err == nil {
		for tRows.Next() {
			var te topRecalledEntry
			var sum, pre string
			if err := tRows.Scan(&te.RefID, &te.Namespace, &te.RecallCount, &sum, &pre); err == nil {
				txt := strings.TrimSpace(sum)
				if txt == "" {
					txt = strings.TrimSpace(pre)
				}
				te.Preview = truncateRunes(txt, 60)
				rep.TopRecalled = append(rep.TopRecalled, te)
			}
		}
		tRows.Close()
	}

	// Pack counts & byte sizes per drawer
	nsPacks := make(map[string]int)
	nsBytes := make(map[string]int64)
	if discovered, derr := pack.DiscoverPacks(v.RootDir); derr == nil {
		packsDir := filepath.Join(v.RootDir, "packs")
		for _, dp := range discovered {
			ns := dp.Namespace
			if ns == "" || ns == "default" {
				ns = "legacy"
			}
			nsPacks[ns]++
			rep.TotalPacks++
			if info, serr := os.Stat(filepath.Join(packsDir, filepath.FromSlash(dp.PackFile))); serr == nil {
				nsBytes[ns] += info.Size()
				rep.TotalBytes += info.Size()
			}
		}
	}

	order := []string{"notes", "kb", "chat", "stash"}
	if nsPacks["legacy"] > 0 {
		order = append(order, "legacy")
	}
	for _, ns := range order {
		rep.Drawers = append(rep.Drawers, drawerStat{
			Namespace: ns,
			Records:   nsCounts[ns],
			Packs:     nsPacks[ns],
			PackBytes: nsBytes[ns],
		})
	}

	// Git sync status (if vault directory is a Git repo)
	gitDir := v.WorkDir
	if v.Scope == "global" {
		gitDir = v.RootDir
	}
	rep.Git = probeGitSyncStatus(gitDir)
	return rep, nil
}

func probeGitSyncStatus(dir string) gitSyncSummary {
	var gs gitSyncSummary
	cmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return gs
	}
	gs.IsGitRepo = true
	gs.Branch = strings.TrimSpace(string(out))

	stCmd := exec.Command("git", "status", "--porcelain")
	stCmd.Dir = dir
	if stOut, err := stCmd.Output(); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(stOut)), "\n") {
			if strings.TrimSpace(line) != "" {
				gs.UncommittedCnt++
			}
		}
	}
	upCmd := exec.Command("git", "rev-list", "--count", "@{u}..HEAD")
	upCmd.Dir = dir
	if upOut, err := upCmd.Output(); err == nil {
		var n int
		_, _ = fmt.Sscanf(strings.TrimSpace(string(upOut)), "%d", &n)
		gs.UnpushedCommits = n
	}
	return gs
}

func cmdStats(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	var cf commonFlags
	bindCommonFlags(fs, &cf)
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}
	rep, err := collectVaultStats(v)
	if err != nil {
		return err
	}
	if cf.asJSON {
		return writeJSON(stdout, rep)
	}

	fmt.Fprintf(stdout, "=== LBM STATS: %s (%s | device=%s) ===\n", rep.Vault, rep.Scope, rep.DeviceID)
	fmt.Fprintf(stdout, "Path: %s\n", rep.RootDir)
	fmt.Fprintf(stdout, "Total: %d records (+%d in last 7d) | %d packs (%.1f KB compressed)\n\n",
		rep.TotalRecords, rep.Last7Days, rep.TotalPacks, float64(rep.TotalBytes)/1024.0)

	fmt.Fprintln(stdout, "Drawers:")
	maxRecs := 1
	for _, d := range rep.Drawers {
		if d.Records > maxRecs {
			maxRecs = d.Records
		}
	}
	for _, d := range rep.Drawers {
		barLen := (d.Records * 20) / maxRecs
		if d.Records > 0 && barLen == 0 {
			barLen = 1
		}
		bar := strings.Repeat("█", barLen) + strings.Repeat("░", 20-barLen)
		fragNote := ""
		if d.Packs > 20 {
			fragNote = "  [fragmented -> run `lbm compact`]"
		}
		fmt.Fprintf(stdout, "  %-6s [%s] %5d recs | %2d packs | %6.1f KB%s\n",
			d.Namespace, bar, d.Records, d.Packs, float64(d.PackBytes)/1024.0, fragNote)
	}

	if len(rep.TopRecalled) > 0 {
		fmt.Fprintln(stdout, "\nTop Recalled Golden Memories:")
		for _, te := range rep.TopRecalled {
			fmt.Fprintf(stdout, "  - [★%dx | %s:%s] %s\n", te.RecallCount, te.Namespace, te.RefID, te.Preview)
		}
	}

	if rep.Git.IsGitRepo {
		syncState := "clean & synced"
		if rep.Git.UncommittedCnt > 0 || rep.Git.UnpushedCommits > 0 {
			syncState = fmt.Sprintf("%d uncommitted, %d unpushed -> run `lbm sync --seal --push`",
				rep.Git.UncommittedCnt, rep.Git.UnpushedCommits)
		}
		fmt.Fprintf(stdout, "\nGit Sync (%s): %s\n", rep.Git.Branch, syncState)
	}
	return nil
}

// ---------- lbm doctor --hooks (agent hook diagnostics & latency probe) ----------

type clientHookStatus struct {
	Client     string `json:"client"`
	ConfigPath string `json:"config_path"`
	Installed  bool   `json:"installed"`
	Detail     string `json:"detail"`
}

type hookDoctorReport struct {
	Version         string             `json:"lbm_version"`
	ProbeLatencyMs  float64            `json:"probe_latency_ms"`
	Clients         []clientHookStatus `json:"clients"`
	RecentSlowHooks []string           `json:"recent_slow_hooks,omitempty"`
}

func diagnoseHooks(v *vault.Vault) hookDoctorReport {
	rep := hookDoctorReport{Version: Version}
	home, _ := os.UserHomeDir()

	checks := []struct {
		client string
		path   string
		marker string
	}{
		{"antigravity", filepath.Join(home, ".gemini", "config", "hooks.json"), "lossless-block-memory"},
		{"codex", filepath.Join(home, ".codex", "hooks.json"), "hook codex"},
		{"claude", filepath.Join(home, ".claude", "settings.json"), "hook claude"},
		{"opencode", filepath.Join(home, ".config", "opencode", "plugin", "lbm.js"), "LbmMemoryPlugin"},
	}
	for _, c := range checks {
		st := clientHookStatus{Client: c.client, ConfigPath: c.path}
		data, err := os.ReadFile(c.path)
		if err != nil {
			st.Detail = "not configured"
		} else if strings.Contains(string(data), c.marker) {
			st.Installed = true
			st.Detail = "OK"
		} else {
			st.Detail = "file exists, lbm hook not registered"
		}
		rep.Clients = append(rep.Clients, st)
	}

	// Timed live search probe simulating PreInvocation latency
	t0 := time.Now()
	_, _ = index.Search(v, index.SearchOptions{
		Query:             "memory",
		ExcludeNamespaces: []string{vault.NSStash},
		Limit:             5,
	})
	rep.ProbeLatencyMs = float64(time.Since(t0).Microseconds()) / 1000.0

	// Read last 5 entries from .cache/hook_slow.log if present
	slowPath := filepath.Join(v.RootDir, ".cache", "hook_slow.log")
	if data, err := os.ReadFile(slowPath); err == nil {
		var lines []string
		for _, ln := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if t := strings.TrimSpace(ln); t != "" {
				lines = append(lines, t)
			}
		}
		if len(lines) > 5 {
			lines = lines[len(lines)-5:]
		}
		rep.RecentSlowHooks = lines
	}
	sort.Slice(rep.Clients, func(i, j int) bool { return rep.Clients[i].Client < rep.Clients[j].Client })
	return rep
}

func printHookDoctorReport(w io.Writer, hd hookDoctorReport) {
	fmt.Fprintf(w, "\n=== HOOK DIAGNOSTICS (lbm %s) ===\n", hd.Version)
	fmt.Fprintf(w, "Live Auto-Recall Search Probe: %.2f ms\n", hd.ProbeLatencyMs)
	for _, c := range hd.Clients {
		mark := "[--]"
		if c.Installed {
			mark = "[OK]"
		}
		fmt.Fprintf(w, "  %s %-11s %s (%s)\n", mark, c.Client, c.Detail, c.ConfigPath)
	}
	if len(hd.RecentSlowHooks) == 0 {
		fmt.Fprintln(w, "Slow Hook Log (>150ms): none (all hooks fast)")
	} else {
		fmt.Fprintln(w, "Recent Slow Hooks (>150ms):")
		for _, l := range hd.RecentSlowHooks {
			fmt.Fprintf(w, "  ! %s\n", l)
		}
	}
}
