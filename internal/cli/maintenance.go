package cli

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/pack"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

// ---------- forget (reversible logical tombstone) ----------

func cmdForget(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("forget", flag.ContinueOnError)
	var cf commonFlags
	var ns, reason string
	bindCommonFlags(fs, &cf)
	fs.StringVar(&ns, "ns", "", "Forget all records in a fixed namespace drawer (chat|stash|notes|kb)")
	fs.StringVar(&reason, "reason", "", "Optional reason for audit trail")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}

	var events []vault.TombstoneEvent
	now := model.NowUnix()

	if ns != "" {
		cleanNS, err := vault.NormalizeNamespace(ns, "")
		if err != nil {
			return err
		}
		events = append(events, vault.TombstoneEvent{
			TS:        now,
			Op:        "forget_ns",
			Namespace: cleanNS,
			BeforeTS:  now,
			Reason:    reason,
		})
	}
	for _, ref := range fs.Args() {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		events = append(events, vault.TombstoneEvent{
			TS:     now,
			Op:     "forget",
			RefID:  ref,
			Reason: reason,
		})
	}
	if len(events) == 0 {
		return fmt.Errorf("usage: lbm forget <ref_id...> | --ns <chat|stash|notes|kb> [--reason '...']")
	}

	if err := vault.AppendTombstones(v, events); err != nil {
		return err
	}
	stats, err := index.Rebuild(v)
	if err != nil {
		return err
	}
	if cf.asJSON {
		return writeJSON(stdout, map[string]any{"forgotten": len(events), "index_ms": stats.DurationMs})
	}
	if ns != "" {
		fmt.Fprintf(stdout, "Logically forgotten namespace %q (reversible via `lbm restore --ns %s`; run `lbm compact --ns %s` to reclaim disk) | reindexed in %dms\n",
			ns, ns, ns, stats.DurationMs)
	} else {
		fmt.Fprintf(stdout, "Logically forgotten %d ref(s) (reversible via `lbm restore <ref_id>`) | reindexed in %dms\n",
			len(events), stats.DurationMs)
	}
	return nil
}

// ---------- restore (undo forget) ----------

func cmdRestore(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	var cf commonFlags
	var ns string
	bindCommonFlags(fs, &cf)
	fs.StringVar(&ns, "ns", "", "Restore a forgotten namespace drawer (chat|stash|notes|kb)")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}

	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}

	var events []vault.TombstoneEvent
	now := model.NowUnix()
	if ns != "" {
		cleanNS, err := vault.NormalizeNamespace(ns, "")
		if err != nil {
			return err
		}
		events = append(events, vault.TombstoneEvent{
			TS:        now,
			Op:        "restore_ns",
			Namespace: cleanNS,
		})
	}
	for _, ref := range fs.Args() {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		events = append(events, vault.TombstoneEvent{
			TS:    now,
			Op:    "restore",
			RefID: ref,
		})
	}
	if len(events) == 0 {
		return fmt.Errorf("usage: lbm restore <ref_id...> | --ns <chat|stash|notes|kb>")
	}

	if err := vault.AppendTombstones(v, events); err != nil {
		return err
	}
	stats, err := index.Rebuild(v)
	if err != nil {
		return err
	}
	if cf.asJSON {
		return writeJSON(stdout, map[string]any{"restored": len(events), "index_ms": stats.DurationMs})
	}
	fmt.Fprintf(stdout, "Restored %d tombstone(s) | reindexed in %dms\n", len(events), stats.DurationMs)
	return nil
}

// ---------- move (safely move records across namespaces or across mounted vaults) ----------

