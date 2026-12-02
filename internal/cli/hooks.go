package cli

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lossless-block-memory/lbm/internal/guard"
	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/pack"
	"github.com/lossless-block-memory/lbm/internal/tokenizer"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

// Antigravity hook stdin payload (camelCase per hooks.md contract)
type agyHookInput struct {
	ConversationID        string   `json:"conversationId"`
	WorkspacePaths        []string `json:"workspacePaths"`
	TranscriptPath        string   `json:"transcriptPath"`
	ArtifactDirectoryPath string   `json:"artifactDirectoryPath"`
	ModelName             string   `json:"modelName"`
	LastUserInput         string   `json:"lastUserInput"`
	HookEventName         string   `json:"hookEventName"`
	CWD                   string   `json:"cwd"`
	InvocationNum         int      `json:"invocationNum"`
	ContinuationActive    bool     `json:"continuationActive"`
	ToolCall              *struct {
		ID   string         `json:"id"`
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"toolCall,omitempty"`
}

type agyInjectStep struct {
	SystemMessage *struct {
		SystemMessage string `json:"systemMessage"`
	} `json:"systemMessage,omitempty"`
}

type hookConvState struct {
	LastUserInput    string `json:"last_user_input,omitempty"`
	TranscriptOffset int64  `json:"transcript_offset,omitempty"`
	TranscriptSeq    int    `json:"transcript_seq,omitempty"`
}

type hookStateStore struct {
	Conversations map[string]*hookConvState `json:"conversations"`
}

func loadHookState(vaultDir string) hookStateStore {
	p := filepath.Join(vaultDir, ".cache", "hook_state.json")
	data, err := os.ReadFile(p)
	if err != nil {
		return hookStateStore{Conversations: make(map[string]*hookConvState)}
	}
	var st hookStateStore
	if err := json.Unmarshal(data, &st); err != nil || st.Conversations == nil {
		return hookStateStore{Conversations: make(map[string]*hookConvState)}
	}
	return st
}

func saveHookState(vaultDir string, st hookStateStore) {
	cacheDir := filepath.Join(vaultDir, ".cache")
	_ = os.MkdirAll(cacheDir, 0o755)
	p := filepath.Join(cacheDir, "hook_state.json")
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err == nil {
		_ = os.Rename(tmp, p)
	}
}

func resolveVaultForHook(explicitVault string, in agyHookInput) (*vault.Vault, error) {
	if explicitVault != "" {
		return vault.ResolveVault(explicitVault, "", "")
	}
	if in.CWD != "" {
		if v, err := vault.FindProject(in.CWD); err == nil {
			return v, nil
		}
	}
	for _, wp := range in.WorkspacePaths {
		if wp == "" {
			continue
		}
		if v, err := vault.FindProject(wp); err == nil {
			return v, nil
		}
	}
	// Fallback to Global Brain if initialized
	gv, err := vault.OpenGlobal()
	if err == nil && gv != nil {
		return gv, nil
	}
	return nil, os.ErrNotExist
}

// cmdHook dispatches agent lifecycle hook handlers:
//   - lbm hook antigravity <SessionStart|PreInvocation|PreToolUse|Stop>
//   - lbm hook codex       <SessionStart|UserPromptSubmit|PreToolUse|PreCompact|Stop>
//   - lbm hook claude      <SessionStart|UserPromptSubmit|PreToolUse|PreCompact|Stop>
func cmdHook(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: lbm hook <antigravity|codex|claude> <event> [flags]")
	}
	client := strings.ToLower(args[0])
	event := args[1]
	rest := args[2:]

	switch client {
	case "antigravity":
		return cmdHookAntigravity(event, rest, stdin, stdout)
	case "codex", "claude":
		return cmdHookClaudeCodex(client, event, rest, stdin, stdout)
	default:
		return fmt.Errorf("unsupported hook client %q (supported: antigravity, codex, claude)", client)
	}
}

func cmdHookAntigravity(event string, rest []string, stdin io.Reader, stdout io.Writer) error {

	fs := flag.NewFlagSet("hook antigravity", flag.ContinueOnError)
	var explicitVault string
	var projectOnly bool
	var threshold int
	var lbmBin string
	var disableArchive bool
	fs.StringVar(&explicitVault, "vault", "", "Explicit vault path")
	fs.BoolVar(&projectOnly, "project-only", false, "Exclude Global Brain in SessionStart brief")
	fs.IntVar(&threshold, "threshold", 4096, "Byte threshold for PreToolUse auto-stash wrapping")
	fs.StringVar(&lbmBin, "lbm-bin", "", "Path to lbm binary used when rewriting PreToolUse commands")
	fs.BoolVar(&disableArchive, "no-archive", false, "Disable Stop transcript auto-archiving")
	if err := parseFlagsFlexible(fs, rest); err != nil {
		return err
	}

	rawIn, err := io.ReadAll(stdin)
	if err != nil {
		return writeJSON(stdout, map[string]any{})
	}
	var in agyHookInput
	if len(bytes.TrimSpace(rawIn)) > 0 {
		_ = json.Unmarshal(rawIn, &in)
	}
	if event == "" {
		event = in.HookEventName
	}

	v, err := resolveVaultForHook(explicitVault, in)
	if err != nil || v == nil {
		// Graceful no-op when no vault exists in this workspace (never disrupt non-lbm projects!)
		if strings.EqualFold(event, "PreToolUse") {
			return writeJSON(stdout, map[string]any{"decision": "allow"})
		}
		return writeJSON(stdout, map[string]any{})
	}

	switch strings.ToLower(event) {
	case "sessionstart":
		return handleAgySessionStart(v, projectOnly, stdout)
	case "preinvocation":
		return handleAgyPreInvocation(v, in, projectOnly, stdout)
	case "pretooluse":
		return handleAgyPreToolUse(v, in, threshold, lbmBin, stdout)
	case "stop":
		if disableArchive {
			return writeJSON(stdout, map[string]any{})
		}
		return handleAgyStop(v, in, stdout)
	default:
		return writeJSON(stdout, map[string]any{})
	}
}

// 1. SessionStart: silently inject `lbm brief` once per conversation
func handleAgySessionStart(v *vault.Vault, projectOnly bool, stdout io.Writer) error {
	var buf bytes.Buffer
	briefArgs := []string{"--vault", v.RootDir}
	if projectOnly {
		briefArgs = append(briefArgs, "--project-only")
	}
	if err := cmdBrief(briefArgs, &buf); err != nil {
		return writeJSON(stdout, map[string]any{})
	}
	msg := strings.TrimSpace(buf.String())
	if msg == "" {
		return writeJSON(stdout, map[string]any{})
	}
	resp := map[string]any{
		"injectSteps": []agyInjectStep{
			{
				SystemMessage: &struct {
					SystemMessage string `json:"systemMessage"`
				}{
					SystemMessage: "[LBM Auto-Brief — SessionStart]\n" + msg,
				},
			},
		},
	}
	return writeJSON(stdout, resp)
}

// 2. PreInvocation: deduplicated <5ms auto-search on new lastUserInput, whispers compact ref_id clues if hit
func handleAgyPreInvocation(v *vault.Vault, in agyHookInput, projectOnly bool, stdout io.Writer) error {
	prompt := strings.TrimSpace(in.LastUserInput)
	if len([]rune(prompt)) < 4 {
		return writeJSON(stdout, map[string]any{})
	}

	convID := in.ConversationID
	if convID == "" {
		convID = "default"
	}

	st := loadHookState(v.RootDir)
	cs, ok := st.Conversations[convID]
	if !ok {
		cs = &hookConvState{}
		st.Conversations[convID] = cs
	}
	// Deduplicate across multi-tool loops within the same user turn!
	if cs.LastUserInput == prompt {
		return writeJSON(stdout, map[string]any{})
	}
	cs.LastUserInput = prompt
	saveHookState(v.RootDir, st)

	// Enrich short/pronoun follow-ups ("上次那个方案", "之前那个") with current workspace folder name
	effectivePrompt := enrichShortPromptWithCWD(prompt, in.CWD)

	// Search project vault (and all mounted vaults if inherited), excluding noisy `stash` logs,
	// expanding aliases.yaml synonyms, deduplicating identical content, and stamping [YYYY-MM-DD] dates!
	var lines []string
	seenContent := make(map[string]bool)
	searchAndFilter := func(target *vault.Vault, scopeTag string) {
		aliases := vault.LoadAliasMap(target)
		ftsOR, qToks := tokenizer.BuildAutoRecallQueryWithAliases(effectivePrompt, aliases)
		if ftsOR == "" || len(qToks) == 0 {
			return
		}
		res, err := index.Search(target, index.SearchOptions{
			RawFTSQuery:       ftsOR,
			ExcludeNamespaces: []string{vault.NSStash},
			Limit:             10,
			Clustered:         false,
		})
		if err != nil || len(res.Hits) == 0 {
			return
		}
		minMatches := 2
		if len(qToks) == 1 {
			minMatches = 1
		}
		added := 0
		for _, h := range res.Hits {
			// Deduplicate identical historical content across vaults/copies
			dedupKey := h.ContentSHA256
			if dedupKey == "" {
				dedupKey = strings.TrimSpace(h.Preview)
			}
			if dedupKey != "" {
				if seenContent[dedupKey] {
					continue
				}
			}
			hay := tokenizer.Normalize(strings.Join([]string{h.SourcePath, h.Speakers, h.Tags, h.Summary, h.Preview}, " "))
			matched := 0
			for _, tk := range qToks {
				if strings.Contains(hay, tk) {
					matched++
				}
			}
			// Require slightly stronger match for raw chat noise when prompt has >= 3 tokens
			req := minMatches
			if h.Namespace == vault.NSChat && len(qToks) >= 4 && req < 2 {
				req = 2
			}
			if matched < req {
				continue
			}
			if dedupKey != "" {
				seenContent[dedupKey] = true
			}
			dateLabel := "undated"
			if h.TS > 0 {
				dateLabel = time.Unix(h.TS, 0).Format("2006-01-02")
			}
			snip := h.Summary
			if snip == "" {
				snip = h.Preview
			}
			nsLabel := h.Namespace
			if nsLabel == "" {
				nsLabel = h.SourceType
			}
			lines = append(lines, fmt.Sprintf("- [%s/%s:%s | %s] (%s) %s", scopeTag, nsLabel, h.RefID, dateLabel, h.SessionID, snip))
			added++
			if added >= 4 {
				break
			}
		}
	}

	seenVault := make(map[string]bool)
	runSearch := func(target *vault.Vault, scopeTag string) {
		if target == nil {
			return
		}
		key := strings.ToLower(filepath.Clean(target.RootDir))
		if seenVault[key] {
			return
		}
		seenVault[key] = true
		searchAndFilter(target, scopeTag)
	}

	runSearch(v, v.Scope)
	if !projectOnly && (v.Scope == "global" || v.Config.InheritGlobal) {
		for _, nv := range vault.OpenMountedVaults() {
			runSearch(nv.Vault, nv.Alias)
		}
	}

	if len(lines) == 0 {
		return writeJSON(stdout, map[string]any{})
	}

	hint := "[LBM Auto-Recall] Matching archived memories found for the user's message:\n" +
		strings.Join(lines, "\n") +
		"\nIf relevant, run `lbm recall <ref_id> --around 3` (add `--scope global` for global items) to fetch verbatim context."

	return writeJSON(stdout, map[string]any{
		"injectSteps": []agyInjectStep{
			{
				SystemMessage: &struct {
					SystemMessage string `json:"systemMessage"`
				}{
					SystemMessage: hint,
				},
			},
		},
	})
}

// 3. PreToolUse: safely wraps run_command with `lbm wrap --b64 ...` so outputs > threshold auto-stash
func handleAgyPreToolUse(v *vault.Vault, in agyHookInput, threshold int, lbmBin string, stdout io.Writer) error {
	allow := map[string]any{"decision": "allow"}
	if in.ToolCall == nil || !strings.EqualFold(in.ToolCall.Name, "run_command") {
		return writeJSON(stdout, allow)
	}
	cmdLine, _ := in.ToolCall.Args["CommandLine"].(string)
	cmdLine = strings.TrimSpace(cmdLine)
	if cmdLine == "" {
		return writeJSON(stdout, allow)
	}
	// Never wrap background daemons
	if isDaemon, ok := in.ToolCall.Args["IsDaemon"].(bool); ok && isDaemon {
		return writeJSON(stdout, allow)
	}
	// Skip lbm itself to avoid recursion, and skip trivial tiny commands
	if shouldSkipWrap(cmdLine) {
		return writeJSON(stdout, allow)
	}

	bin := lbmBin
	if bin == "" {
		if exe, err := os.Executable(); err == nil && exe != "" {
			bin = exe
		} else {
			bin = "lbm"
		}
	}
	if threshold <= 0 {
		threshold = 4096
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(cmdLine))

	// Use PowerShell call operator `&` on Windows, quoted path on Unix
	var wrapped string
	if strings.HasSuffix(strings.ToLower(bin), ".exe") || strings.Contains(bin, `\`) {
		wrapped = fmt.Sprintf(`& '%s' wrap --vault '%s' --threshold %d --b64 %s`,
			strings.ReplaceAll(bin, `'`, `''`),
			strings.ReplaceAll(v.RootDir, `'`, `''`),
			threshold, encoded)
	} else {
		wrapped = fmt.Sprintf(`'%s' wrap --vault '%s' --threshold %d --b64 %s`,
			strings.ReplaceAll(bin, `'`, `'\''`),
			strings.ReplaceAll(v.RootDir, `'`, `'\''`),
			threshold, encoded)
	}

	return writeJSON(stdout, map[string]any{
		"decision": "allow",
		"overwrite": map[string]any{
			"CommandLine": wrapped,
		},
	})
}

