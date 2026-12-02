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
	"os/exec"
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

// Claude Code & Codex CLI shared snake_case stdin hook payload
type claudeCodexHookInput struct {
	SessionID      string         `json:"session_id"`
	TranscriptPath string         `json:"transcript_path"`
	CWD            string         `json:"cwd"`
	HookEventName  string         `json:"hook_event_name"`
	EventType      string         `json:"event_type"`
	Prompt         string         `json:"prompt"`
	UserPrompt     string         `json:"user_prompt"`
	ToolName       string         `json:"tool_name"`
	ToolInput      map[string]any `json:"tool_input"`
}

func resolveInstallBin(explicit string, portable bool) string {
	if explicit != "" {
		return explicit
	}
	if portable {
		return "lbm"
	}
	// If lbm is already on PATH, prefer portable bare `lbm`!
	if _, err := exec.LookPath("lbm"); err == nil {
		return "lbm"
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return "lbm"
}

func formatHookCmdPrefix(bin string) string {
	if bin == "lbm" || (!strings.Contains(bin, " ") && !strings.Contains(bin, `\`) && !strings.Contains(bin, "/")) {
		return bin
	}
	return fmt.Sprintf(`"%s"`, bin)
}

func resolveProjectBaseDir(dir string) (string, error) {
	if dir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = cwd
	}
	return filepath.Abs(dir)
}

func resolveVaultFromCWD(explicitVault, cwd string) (*vault.Vault, error) {
	if explicitVault != "" {
		return vault.ResolveVault(explicitVault, "", "")
	}
	if cwd != "" {
		if v, err := vault.FindProject(cwd); err == nil {
			return v, nil
		}
	}
	if wd, err := os.Getwd(); err == nil {
		if v, err := vault.FindProject(wd); err == nil {
			return v, nil
		}
	}
	gv, err := vault.OpenGlobal()
	if err == nil && gv != nil {
		return gv, nil
	}
	return nil, os.ErrNotExist
}

// cmdHookClaudeCodex handles lifecycle events for both Codex CLI and Claude Code.
func cmdHookClaudeCodex(client, event string, rest []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("hook "+client, flag.ContinueOnError)
	var explicitVault, lbmBin string
	var projectOnly, disableArchive bool
	var threshold int
	fs.StringVar(&explicitVault, "vault", "", "Explicit vault path")
	fs.BoolVar(&projectOnly, "project-only", false, "Exclude Global Brain")
	fs.IntVar(&threshold, "threshold", 4096, "Byte threshold for PreToolUse auto-stash wrapping")
	fs.StringVar(&lbmBin, "lbm-bin", "", "Path/command to lbm binary")
	fs.BoolVar(&disableArchive, "no-archive", false, "Disable Stop transcript auto-archiving")
	if err := parseFlagsFlexible(fs, rest); err != nil {
		return err
	}

	rawIn, err := io.ReadAll(stdin)
	if err != nil {
		return writeJSON(stdout, map[string]any{})
	}
	var in claudeCodexHookInput
	if len(bytes.TrimSpace(rawIn)) > 0 {
		_ = json.Unmarshal(rawIn, &in)
	}
	if event == "" {
		if in.HookEventName != "" {
			event = in.HookEventName
		} else {
			event = in.EventType
		}
	}

	v, err := resolveVaultFromCWD(explicitVault, in.CWD)
	if err != nil || v == nil {
		return writeJSON(stdout, map[string]any{})
	}

	switch strings.ToLower(event) {
	case "sessionstart":
		return handleCCSessionOrCompact(v, "SessionStart", projectOnly, stdout)
	case "precompact":
		return handleCCSessionOrCompact(v, "PreCompact", projectOnly, stdout)
	case "userpromptsubmit":
		return handleCCUserPrompt(v, in, projectOnly, stdout)
	case "pretooluse":
		return handleCCPreToolUse(v, in, threshold, lbmBin, stdout)
	case "stop":
		if disableArchive {
			return writeJSON(stdout, map[string]any{})
		}
		return handleCCStop(v, client, in, stdout)
	default:
		return writeJSON(stdout, map[string]any{})
	}
}

func handleCCSessionOrCompact(v *vault.Vault, eventName string, projectOnly bool, stdout io.Writer) error {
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
	header := fmt.Sprintf("[LBM Auto-Brief — %s]\n", eventName)
	if eventName == "PreCompact" {
		header = "[LBM PreCompact — MUST PRESERVE PINNED SPECS & PROGRESS]\n"
	}
	return writeJSON(stdout, map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     eventName,
			"additionalContext": header + msg,
		},
	})
}

func handleCCUserPrompt(v *vault.Vault, in claudeCodexHookInput, projectOnly bool, stdout io.Writer) error {
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" {
		prompt = strings.TrimSpace(in.UserPrompt)
	}
	if len([]rune(prompt)) < 4 {
		return writeJSON(stdout, map[string]any{})
	}

	effectivePrompt := enrichShortPromptWithCWD(prompt, in.CWD)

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
			dedupKey := h.ContentSHA256
			if dedupKey == "" {
				dedupKey = strings.TrimSpace(h.Preview)
			}
			if dedupKey != "" && seenContent[dedupKey] {
				continue
			}
			hay := tokenizer.Normalize(strings.Join([]string{h.SourcePath, h.Speakers, h.Tags, h.Summary, h.Preview}, " "))
			matched := 0
			for _, tk := range qToks {
				if strings.Contains(hay, tk) {
					matched++
				}
			}
			if matched < minMatches {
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

	hint := "[LBM Auto-Recall] Matching archived memories found:\n" +
		strings.Join(lines, "\n") +
		"\nRun `lbm recall <ref_id> --around 3` (add `--scope global` for global items) if verbatim context is needed."

	return writeJSON(stdout, map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "UserPromptSubmit",
			"additionalContext": hint,
		},
	})
}

func handleCCPreToolUse(v *vault.Vault, in claudeCodexHookInput, threshold int, lbmBin string, stdout io.Writer) error {
	noop := map[string]any{}
	toolLower := strings.ToLower(strings.TrimSpace(in.ToolName))
	if toolLower != "bash" && toolLower != "shell" && toolLower != "shell_command" {
		return writeJSON(stdout, noop)
	}
	cmdLine, _ := in.ToolInput["command"].(string)
	cmdLine = strings.TrimSpace(cmdLine)
	if cmdLine == "" || shouldSkipWrap(cmdLine) {
		return writeJSON(stdout, noop)
	}
	if bg, ok := in.ToolInput["run_in_background"].(bool); ok && bg {
		return writeJSON(stdout, noop)
	}

	bin := resolveInstallBin(lbmBin, false)
	if threshold <= 0 {
		threshold = 4096
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(cmdLine))

	// Claude Code / Codex Bash tool uses sh/bash on Unix & git-bash/sh or powershell on Windows;
	// invoke lbm wrap with POSIX-safe single quotes (or bare lbm when portable)
	var wrapped string
	if bin == "lbm" {
		wrapped = fmt.Sprintf(`lbm wrap --vault '%s' --threshold %d --b64 %s`,
			strings.ReplaceAll(v.RootDir, `'`, `'\''`), threshold, encoded)
	} else {
		wrapped = fmt.Sprintf(`'%s' wrap --vault '%s' --threshold %d --b64 %s`,
			strings.ReplaceAll(bin, `'`, `'\''`),
			strings.ReplaceAll(v.RootDir, `'`, `'\''`),
			threshold, encoded)
	}

	updated := make(map[string]any, len(in.ToolInput))
	for k, val := range in.ToolInput {
		updated[k] = val
	}
	updated["command"] = wrapped

	return writeJSON(stdout, map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":      "PreToolUse",
			"permissionDecision": "allow",
			"updatedInput":       updated,
		},
	})
}

func handleCCStop(v *vault.Vault, client string, in claudeCodexHookInput, stdout io.Writer) error {
	noop := map[string]any{}
	if in.TranscriptPath == "" {
		return writeJSON(stdout, noop)
	}
	info, err := os.Stat(in.TranscriptPath)
	if err != nil || info.Size() == 0 {
		return writeJSON(stdout, noop)
	}
	convID := in.SessionID
	if convID == "" {
		convID = strings.TrimSuffix(filepath.Base(in.TranscriptPath), filepath.Ext(in.TranscriptPath))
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

	var newRecs []model.Record
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	now := model.NowUnix()

	for scanner.Scan() {
		trimmed := bytes.TrimSpace(scanner.Bytes())
		if len(trimmed) == 0 {
			continue
		}
		var raw map[string]any
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			continue
		}
		role, text := extractCCTranscriptMessage(raw)
		text = cleanTranscriptContent(text)
		if role == "" || text == "" {
			continue
		}
		safeText, _ := guard.Redact(text)
		cs.TranscriptSeq++
		sha := pack.ComputeContentSHA256(safeText)
		detRef := deterministicTranscriptRefID(client, convID, role, sha)
		newRecs = append(newRecs, model.Record{
			RefID:         detRef,
			Namespace:     vault.NSChat,
			TS:            now,
			SourceType:    "chat",
			SourcePath:    "transcript/" + client + "/" + convID,
			Locator:       fmt.Sprintf("turn-%d", cs.TranscriptSeq),
			ExtractMethod: "native",
			ExtractConf:   1.0,
			Status:        "ok",
			SessionID:     client + "_" + shortConvID(convID),
			Seq:           cs.TranscriptSeq,
			Speakers:      []string{role},
			Tags:          []string{client, "auto-archive"},
			Content:       safeText,
			ContentSHA256: sha,
		})
	}

	cs.TranscriptOffset = info.Size()
	saveHookState(v.RootDir, st)

	if len(newRecs) == 0 {
		return writeJSON(stdout, noop)
	}
	if v.Scope == "project" {
		appendArchivedChatBatch(v, newRecs)
		return writeJSON(stdout, noop)
	}
	if _, routedByCWD, _ := vault.MatchRouteVault(in.CWD, ""); routedByCWD != nil {
		appendArchivedChatBatch(routedByCWD, newRecs)
		return writeJSON(stdout, noop)
	}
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

func extractCCTranscriptMessage(raw map[string]any) (string, string) {
	// Support both flat {role, content} and nested {type: "user"|"assistant", message: {role, content}}
	var role string
	var contentAny any

	if r, ok := raw["role"].(string); ok {
		role = strings.ToLower(r)
		contentAny = raw["content"]
	} else if msg, ok := raw["message"].(map[string]any); ok {
		if r, ok := msg["role"].(string); ok {
			role = strings.ToLower(r)
		}
		contentAny = msg["content"]
	} else if t, ok := raw["type"].(string); ok {
		tl := strings.ToLower(t)
		if tl == "user" || tl == "assistant" {
			role = tl
			contentAny = raw["content"]
		}
	}

	if role != "user" && role != "assistant" {
		return "", ""
	}
	switch c := contentAny.(type) {
	case string:
		return role, c
	case []any:
		var parts []string
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				if m["type"] == "text" {
					if t, ok := m["text"].(string); ok && strings.TrimSpace(t) != "" {
						parts = append(parts, t)
					}
				}
			}
		}
		return role, strings.Join(parts, "\n")
	}
	return "", ""
}

// ---------- Installers: Codex, Claude Code, OpenCode ----------

func installHooksCodexOrClaude(client string, opts installHookOpts, stdout io.Writer) error {
	var targetPath string
	if opts.isGlobal {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		if client == "codex" {
			targetPath = filepath.Join(home, ".codex", "hooks.json")
		} else {
			targetPath = filepath.Join(home, ".claude", "settings.json")
		}
	} else {
		baseDir, err := resolveProjectBaseDir(opts.dir)
		if err != nil {
			return err
		}
		if client == "codex" {
			targetPath = filepath.Join(baseDir, ".codex", "hooks.json")
		} else {
			targetPath = filepath.Join(baseDir, ".claude", "settings.json")
		}
	}

	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return err
	}

	root := make(map[string]any)
	if existing, err := os.ReadFile(targetPath); err == nil && len(bytes.TrimSpace(existing)) > 0 {
		_ = json.Unmarshal(existing, &root)
	}
	hooksMap, ok := root["hooks"].(map[string]any)
	if !ok || hooksMap == nil {
		hooksMap = make(map[string]any)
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
	marker := "hook " + client + " "

	toolMatcher := "Bash"
	if client == "codex" {
		toolMatcher = "Bash|shell|shell_command"
	}

	desired := map[string]map[string]any{
		"SessionStart": {
			"matcher": "startup|resume",
			"hooks": []map[string]any{{
				"type":    "command",
				"command": fmt.Sprintf(`%s hook %s SessionStart%s`, cmdPrefix, client, extraBrief),
				"timeout": 10,
			}},
		},
		"UserPromptSubmit": {
			"matcher": "",
			"hooks": []map[string]any{{
				"type":    "command",
				"command": fmt.Sprintf(`%s hook %s UserPromptSubmit%s`, cmdPrefix, client, extraBrief),
				"timeout": 10,
			}},
		},
		"PreToolUse": {
			"matcher": toolMatcher,
			"hooks": []map[string]any{{
				"type":    "command",
				"command": fmt.Sprintf(`%s hook %s PreToolUse --threshold %d`, cmdPrefix, client, opts.threshold),
				"timeout": 10,
			}},
		},
		"PreCompact": {
			"matcher": "",
			"hooks": []map[string]any{{
				"type":    "command",
				"command": fmt.Sprintf(`%s hook %s PreCompact%s`, cmdPrefix, client, extraBrief),
				"timeout": 10,
			}},
		},
		"Stop": {
			"matcher": "",
			"hooks": []map[string]any{{
				"type":    "command",
				"command": fmt.Sprintf(`%s hook %s Stop%s`, cmdPrefix, client, extraStop),
				"timeout": 15,
			}},
		},
	}

	for eventName, newEntry := range desired {
		var kept []any
		if existingList, ok := hooksMap[eventName].([]any); ok {
			for _, item := range existingList {
				b, _ := json.Marshal(item)
				if !strings.Contains(string(b), marker) {
					kept = append(kept, item)
				}
			}
		}
		kept = append(kept, newEntry)
		hooksMap[eventName] = kept
	}

	root["hooks"] = hooksMap

	outBytes, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(targetPath, append(outBytes, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "[%s] Installed lifecycle hooks -> %s (bin=%s)\n", client, targetPath, opts.lbmBin)
	return nil
}

func installHooksOpenCode(opts installHookOpts, stdout io.Writer) error {
	var pluginDir string
	if opts.isGlobal {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		pluginDir = filepath.Join(home, ".config", "opencode", "plugin")
	} else {
		baseDir, err := resolveProjectBaseDir(opts.dir)
		if err != nil {
			return err
		}
		pluginDir = filepath.Join(baseDir, ".opencode", "plugin")
	}

	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		return err
	}
	pluginPath := filepath.Join(pluginDir, "lbm.js")

	briefFlags := `["brief"]`
	if opts.projectOnly {
		briefFlags = `["brief", "--project-only"]`
	}
	binJSON, _ := json.Marshal(opts.lbmBin)

	js := fmt.Sprintf(`// Lossless Block Memory (lbm) — Zero-Dependency OpenCode Plugin
// Auto-generated by: lbm install-hooks opencode
import { execFileSync } from "node:child_process";

const LBM_BIN = %s;
const THRESHOLD = %d;
const BRIEF_ARGS = %s;

function runLbm(args, cwd) {
  try {
    return execFileSync(LBM_BIN, args, {
      cwd,
      encoding: "utf8",
      timeout: 5000,
      stdio: ["ignore", "pipe", "ignore"],
    }).trim();
  } catch {
    return "";
  }
}

function shouldSkipWrap(cmd) {
  const lower = (cmd || "").trim().toLowerCase();
  if (!lower) return true;
  if (lower.includes("lbm.exe") || lower.startsWith("lbm ") || lower.includes("/lbm ") || lower.includes("\\lbm ") || lower.includes("| lbm ")) {
    return true;
  }
  const trivial = ["pwd", "cd ", "clear", "cls", "exit", "echo ", "git status", "git branch"];
  return trivial.some((p) => lower === p.trim() || lower.startsWith(p));
}

export const LbmMemoryPlugin = async ({ project }) => {
  const workDir = project?.directory || process.cwd();

  return {
    // 1. Auto-offload large shell outputs > THRESHOLD bytes via lbm wrap
    "tool.execute.before": async (input, output) => {
      if (input?.tool !== "bash" || !output?.args?.command) return;
      const orig = String(output.args.command);
      if (shouldSkipWrap(orig)) return;
      const b64 = Buffer.from(orig, "utf8").toString("base64");
      const binRef = LBM_BIN === "lbm" ? "lbm" : "'" + LBM_BIN.replace(/'/g, "'\\''") + "'";
      output.args.command = binRef + " wrap --threshold " + THRESHOLD + " --b64 " + b64;
    },

    // 2. Preserve Pinned Specs, Ledger Progress & Memory Map across OpenCode compaction
    "experimental.session.compacting": async (_input, output) => {
      const brief = runLbm(BRIEF_ARGS, workDir);
      if (!brief) return;
      if (!Array.isArray(output.context)) {
        output.context = [];
      }
      output.context.push(
        "<lbm-pinned-memory>\n" +
        "Preserve these active pinned specs, task progress, and memory map verbatim after compaction:\n\n" +
        brief +
        "\n</lbm-pinned-memory>"
      );
    },
  };
};
`, string(binJSON), opts.threshold, briefFlags)

	if err := os.WriteFile(pluginPath, []byte(js), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "[opencode] Installed plugin -> %s (bin=%s)\n", pluginPath, opts.lbmBin)
	return nil
}