func cmdMove(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("move", flag.ContinueOnError)
	var cf commonFlags
	var toSpec string
	bindCommonFlags(fs, &cf)
	fs.StringVar(&toSpec, "to", "", "Destination: <ns> (same vault) or <vault>/<ns> (e.g. work/notes, life/chat)")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	if toSpec == "" || fs.NArg() == 0 {
		return fmt.Errorf("usage: lbm move <ref_id...> --to <ns | vault/ns>")
	}

	srcVault, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}

	var dstVault *vault.Vault
	var dstNS string
	if idx := strings.IndexByte(toSpec, '/'); idx > 0 {
		dstVaultAlias := strings.TrimSpace(toSpec[:idx])
		rawNS := strings.TrimSpace(toSpec[idx+1:])
		dstNS, err = vault.NormalizeNamespace(rawNS, "")
		if err != nil {
			return err
		}
		cwd, _ := os.Getwd()
		dstVault, err = vault.ResolveVault(dstVaultAlias, "", cwd)
		if err != nil {
			return fmt.Errorf("resolve destination vault %q: %w", dstVaultAlias, err)
		}
	} else {
		dstNS, err = vault.NormalizeNamespace(toSpec, "")
		if err != nil {
			return err
		}
		dstVault = srcVault
	}

	refIDs := fs.Args()
	recRes, err := index.Recall(srcVault, refIDs, 0, false)
	if err != nil {
		return err
	}

	var movedRecs []model.Record
	var tombstones []vault.TombstoneEvent
	now := model.NowUnix()
	sameVault := strings.EqualFold(filepath.Clean(srcVault.RootDir), filepath.Clean(dstVault.RootDir))

	for _, seg := range recRes.Segments {
		for _, it := range seg.Items {
			rec := model.Record{
				RefID:         it.RefID,
				Namespace:     dstNS,
				TS:            it.TS,
				SourceType:    it.SourceType,
				SourcePath:    it.SourcePath,
				Locator:       it.Locator,
				ExtractMethod: it.ExtractMethod,
				ExtractConf:   it.ExtractConf,
				Status:        it.Status,
				FailReason:    it.FailReason,
				SessionID:     it.SessionID,
				Seq:           it.Seq,
				Speakers:      it.Speakers,
				Tags:          it.Tags,
				Content:       it.Content,
				ContentSHA256: pack.ComputeContentSHA256(it.Content),
			}
			movedRecs = append(movedRecs, rec)
			if !sameVault {
				tombstones = append(tombstones, vault.TombstoneEvent{
					TS:     now,
					Op:     "forget",
					RefID:  it.RefID,
					Reason: "moved to " + toSpec,
				})
			}
		}
	}

	if len(movedRecs) == 0 {
		return fmt.Errorf("no matching records found to move")
	}

	if _, err := pack.AppendHot(dstVault.RootDir, dstVault.Config.DeviceID, movedRecs); err != nil {
		return err
	}
	if _, err := pack.Seal(dstVault.RootDir, dstVault.Config, false); err != nil {
		return err
	}
	if _, err := index.Rebuild(dstVault); err != nil {
		return err
	}
	if !sameVault && len(tombstones) > 0 {
		if err := vault.AppendTombstones(srcVault, tombstones); err != nil {
			return err
		}
		if _, err := index.Rebuild(srcVault); err != nil {
			return err
		}
	}

	if cf.asJSON {
		return writeJSON(stdout, map[string]any{"moved": len(movedRecs), "to": toSpec})
	}
	fmt.Fprintf(stdout, "Moved %d record(s) -> %s\n", len(movedRecs), toSpec)
	return nil
}

// ---------- compact (physical repack reclaiming tombstones & replaced versions) ----------

func cmdCompact(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("compact", flag.ContinueOnError)
	var cf commonFlags
	var ns, pruneStashSpec string
	var dedupContent bool
	bindCommonFlags(fs, &cf)
	fs.StringVar(&ns, "ns", "", "Compact only one namespace drawer (chat|stash|notes|kb); empty compacts all")
	fs.BoolVar(&dedupContent, "dedup-content", false, "Also deduplicate identical historical content (same ns+session+speakers+sha256, keeping latest ref_id)")
	fs.StringVar(&pruneStashSpec, "prune-stash", "", "Prune untouched (0-recall) stash records older than duration/date (e.g. 30d, 7d); recalled stashes are preserved")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	if ns != "" {
		cleanNS, err := vault.NormalizeNamespace(ns, "")
		if err != nil {
			return err
		}
		ns = cleanNS
	}
	var pruneCutoff int64
	if pruneStashSpec != "" {
		var err error
		pruneCutoff, err = parseSinceSpec(pruneStashSpec)
		if err != nil {
			return fmt.Errorf("invalid --prune-stash %q: %w", pruneStashSpec, err)
		}
	}

	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}
	tombstones, err := vault.LoadTombstones(v)
	if err != nil {
		return err
	}

	isDeleted := tombstones.IsDeleted
	if pruneCutoff > 0 {
		recallCounts,err := index.LoadRecallCounts(v)
 if err!=nil{return fmt.Errorf("cannot safely prune stash without recall counts: %w",err)}
		baseDeleted := isDeleted
		isDeleted = func(refID, recNS string, ts int64) bool {
			if baseDeleted(refID, recNS, ts) {
				return true
			}
			// Utility-aware eviction (MFlashKV analogue): only evict old stash entries that were NEVER recalled.
			if recNS == vault.NSStash && ts > 0 && ts < pruneCutoff && recallCounts[refID] == 0 {
				return true
			}
			return false
		}
	}

	res, err := pack.Compact(v.RootDir, v.Config, ns, dedupContent, isDeleted)
	if err != nil {
		return err
	}
	// Offline peers can still return old packs. Keep their deletion history.
	stats, err := index.Rebuild(v)
	if err != nil {
		return err
	}
	if cf.asJSON {
		return writeJSON(stdout, map[string]any{"compact": res, "index_ms": stats.DurationMs})
	}
	fmt.Fprintf(stdout, "Compacted %d pack(s) -> %d pack(s) | kept=%d dropped=%d | bytes %d -> %d | old packs saved in %s | reindexed in %dms\n",
		res.ScannedPacks, res.NewPacks, res.KeptRecords, res.DroppedRecords, res.OldBytes, res.NewBytes, res.TrashDir, stats.DurationMs)
	return nil
}