func shouldSkipWrap(cmdLine string) bool {
	lower := strings.ToLower(strings.TrimSpace(cmdLine))
	// Avoid recursing on lbm invocations
	if strings.Contains(lower, "lbm.exe") || strings.HasPrefix(lower, "lbm ") || strings.Contains(lower, "/lbm ") || strings.Contains(lower, `\lbm `) || strings.Contains(lower, "| lbm ") {
		return true
	}
	trivial := []string{"pwd", "cd ", "clear", "cls", "exit", "echo ", "git status", "git branch", "go version"}
	for _, p := range trivial {
		if lower == strings.TrimSpace(p) || strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

// 4. Stop: incrementally archives new USER_INPUT and PLANNER_RESPONSE turns from transcriptPath (~5ms)
func handleAgyStop(v *vault.Vault, in agyHookInput, stdout io.Writer) error {
	noop := map[string]any{}
	if in.TranscriptPath == "" {
		return writeJSON(stdout, noop)
	}
	info, err := os.Stat(in.TranscriptPath)
	if err != nil || info.Size() == 0 {
		return writeJSON(stdout, noop)
	}

	convID := in.ConversationID
	if convID == "" {
		convID = filepath.Base(filepath.Dir(in.TranscriptPath))
	}

	st := loadHookState(v.RootDir)
	cs, ok := st.Conversations[convID]
	if !ok {
		cs = &hookConvState{}
		st.Conversations[convID] = cs
	}
	if info.Size() <= cs.TranscriptOffset {
		return writeJSON(stdout, noop)
	}

	f, err := os.Open(in.TranscriptPath)
	if err != nil {
		return writeJSON(stdout, noop)
	}
	defer f.Close()

	if cs.TranscriptOffset > 0 {
		if _, err := f.Seek(cs.TranscriptOffset, io.SeekStart); err != nil {
			return writeJSON(stdout, noop)
		}
	}

	type transcriptStep struct {
		Type    string `json:"type"`
		Source  string `json:"source"`
		Content string `json:"content"`
	}

	var newRecs []model.Record
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	now := model.NowUnix()

	for scanner.Scan() {
		rawLine := scanner.Bytes()
		trimmed := bytes.TrimSpace(rawLine)
		if len(trimmed) == 0 {
			continue
		}
		var step transcriptStep
		if err := json.Unmarshal(trimmed, &step); err != nil {
			continue
		}
		var speaker string
		switch step.Type {
		case "USER_INPUT":
			speaker = "user"
		case "PLANNER_RESPONSE":
			speaker = "assistant"
		default:
			continue
		}
		text := cleanTranscriptContent(step.Content)
		if text == "" {
			continue
		}
		safeText, _ := guard.Redact(text)
		cs.TranscriptSeq++
		sha := pack.ComputeContentSHA256(safeText)
		detRef := deterministicTranscriptRefID("agy", convID, speaker, sha)
		newRecs = append(newRecs, model.Record{
			RefID:         detRef,
			Namespace:     vault.NSChat,
			TS:            now,
			SourceType:    "chat",
			SourcePath:    "transcript/" + convID,
			Locator:       fmt.Sprintf("turn-%d", cs.TranscriptSeq),
			ExtractMethod: "native",
			ExtractConf:   1.0,
			Status:        "ok",
			SessionID:     "agy_" + shortConvID(convID),
			Seq:           cs.TranscriptSeq,
			Speakers:      []string{speaker},
			Tags:          []string{"antigravity", "auto-archive"},
			Content:       safeText,
			ContentSHA256: sha,
		})
	}

	cs.TranscriptOffset = info.Size()
	saveHookState(v.RootDir, st)

	if len(newRecs) == 0 {
		return writeJSON(stdout, noop)
	}

	// Route turns deterministically by cwd + industry terminology keywords when not inside an explicit project vault
	if v.Scope == "project" {
		appendArchivedChatBatch(v, newRecs)
		return writeJSON(stdout, noop)
	}

	// Check if cwd matches a hard route first; otherwise route each turn by terminology keywords!
	if _, routedByCWD, _ := vault.MatchRouteVault(in.CWD, ""); routedByCWD != nil {
		appendArchivedChatBatch(routedByCWD, newRecs)
		return writeJSON(stdout, noop)
	}

	// Group turns by keyword-routed vault (defaults to v)
	byTarget := make(map[string]*vault.Vault)
	recsByTarget := make(map[string][]model.Record)
	var targetKeys []string
	for _, rec := range newRecs {
		target := v
		if _, rv, _ := vault.MatchRouteVault("", rec.Content); rv != nil {
			target = rv
		}
		key := strings.ToLower(filepath.Clean(target.RootDir))
		if _, ok := byTarget[key]; !ok {
			byTarget[key] = target
			targetKeys = append(targetKeys, key)
		}
		recsByTarget[key] = append(recsByTarget[key], rec)
	}
	for _, key := range targetKeys {
		appendArchivedChatBatch(byTarget[key], recsByTarget[key])
	}

	return writeJSON(stdout, noop)
}

func appendArchivedChatBatch(target *vault.Vault, recs []model.Record) {
	filtered := filterNewTranscriptRecords(target, recs)
	if len(filtered) == 0 {
		return
	}
	hotPath := pack.HotFilePathNS(target.RootDir, vault.NSChat, target.Config.DeviceID)
	startIdx := pack.CountHotLines(hotPath)
	if _, err := pack.AppendHot(target.RootDir, target.Config.DeviceID, filtered); err == nil {
		hotRel := filepath.ToSlash(filepath.Join("hot", filepath.Base(hotPath)))
		sealRes, _ := pack.Seal(target.RootDir, target.Config, false)
		if len(sealRes.CreatedPacks) > 0 {
			_, _ = index.Rebuild(target)
		} else {
			_ = index.AppendHotRecords(target, hotRel, startIdx, filtered)
		}
	}
}

func shortConvID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

// enrichShortPromptWithCWD appends the workspace folder name when a short prompt relies on
// anaphoric references ("上次", "那个", "之前", "that", "previous") so auto-recall stays relevant.
func enrichShortPromptWithCWD(prompt, cwd string) string {
	if cwd == "" {
		return prompt
	}
	needsCtx := len([]rune(prompt)) <= 14
	if !needsCtx {
		for _, cue := range []string{"上次", "那个", "之前那个", "刚才那个", "previous", "last time"} {
			if strings.Contains(strings.ToLower(prompt), cue) {
				needsCtx = true
				break
			}
		}
	}
	if !needsCtx {
		return prompt
	}
	base := filepath.Base(cwd)
	lowerBase := strings.ToLower(base)
	if base == "" || base == "." || base == "/" || lowerBase == "users" || lowerBase == "desktop" || lowerBase == "downloads" {
		return prompt
	}
	return prompt + " " + base
}

// deterministicTranscriptRefID derives a stable ref_id from (client, convID, speaker, contentSHA)
// so re-reading a transcript after .cache reset or folder migration never creates duplicate chat records.
func deterministicTranscriptRefID(client, convID, speaker, contentSHA string) string {
	key := fmt.Sprintf("%s|%s|%s|%s", client, convID, speaker, contentSHA)
	h := pack.ComputeContentSHA256(key)
	return fmt.Sprintf("c_%s_%s", shortConvID(convID), h[:10])
}

func filterNewTranscriptRecords(v *vault.Vault, recs []model.Record) []model.Record {
	if len(recs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(recs))
	for _, r := range recs {
		ids = append(ids, r.RefID)
	}
	existing, err := index.LookupExistingRefs(v, ids)
	if err != nil {
		return recs
	}
	seen := make(map[string]bool, len(recs))
	var out []model.Record
	for _, r := range recs {
		if seen[r.RefID] {
			continue
		}
		if _, exists := existing[r.RefID]; exists {
			continue
		}
		seen[r.RefID] = true
		out = append(out, r)
	}
	return out
}

// cleanTranscriptContent strips internal host metadata tags (e.g. <USER_REQUEST>, <ADDITIONAL_METADATA>)
// so archived chat records are crisp and readable.
func cleanTranscriptContent(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.Index(s, "<ADDITIONAL_METADATA>"); idx >= 0 {
		if end := strings.Index(s[idx:], "</ADDITIONAL_METADATA>"); end >= 0 {
			s = s[:idx] + s[idx+end+len("</ADDITIONAL_METADATA>"):]
		}
	}
	if idx := strings.Index(s, "<USER_SETTINGS_CHANGE>"); idx >= 0 {
		if end := strings.Index(s[idx:], "</USER_SETTINGS_CHANGE>"); end >= 0 {
			s = s[:idx] + s[idx+end+len("</USER_SETTINGS_CHANGE>"):]
		}
	}
	s = strings.ReplaceAll(s, "<USER_REQUEST>", "")
	s = strings.ReplaceAll(s, "</USER_REQUEST>", "")
	return strings.TrimSpace(s)
}

// ---------- install-hooks ----------

func cmdInstallHooks(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: lbm install-hooks <antigravity|codex|claude|opencode|all> [--global] [--dir <project>] [--portable] [--threshold 4096] [--no-archive] [--project-only]")
	}
	client := strings.ToLower(args[0])
	rest := args[1:]

	fs := flag.NewFlagSet("install-hooks", flag.ContinueOnError)
	var isGlobal, projectOnly, noArchive, portable bool
	var dir, lbmBin string
	var threshold int
	fs.BoolVar(&isGlobal, "global", false, "Install to user global config directory instead of project workspace")
	fs.StringVar(&dir, "dir", "", "Project workspace directory (default: current directory)")
	fs.StringVar(&lbmBin, "lbm-bin", "", "Explicit path/command to lbm executable")
	fs.BoolVar(&portable, "portable", false, "Use portable bare `lbm` command (recommended for Git-committed project hooks)")
	fs.IntVar(&threshold, "threshold", 4096, "Byte threshold for auto-stashing shell command outputs")
	fs.BoolVar(&projectOnly, "project-only", false, "Pass --project-only to brief/auto-recall hooks")
	fs.BoolVar(&noArchive, "no-archive", false, "Disable Stop transcript auto-archiving")
	if err := parseFlagsFlexible(fs, rest); err != nil {
		return err
	}

	opts := installHookOpts{
		isGlobal:    isGlobal,
		dir:         dir,
		lbmBin:      resolveInstallBin(lbmBin, portable),
		portable:    portable,
		threshold:   threshold,
		projectOnly: projectOnly,
		noArchive:   noArchive,
	}

	switch client {
	case "antigravity":
		return installHooksAntigravity(opts, stdout)
	case "codex":
		return installHooksCodexOrClaude("codex", opts, stdout)
	case "claude":
		return installHooksCodexOrClaude("claude", opts, stdout)
	case "opencode":
		return installHooksOpenCode(opts, stdout)
	case "all":
		if err := installHooksAntigravity(opts, stdout); err != nil {
			return err
		}
		if err := installHooksCodexOrClaude("codex", opts, stdout); err != nil {
			return err
		}
		if err := installHooksCodexOrClaude("claude", opts, stdout); err != nil {
			return err
		}
		return installHooksOpenCode(opts, stdout)
	default:
		return fmt.Errorf("unsupported client %q (supported: antigravity, codex, claude, opencode, all)", client)
	}
}

type installHookOpts struct {
	isGlobal    bool
	dir         string
	lbmBin      string
	portable    bool
	threshold   int
	projectOnly bool
	noArchive   bool
}

func installHooksAntigravity(opts installHookOpts, stdout io.Writer) error {
	var targetDir string
	if opts.isGlobal {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		targetDir = filepath.Join(home, ".gemini", "config")
	} else {
		baseDir, err := resolveProjectBaseDir(opts.dir)
		if err != nil {
			return err
		}
		targetDir = filepath.Join(baseDir, ".agents")
	}

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}
	hooksPath := filepath.Join(targetDir, "hooks.json")

	root := make(map[string]any)
	if existing, err := os.ReadFile(hooksPath); err == nil && len(bytes.TrimSpace(existing)) > 0 {
		_ = json.Unmarshal(existing, &root)
	}

	extraBrief := ""
	if opts.projectOnly {
		extraBrief = " --project-only"
	}
	extraStop := ""
	if opts.noArchive {
		extraStop = " --no-archive"
	}
	cmdPrefix := formatHookCmdPrefix(opts.lbmBin)

	lbmHookSpec := map[string]any{
		"enabled": true,
		"SessionStart": []map[string]any{
			{
				"type":    "command",
				"command": fmt.Sprintf(`%s hook antigravity SessionStart%s`, cmdPrefix, extraBrief),
				"timeout": 10,
			},
		},
		"PreInvocation": []map[string]any{
			{
				"type":    "command",
				"command": fmt.Sprintf(`%s hook antigravity PreInvocation%s`, cmdPrefix, extraBrief),
				"timeout": 10,
			},
		},
		"PreToolUse": []map[string]any{
			{
				"matcher": "run_command",
				"hooks": []map[string]any{
					{
						"type":    "command",
						"command": fmt.Sprintf(`%s hook antigravity PreToolUse --threshold %d`, cmdPrefix, opts.threshold),
						"timeout": 10,
					},
				},
			},
		},
		"Stop": []map[string]any{
			{
				"type":    "command",
				"command": fmt.Sprintf(`%s hook antigravity Stop%s`, cmdPrefix, extraStop),
				"timeout": 15,
			},
		},
	}

	root["lossless-block-memory"] = lbmHookSpec

	outBytes, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(hooksPath, append(outBytes, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "[antigravity] Installed lifecycle hooks -> %s (bin=%s)\n", hooksPath, opts.lbmBin)
	return nil
}
