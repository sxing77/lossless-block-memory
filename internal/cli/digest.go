package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

// ---------- alias (zero-dependency synonym table in aliases.yaml) ----------

func cmdAlias(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		args = []string{"list"}
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		fs := flag.NewFlagSet("alias list", flag.ContinueOnError)
		var cf commonFlags
		var userWide bool
		bindCommonFlags(fs, &cf)
		fs.BoolVar(&userWide, "user", false, "Read ~/.lbm/aliases.yaml only")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		var v *vault.Vault
		if !userWide {
			v, _ = resolveFromCommon(cf)
		}
		amap := vault.LoadAliasMap(v)
		if cf.asJSON {
			return writeJSON(stdout, amap)
		}
		if len(amap) == 0 {
			fmt.Fprintln(stdout, "No alias groups configured. Add one via: lbm alias add \"hy4,混元,混元4\"")
			return nil
		}
		// Deduplicate symmetric groups for clean printing
		seenGroup := make(map[string]bool)
		var lines []string
		for _, g := range amap {
			cp := append([]string(nil), g...)
			sort.Strings(cp)
			sig := strings.ToLower(strings.Join(cp, "|"))
			if seenGroup[sig] {
				continue
			}
			seenGroup[sig] = true
			lines = append(lines, strings.Join(g, " = "))
		}
		sort.Strings(lines)
		fmt.Fprintf(stdout, "Active alias groups (%d):\n", len(lines))
		for _, l := range lines {
			fmt.Fprintf(stdout, "  - %s\n", l)
		}
		return nil

	case "add":
		fs := flag.NewFlagSet("alias add", flag.ContinueOnError)
		var cf commonFlags
		var userWide bool
		bindCommonFlags(fs, &cf)
		fs.BoolVar(&userWide, "user", false, "Store in user-wide ~/.lbm/aliases.yaml (applies to all vaults)")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: lbm alias add \"term1,term2,term3\" [--user]")
		}
		var terms []string
		for _, arg := range fs.Args() {
			terms = append(terms, splitCSV(arg)...)
		}
		var v *vault.Vault
		if !userWide {
			var err error
			v, err = resolveFromCommon(cf)
			if err != nil {
				// Fall back to user-wide aliases.yaml when outside a vault
				v = nil
			}
		}
		path, group, err := vault.AddAliasGroup(v, terms)
		if err != nil {
			return err
		}
		if cf.asJSON {
			return writeJSON(stdout, map[string]any{"path": path, "group": group})
		}
		fmt.Fprintf(stdout, "Saved alias group [%s] -> %s\n", strings.Join(group, " = "), path)
		return nil

	case "remove":
		fs := flag.NewFlagSet("alias remove", flag.ContinueOnError)
		var cf commonFlags
		var userWide bool
		bindCommonFlags(fs, &cf)
		fs.BoolVar(&userWide, "user", false, "Remove from user-wide ~/.lbm/aliases.yaml")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: lbm alias remove <term> [--user]")
		}
		var v *vault.Vault
		if !userWide {
			v, _ = resolveFromCommon(cf)
		}
		path, removed, err := vault.RemoveAliasTerm(v, fs.Arg(0))
		if err != nil {
			return err
		}
		if !removed {
			fmt.Fprintf(stdout, "Term %q not found in %s\n", fs.Arg(0), path)
			return nil
		}
		fmt.Fprintf(stdout, "Removed %q from %s\n", fs.Arg(0), path)
		return nil

	default:
		return fmt.Errorf("unknown alias subcommand %q (expected list | add | remove)", sub)
	}
}

// ---------- digest (conversation-to-knowledge consolidation package) ----------

type digestState struct {
	LastDigestTS int64  `json:"last_digest_ts"`
	UpdatedAt    string `json:"updated_at"`
}

func loadDigestState(vaultDir string) digestState {
	p := filepath.Join(vaultDir, ".cache", "digest_state.json")
	data, err := os.ReadFile(p)
	if err != nil {
		return digestState{}
	}
	var st digestState
	_ = json.Unmarshal(data, &st)
	return st
}

func saveDigestState(vaultDir string, st digestState) error {
	cacheDir := filepath.Join(vaultDir, ".cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return err
	}
	st.UpdatedAt = model.NowRFC3339()
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cacheDir, "digest_state.json"), data, 0o644)
}

func parseSinceSpec(spec string) (int64, error) {
	spec = strings.TrimSpace(strings.ToLower(spec))
	if spec == "" {
		return 0, nil
	}
	if strings.HasSuffix(spec, "d") {
		days, err := strconv.Atoi(strings.TrimSuffix(spec, "d"))
		if err == nil && days >= 0 {
			return time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix(), nil
		}
	}
	if strings.HasSuffix(spec, "h") {
		hours, err := strconv.Atoi(strings.TrimSuffix(spec, "h"))
		if err == nil && hours >= 0 {
			return time.Now().Add(-time.Duration(hours) * time.Hour).Unix(), nil
		}
	}
	if t, err := time.Parse("2006-01-02", spec); err == nil {
		return t.Unix(), nil
	}
	return 0, fmt.Errorf("invalid --since value %q (use e.g. 7d, 24h, or YYYY-MM-DD)", spec)
}

type digestSession struct {
	SessionID string             `json:"session_id"`
	Date      string             `json:"date"`
	Count     int                `json:"count"`
	Items     []index.SearchHit  `json:"items"`
}

