package cli

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/pack"
	"github.com/lossless-block-memory/lbm/internal/vault"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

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
	project := fs.String("project", "", "Exact project tag")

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

	if err := checkProjectFlag(fs); err != nil {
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
		assetTags, err := withProjectTag(splitCSV(tags), *project)
		if err != nil {
			return err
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
			Tags:          assetTags,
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
			if !utf8.Valid(line) {
				return fmt.Errorf("jsonl line %d: invalid UTF-8", lineNo)
			}
			// Older clients sent type/session instead of source_type/session_id.
			var input struct {
				model.Record
				Type    string `json:"type"`
				Session string `json:"session"`
			}
			if err := json.Unmarshal(line, &input); err != nil {
				return fmt.Errorf("jsonl line %d: %w", lineNo, err)
			}
			rec := input.Record
			if rec.SourceType == "" {
				rec.SourceType = input.Type
			}
			if rec.SessionID == "" {
				rec.SessionID = input.Session
			}
			if rec.SessionID == "" {
				rec.SessionID = sessionID
			}
			for _, tag := range splitCSV(tags) {
				if !slices.Contains(rec.Tags, tag) {
					rec.Tags = append(rec.Tags, tag)
				}
			}
			cleaned, err := checkSecretGuard(rec.Content, allowSecret, redact)
			if err != nil {
				return fmt.Errorf("jsonl line %d: %w", lineNo, err)
			}
			rec.Content = cleaned
			rec.ContentSHA256 = "" // Recompute after redaction. Empty placeholders must stay distinct.
			if rec.RefID == "" {
				var id [16]byte
				if _, err := rand.Read(id[:]); err != nil {
					return err
				}
				rec.RefID = fmt.Sprintf("c_%x", id)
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
			// A document revision has its own neighbor range. Stable per-chunk
			// references make replay idempotent without removing earlier revisions.
			revision := pack.ComputeContentSHA256(fmt.Sprintf("%q/%q/%q/%q/%d/%s", sid, relPath, nsFlag, sourceType, chunkBytes, pack.ComputeContentSHA256(cleaned)))
			if *project != "" {
				revision = pack.ComputeContentSHA256(revision + "@" + *project)
			}
			sid += "@" + revision[:24]
			chunks := splitTextChunks(cleaned, chunkBytes)
			for idx, ch := range chunks {
				recs = append(recs, model.Record{
					RefID:         fmt.Sprintf("c_%s_%06d", revision[:32], idx+1),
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
		merged, err := withProjectTag(recs[i].Tags, *project)
		if err != nil {
			return err
		}
		recs[i].Tags = merged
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

	var sealRes pack.SealResult
	var syncStats index.RebuildStats
	if len(toWrite) == 1 && !forceSeal && supersedesRefs == "" && replacedCount == 0 {
		sealRes, syncStats, err = index.AppendSingle(v, toWrite[0])
		if err != nil {
			return err
		}
	} else {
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
			if err := vault.AppendTombstones(v, tb); err != nil {
				return err
			}
		}
		sealRes, err = pack.Seal(v.RootDir, v.Config, forceSeal)
		if err != nil {
			return err
		}
		syncStats, err = index.Rebuild(v)
		if err != nil {
			return err
		}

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
		for len(line) > maxBytes {
			cut := maxBytes
			for cut > 0 && !utf8.RuneStart(line[cut]) {
				cut--
			}
			// A single rune may require more bytes than the requested limit.
			if cut == 0 {
				_, cut = utf8.DecodeRuneInString(line)
			}
			chunks = append(chunks, textChunk{lineNo, lineNo, line[:cut]})
			line = line[cut:]
		}
		if line == "" && len(lines[i]) > maxBytes {
			startLine = lineNo + 1
			continue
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
	if _, _, err := index.AppendSingle(v, rec); err != nil {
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

func withProjectTag(tags []string, project string) ([]string, error) {
	projectID := project
	for _, tag := range tags {
		if strings.Contains(tag, ",project:") {
			return nil, fmt.Errorf("ambiguous project tag")
		}
		if strings.HasPrefix(tag, "project:") {
			id := strings.TrimPrefix(tag, "project:")
			if id == "" || strings.ContainsAny(id, ",\r\n") || strings.TrimSpace(id) != id || (projectID != "" && projectID != id) {
				return nil, fmt.Errorf("invalid or conflicting project tag")
			}
			projectID = id
		}
	}
	if project != "" && !slices.Contains(tags, "project:"+project) {
		tags = append(tags, "project:"+project)
	}
	return tags, nil
}