// ---------- doctor (full lossless block decompression + SHA256 integrity audit) ----------

func cmdDoctor(args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	var cf commonFlags
	var checkHooks bool
	bindCommonFlags(fs, &cf)
	fs.BoolVar(&checkHooks, "hooks", false, "Also inspect installed agent lifecycle hooks, slow log & probe recall latency")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return 2, err
	}
	v, err := resolveFromCommon(cf)
	if err != nil {
		return 1, err
	}
	rep, err := pack.Doctor(v.RootDir)
	if err != nil {
		return 1, err
	}
	var hookDiag *hookDoctorReport
	if checkHooks {
		hd := diagnoseHooks(v)
		hookDiag = &hd
	}
	if cf.asJSON {
		if hookDiag != nil {
			_ = writeJSON(stdout, map[string]any{"storage": rep, "hooks": hookDiag})
		} else {
			_ = writeJSON(stdout, rep)
		}
		if !rep.Healthy {
			return 1, nil
		}
		return 0, nil
	}
	status := "HEALTHY"
	if !rep.Healthy {
		status = "CORRUPT"
	}
	fmt.Fprintf(stdout, "=== LBM DOCTOR [%s]: %s ===\n", status, v.Config.Name)
	fmt.Fprintf(stdout, "Packs: %d | Blocks: %d | Hot files: %d | Records verified: %d | Hash mismatches: %d\n",
		rep.PacksChecked, rep.BlocksChecked, rep.HotFilesChecked, rep.RecordsChecked, rep.HashMismatches)
	if rep.PacksChecked > 24 {
		fmt.Fprintf(stdout, "[TIP] %d pack files detected; run `lbm compact` to merge fragmented packs.\n", rep.PacksChecked)
	}
	for _, iss := range rep.Issues {
		fmt.Fprintf(stdout, "  [ISSUE] %s\n", iss)
	}
	if hookDiag != nil {
		printHookDoctorReport(stdout, *hookDiag)
	}
	if !rep.Healthy {
		return 1, nil
	}
	return 0, nil
}

// ---------- export (lossless JSONL escape hatch & backup) ----------

func cmdExport(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	var cf commonFlags
	var ns, outPath string
	bindCommonFlags(fs, &cf)
	fs.StringVar(&ns, "ns", "", "Export only one namespace drawer (chat|stash|notes|kb)")
	fs.StringVar(&outPath, "o", "", "Output JSONL file path (defaults to stdout)")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	if ns != "" {
		cleanNS, err := vault.NormalizeNamespace(ns, "")
		if err != nil {
			return err
		}
		ns = cleanNS
	}
	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}
	tombstones, err := vault.LoadTombstones(v)
	if err != nil {
		return err
	}

	var w io.Writer = stdout
	if outPath != "" {
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			return err
		}
		f, err := os.Create(outPath)
		if err != nil {
			return err
		}
		defer f.Close()
		w = f
	}
	n, err := pack.Export(v.RootDir, ns, tombstones.IsDeleted, w)
	if err != nil {
		return err
	}
	if outPath != "" {
		fmt.Fprintf(stdout, "Exported %d live record(s) -> %s\n", n, outPath)
	}
	return nil
}

// ---------- grep (direct full-pack regex scan bypassing FTS5) ----------

func cmdGrep(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("grep", flag.ContinueOnError)
	var cf commonFlags
	var ns string
	var ignoreCase bool
	var limit int
	bindCommonFlags(fs, &cf)
	fs.StringVar(&ns, "ns", "", "Restrict grep to one namespace drawer (chat|stash|notes|kb)")
	fs.BoolVar(&ignoreCase, "i", true, "Case-insensitive regex (default true)")
	fs.IntVar(&limit, "limit", 50, "Maximum matches")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return fmt.Errorf("usage: lbm grep <regex> [--ns chat|stash|notes|kb] [-i]")
	}
	if ns != "" {
		cleanNS, err := vault.NormalizeNamespace(ns, "")
		if err != nil {
			return err
		}
		ns = cleanNS
	}
	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}
	tombstones, err := vault.LoadTombstones(v)
	if err != nil {
		return err
	}
	recs, err := pack.Grep(v.RootDir, strings.Join(fs.Args(), " "), ns, ignoreCase, tombstones.IsDeleted, limit)
	if err != nil {
		return err
	}
	if cf.asJSON {
		return writeJSON(stdout, recs)
	}
	fmt.Fprintf(stdout, "Direct grep matched %d record(s):\n", len(recs))
	for _, r := range recs {
		sum := r.Summary
		if sum == "" {
			sum = strings.Join(strings.Fields(r.Content), " ")
			if len([]rune(sum)) > 140 {
				sum = string([]rune(sum)[:140]) + "..."
			}
		}
		fmt.Fprintf(stdout, "  - [%s/%s] (%s) %s\n", r.Namespace, r.RefID, r.SourcePath, sum)
	}
	return nil
}
