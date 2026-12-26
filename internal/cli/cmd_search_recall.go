package cli

import (
	"flag"
	"fmt"
	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/vault"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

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
	project := fs.String("project", "", "Exact project label")
	history := fs.Bool("history", false, "Include inactive decision events")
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

	if err := checkProjectFlag(fs); err != nil {
		return err
	}
	if nsFlag != "" {
		cleanNS, err := vault.NormalizeNamespace(nsFlag, "")
		if err != nil {
			return err
		}
		nsFlag = cleanNS
	}

	opts := index.SearchOptions{Project: *project, History: *history,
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
	if h.Project != "" {
		meta += " | project=" + h.Project
	}
	if h.DecisionState != "" {
		meta += " | " + h.DecisionState + " | " + h.Source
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
