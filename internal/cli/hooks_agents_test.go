package cli_test

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexClaudeOpenCodeAdaptersAndInstallAll(t *testing.T) {
	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "multi-agent-repo")
	globalDir := filepath.Join(tmp, "global-empty")
	_ = os.MkdirAll(projDir, 0o755)
	t.Setenv("LBM_GLOBAL_DIR", globalDir)

	// Pre-populate an existing .claude/settings.json setting to verify merge safety
	_ = os.MkdirAll(filepath.Join(projDir, ".claude"), 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".claude", "settings.json"),
		[]byte(`{"permissions":{"allow":["Read"]},"hooks":{"PreToolUse":[{"matcher":"Edit","hooks":[{"type":"command","command":"echo keep-me"}]}]}}`), 0o644)

	// Initialize project with --with-hooks (scaffolds portable hooks for all 4 agents!)
	initOut := mustRunLBM(t, "", "init", "--dir", projDir, "--name", "multi-agent-demo", "--no-inherit", "--with-hooks")
	for _, want := range []string{"[antigravity]", "[codex]", "[claude]", "[opencode]"} {
		if !strings.Contains(initOut, want) {
			t.Fatalf("expected init --with-hooks to install %s:\n%s", want, initOut)
		}
	}

	// Verify all 4 files exist and use portable bare `lbm` (no machine-specific absolute paths!)
	for _, rel := range []string{
		filepath.Join(".agents", "hooks.json"),
		filepath.Join(".codex", "hooks.json"),
		filepath.Join(".claude", "settings.json"),
		filepath.Join(".opencode", "plugin", "lbm.js"),
	} {
		data, err := os.ReadFile(filepath.Join(projDir, rel))
		if err != nil {
			t.Fatalf("missing generated file %s: %v", rel, err)
		}
		text := string(data)
		if strings.Contains(text, `AppData\Local\Temp`) || strings.Contains(text, ".test.exe") {
			t.Fatalf("portable hook %s leaked local binary path:\n%s", rel, text)
		}
	}

	// Run install-hooks all a second time to verify idempotency and preservation of existing hooks/settings
	mustRunLBM(t, "", "install-hooks", "all", "--dir", projDir, "--portable")
	claudeRaw, _ := os.ReadFile(filepath.Join(projDir, ".claude", "settings.json"))
	if !strings.Contains(string(claudeRaw), `"allow"`) || !strings.Contains(string(claudeRaw), "echo keep-me") {
		t.Fatalf("claude settings.json lost pre-existing settings/hooks:\n%s", string(claudeRaw))
	}
	if strings.Count(string(claudeRaw), "lbm hook claude PreToolUse") != 1 {
		t.Fatalf("expected idempotent single PreToolUse entry, got:\n%s", string(claudeRaw))
	}

	// Verify OpenCode plugin has both tool.execute.before and experimental.session.compacting
	ocRaw, _ := os.ReadFile(filepath.Join(projDir, ".opencode", "plugin", "lbm.js"))
	if !strings.Contains(string(ocRaw), `"tool.execute.before"`) || !strings.Contains(string(ocRaw), `"experimental.session.compacting"`) {
		t.Fatalf("opencode plugin missing required hooks:\n%s", string(ocRaw))
	}

	// Seed a pinned spec and an archived record
	mustRunLBM(t, "", "pin", "add", "--vault", projDir, "--file", "00-rules.md", "--id", "pin_core",
		"跨工具铁律：所有财务金额精确到分，不得四舍五入。")
	mustRunLBM(t, "", "ingest", "--vault", projDir,
		"--ref-id", "c_20250601_0007", "--type", "chat", "--speaker", "主管A", "--session", "finance", "--seq", "7",
		"--note", "主管A拍板：华东区供应商结算周期统一改为月结45天。", "--seal")

	// 1. Codex SessionStart & PreCompact
	for _, ev := range []string{"SessionStart", "PreCompact"} {
		payload, _ := json.Marshal(map[string]any{
			"session_id":      "codex-s1",
			"cwd":             projDir,
			"hook_event_name": ev,
		})
		out := mustRunLBM(t, string(payload), "hook", "codex", ev)
		if !strings.Contains(out, `"additionalContext"`) || !strings.Contains(out, "财务金额精确到分") {
			t.Fatalf("codex %s missing pinned context:\n%s", ev, out)
		}
	}

	// 2. Claude UserPromptSubmit -> auto-recall on natural language prompt
	upIn, _ := json.Marshal(map[string]any{
		"session_id":      "claude-s1",
		"cwd":             projDir,
		"hook_event_name": "UserPromptSubmit",
		"prompt":          "请问之前主管A关于华东区供应商结算周期是怎么定的？",
	})
	upOut := mustRunLBM(t, string(upIn), "hook", "claude", "UserPromptSubmit")
	if !strings.Contains(upOut, "c_20250601_0007") || !strings.Contains(upOut, "LBM Auto-Recall") {
		t.Fatalf("claude UserPromptSubmit missed archived record:\n%s", upOut)
	}

	// 3. Codex PreToolUse -> rewrites shell/Bash command via updatedInput with --b64
	ptIn, _ := json.Marshal(map[string]any{
		"session_id": "codex-s1",
		"cwd":        projDir,
		"tool_name":  "Bash",
		"tool_input": map[string]any{
			"command": "cat big_log.txt | grep ERROR",
		},
	})
	ptOut := mustRunLBM(t, string(ptIn), "hook", "codex", "PreToolUse", "--threshold", "4096")
	wantB64 := base64.StdEncoding.EncodeToString([]byte("cat big_log.txt | grep ERROR"))
	if !strings.Contains(ptOut, `"updatedInput"`) || !strings.Contains(ptOut, wantB64) {
		t.Fatalf("codex PreToolUse failed to wrap command:\n%s", ptOut)
	}

	// 4. Claude/Codex Stop -> incremental archive of nested JSONL transcript + secret redaction
	trPath := filepath.Join(tmp, "claude_transcript.jsonl")
	trContent := `{"type":"user","message":{"role":"user","content":"<USER_REQUEST>记住配置 token ghp_1234567890abcdefghijklmno 用于测试环境</USER_REQUEST><ADDITIONAL_METADATA>time</ADDITIONAL_METADATA>"}}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"好的，已经记录测试环境开关 feature_flag_xyz 为开启状态。"}]}}` + "\n"
	_ = os.WriteFile(trPath, []byte(trContent), 0o644)

	stopIn, _ := json.Marshal(map[string]any{
		"session_id":      "claude-s1",
		"cwd":             projDir,
		"transcript_path": trPath,
		"hook_event_name": "Stop",
	})
	mustRunLBM(t, string(stopIn), "hook", "claude", "Stop")

	sFlag := mustRunLBM(t, "", "search", "--vault", projDir, "feature_flag_xyz")
	if !strings.Contains(sFlag, "feature_flag_xyz") {
		t.Fatalf("expected claude Stop hook to archive nested transcript:\n%s", sFlag)
	}
	sUser := mustRunLBM(t, "", "search", "--vault", projDir, "测试环境")
	if strings.Contains(sUser, "<USER_REQUEST>") || strings.Contains(sUser, "ghp_1234567890") {
		t.Fatalf("expected <USER_REQUEST> stripped and github token redacted:\n%s", sUser)
	}
}