func cmdDigest(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("digest", flag.ContinueOnError)
	var cf commonFlags
	var sinceSpec, ns string
	var limit int
	var markDone, includeAll bool
	bindCommonFlags(fs, &cf)
	fs.StringVar(&sinceSpec, "since", "", "Window start (e.g. 7d, 24h, 2026-11-25; defaults to last watermark or 7d)")
	fs.StringVar(&ns, "ns", "chat", "Namespace drawer to digest (default: chat)")
	fs.IntVar(&limit, "limit", 120, "Maximum records to include")
	fs.BoolVar(&markDone, "mark-done", false, "Advance the digest watermark to now without printing items")
	fs.BoolVar(&includeAll, "all", false, "Ignore previous digest watermark")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	cleanNS, err := vault.NormalizeNamespace(ns, "")
	if err != nil {
		return err
	}
	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}

	if markDone {
		now := model.NowUnix()
		if err := saveDigestState(v.RootDir, digestState{LastDigestTS: now}); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Marked digest watermark for %q -> %s\n", v.Config.Name, time.Unix(now, 0).Format("2006-01-02 15:04:05"))
		return nil
	}

	var sinceTS int64
	if sinceSpec != "" {
		sinceTS, err = parseSinceSpec(sinceSpec)
		if err != nil {
			return err
		}
	} else if !includeAll {
		st := loadDigestState(v.RootDir)
		if st.LastDigestTS > 0 {
			sinceTS = st.LastDigestTS + 1
		} else {
			sinceTS = time.Now().Add(-7 * 24 * time.Hour).Unix()
		}
	}

	res, err := index.Search(v, index.SearchOptions{
		Namespace: cleanNS,
		SinceTS:   sinceTS,
		Limit:     limit,
		Clustered: false,
	})
	if err != nil {
		return err
	}

	// Group chronologically by session_id
	sesMap := make(map[string]*digestSession)
	var sesKeys []string
	// Reverse hits (Search returns newest first) so sessions read chronologically
	hits := append([]index.SearchHit(nil), res.Hits...)
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].TS != hits[j].TS {
			return hits[i].TS < hits[j].TS
		}
		return hits[i].Seq < hits[j].Seq
	})

	for _, h := range hits {
		sid := h.SessionID
		if sid == "" {
			sid = "misc"
		}
		ds, ok := sesMap[sid]
		if !ok {
			dateStr := "undated"
			if h.TS > 0 {
				dateStr = time.Unix(h.TS, 0).Format("2006-01-02")
			}
			ds = &digestSession{SessionID: sid, Date: dateStr}
			sesMap[sid] = ds
			sesKeys = append(sesKeys, sid)
		}
		ds.Items = append(ds.Items, h)
		ds.Count++
	}

	var sessions []digestSession
	for _, k := range sesKeys {
		sessions = append(sessions, *sesMap[k])
	}

	hotChats := index.ListHotChatCandidates(v, 2, 5)

	if cf.asJSON {
		return writeJSON(stdout, map[string]any{
			"vault":               v.Config.Name,
			"namespace":           cleanNS,
			"since_ts":            sinceTS,
			"total":               len(hits),
			"sessions":            sessions,
			"hot_chat_candidates": hotChats,
		})
	}

	if len(hits) == 0 && len(hotChats) == 0 {
		fmt.Fprintf(stdout, "No undigested records in %q (%s) since %s.\n",
			v.Config.Name, cleanNS, time.Unix(sinceTS, 0).Format("2006-01-02 15:04"))
		return nil
	}

	fmt.Fprintf(stdout, "=== LBM DIGEST PACKAGE: %s (ns=%s, %d records across %d session(s)) ===\n",
		v.Config.Name, cleanNS, len(hits), len(sessions))
	fmt.Fprintln(stdout, "Suggested AI consolidation actions after reading:")
	fmt.Fprintln(stdout, "  1. Durable rules/preferences  -> `lbm pin add --file 00-rules.md \"...\"`")
	fmt.Fprintln(stdout, "  2. Reusable findings/decisions -> `lbm ingest --ns notes --note \"...\" [--supersedes <old_ref>]`")
	fmt.Fprintln(stdout, "  3. Outdated/misplaced items    -> `lbm forget <ref_id>` or `lbm move <ref_id> --to <vault>/<ns>`")
	fmt.Fprintln(stdout, "  4. Finish & advance watermark  -> `lbm digest --mark-done`")

	if len(hotChats) > 0 {
		fmt.Fprintln(stdout, "\n## Frequently Recalled Chats (consider promoting to `notes` or `pins`)")
		for _, hc := range hotChats {
			d := "undated"
			if hc.TS > 0 {
				d = time.Unix(hc.TS, 0).Format("2006-01-02")
			}
			fmt.Fprintf(stdout, "- [★%dx | %s | %s] (%s) %s\n", hc.RecallCount, hc.RefID, d, hc.SessionID, hc.Preview)
		}
	}

	for i, s := range sessions {
		fmt.Fprintf(stdout, "\n## Session %d: %s (%s, %d items)\n", i+1, s.SessionID, s.Date, s.Count)
		for _, h := range s.Items {
			tsStr := ""
			if h.TS > 0 {
				tsStr = time.Unix(h.TS, 0).Format("01-02 15:04")
			}
			sp := h.Speakers
			if sp == "" {
				sp = h.SourceType
			}
			text := h.Preview
			if text == "" {
				text = h.Summary
			}
			fmt.Fprintf(stdout, "- [%s | %s | %s] %s\n", h.RefID, tsStr, sp, text)
		}
	}
	return nil
}
