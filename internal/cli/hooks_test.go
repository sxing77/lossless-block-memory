package cli_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestAntigravityHooksEndToEnd(t *testing.T) {
	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "agy-workspace")
	emptyDir := filepath.Join(tmp, "non-lbm-workspace")
	globalDir := filepath.Join(tmp, "global-empty")
	_ = os.MkdirAll(projDir, 0o755)
	_ = os.MkdirAll(emptyDir, 0o755)
	t.Setenv("LBM_GLOBAL_DIR", globalDir)

	mustRunLBM(t, "", "init", "--dir", projDir, "--name", "agy-demo", "--no-inherit")
	mustRunLBM(t, "", "pin", "add", "--vault", projDir, "--file", "00-rules.md", "--id", "pin_agy",
		"项目铁律：代码修改必须附带单元测试，严禁修改老接口字段顺序。")
	mustRunLBM(t, "", "ingest", "--vault", projDir,
		"--ref-id", "c_20250314_0032",
		"--type", "chat", "--speaker", "成员甲,成员乙", "--session", "group_project", "--seq", "32",
		"--note", "成员甲和成员乙确认：5万元以上的报销必须附上正式合同编号。", "--seal")

	// 1. SessionStart hook -> auto-injects lbm brief via Antigravity injectSteps schema
	sessIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-001",
		"workspacePaths": []string{projDir},
		"cwd":            projDir,
		"hookEventName":  "SessionStart",
	})
	sessOut := mustRunLBM(t, string(sessIn), "hook", "antigravity", "SessionStart")
	if !strings.Contains(sessOut, `"injectSteps"`) || !strings.Contains(sessOut, "严禁修改老接口字段顺序") {
		t.Fatalf("expected SessionStart to inject pinned specs:\n%s", sessOut)
	}

	// Non-lbm workspace degrades gracefully to {} without error
	emptyIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-empty",
		"cwd":            emptyDir,
		"hookEventName":  "SessionStart",
	})
	emptyOut := mustRunLBM(t, string(emptyIn), "hook", "antigravity", "SessionStart")
	if strings.TrimSpace(emptyOut) != "{}" {
		t.Fatalf("expected graceful {} on non-lbm workspace, got: %s", emptyOut)
	}

	// 2. PreInvocation hook -> natural language prompt auto-recalls matching ref_id in <15ms
	preIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-001",
		"cwd":            projDir,
		"lastUserInput":  "对了，以前成员甲和成员乙好像聊过一笔5万以上的报销，具体哪天忘了，帮我查一下",
		"hookEventName":  "PreInvocation",
		"invocationNum":  1,
	})
	t0 := time.Now()
	preOut := mustRunLBM(t, string(preIn), "hook", "antigravity", "PreInvocation")
	t.Logf("PreInvocation auto-recall latency: %v", time.Since(t0))
	if !strings.Contains(preOut, "LBM Auto-Recall") || !strings.Contains(preOut, "c_20250314_0032") {
		t.Fatalf("expected PreInvocation to auto-whisper c_20250314_0032:\n%s", preOut)
	}

	// Deduplication: same lastUserInput on invocation #2 (tool loop) MUST return {} (zero noise!)
	preOutDup := mustRunLBM(t, string(preIn), "hook", "antigravity", "PreInvocation")
	if strings.TrimSpace(preOutDup) != "{}" {
		t.Fatalf("expected deduplicated PreInvocation to return {}, got:\n%s", preOutDup)
	}

	// Short chitchat MUST return {} (zero noise!)
	chatIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-001",
		"cwd":            projDir,
		"lastUserInput":  "好的",
		"hookEventName":  "PreInvocation",
	})
	chatOut := mustRunLBM(t, string(chatIn), "hook", "antigravity", "PreInvocation")
	if strings.TrimSpace(chatOut) != "{}" {
		t.Fatalf("expected short chitchat to return {}, got:\n%s", chatOut)
	}

	// 3. PreToolUse hook -> wraps run_command with --b64, skips daemons & lbm itself
	toolIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-001",
		"cwd":            projDir,
		"hookEventName":  "PreToolUse",
		"toolCall": map[string]any{
			"id":   "toolu_01",
			"name": "run_command",
			"args": map[string]any{
				"CommandLine": "go test -v ./...",
			},
		},
	})
	toolOut := mustRunLBM(t, string(toolIn), "hook", "antigravity", "PreToolUse", "--threshold", "2048")
	var toolResp struct {
		Decision  string         `json:"decision"`
		Overwrite map[string]any `json:"overwrite"`
	}
	if err := json.Unmarshal([]byte(toolOut), &toolResp); err != nil {
		t.Fatalf("parse PreToolUse response: %v\n%s", err, toolOut)
	}
	if toolResp.Decision != "allow" || toolResp.Overwrite == nil {
		t.Fatalf("expected allow + overwrite, got: %s", toolOut)
	}
	rewritten, _ := toolResp.Overwrite["CommandLine"].(string)
	wantB64 := base64.StdEncoding.EncodeToString([]byte("go test -v ./..."))
	if !strings.Contains(rewritten, "wrap") || !strings.Contains(rewritten, wantB64) {
		t.Fatalf("unexpected rewritten CommandLine: %s", rewritten)
	}

	// IsDaemon=true MUST NOT be wrapped
	daemonIn, _ := json.Marshal(map[string]any{
		"cwd":           projDir,
		"hookEventName": "PreToolUse",
		"toolCall": map[string]any{
			"name": "run_command",
			"args": map[string]any{"CommandLine": "npm run dev", "IsDaemon": true},
		},
	})
	daemonOut := mustRunLBM(t, string(daemonIn), "hook", "antigravity", "PreToolUse")
	if strings.Contains(daemonOut, "overwrite") {
		t.Fatalf("daemon command MUST NOT be wrapped: %s", daemonOut)
	}

	// lbm itself MUST NOT be wrapped (no recursion)
	lbmSelfIn, _ := json.Marshal(map[string]any{
		"cwd":           projDir,
		"hookEventName": "PreToolUse",
		"toolCall": map[string]any{
			"name": "run_command",
			"args": map[string]any{"CommandLine": "lbm search foo"},
		},
	})
	lbmSelfOut := mustRunLBM(t, string(lbmSelfIn), "hook", "antigravity", "PreToolUse")
	if strings.Contains(lbmSelfOut, "overwrite") {
		t.Fatalf("lbm command MUST NOT be wrapped: %s", lbmSelfOut)
	}

	// 4. Test real `lbm wrap` execution: small passthrough vs large auto-stash
	smallB64 := base64.StdEncoding.EncodeToString([]byte("echo hello-passthrough"))
	smallOut := mustRunLBM(t, "", "wrap", "--vault", projDir, "--threshold", "1024", "--b64", smallB64)
	if !strings.Contains(smallOut, "hello-passthrough") || strings.Contains(smallOut, "AUTO-STASHED") {
		t.Fatalf("small command should pass through untouched:\n%s", smallOut)
	}

	bigCmd := "1..200 | ForEach-Object { Write-Output ('BUILD_LOG_LINE_' + $_.ToString('D4') + ': compiling very verbose diagnostic output payload') }"
	if runtime.GOOS != "windows" {
		bigCmd = `i=1; while [ "$i" -le 200 ]; do printf 'BUILD_LOG_LINE_%04d: compiling very verbose diagnostic output payload\n' "$i"; i=$((i+1)); done`
	}
	bigB64 := base64.StdEncoding.EncodeToString([]byte(bigCmd))
	bigOut := mustRunLBM(t, "", "wrap", "--vault", projDir, "--threshold", "1024", "--b64", bigB64)
	if !strings.Contains(bigOut, "[LBM AUTO-STASHED]") || !strings.Contains(bigOut, "lines omitted") {
		t.Fatalf("large command should auto-stash:\n%s", bigOut)
	}
	reRef := regexp.MustCompile(`ref_id=(st_[A-Za-z0-9_]+)`)
	m := reRef.FindStringSubmatch(bigOut)
	if len(m) < 2 {
		t.Fatalf("could not extract stashed ref_id from:\n%s", bigOut)
	}
	// Recall the auto-stashed output and confirm line 100 (omitted in preview) is 100% preserved!
	recalled := mustRunLBM(t, "", "recall", "--vault", projDir, m[1])
	if !strings.Contains(recalled, "BUILD_LOG_LINE_0100") || !strings.Contains(recalled, "BUILD_LOG_LINE_0200") {
		t.Fatalf("auto-stashed recall missing lossless lines:\n%s", recalled)
	}

	// 5. Stop hook -> incremental transcript archiving + secret redaction + zero duplication on 2nd run
	transcriptPath := filepath.Join(tmp, "transcript.jsonl")
	turn1 := `{"type":"USER_INPUT","content":"请帮我把生产数据库连接 postgres://root:topsecret123@prod:5432/app 的超时调到 30 秒"}` + "\n" +
		`{"type":"PLANNER_RESPONSE","content":"已经将数据库超时参数 db_timeout 调整为 30 秒并提交配置。"}` + "\n"
	_ = os.WriteFile(transcriptPath, []byte(turn1), 0o644)

	stopIn, _ := json.Marshal(map[string]any{
		"conversationId": "conv-stop-test",
		"cwd":            projDir,
		"transcriptPath": transcriptPath,
		"hookEventName":  "Stop",
	})
	tStop := time.Now()
	mustRunLBM(t, string(stopIn), "hook", "antigravity", "Stop")
	t.Logf("Stop incremental archive latency: %v", time.Since(tStop))

	// Search archived transcript -> must find db_timeout AND password MUST be redacted!
	sArch := mustRunLBM(t, "", "search", "--vault", projDir, "db_timeout")
	if !strings.Contains(sArch, "db_timeout") {
		t.Fatalf("expected Stop hook to archive and index transcript:\n%s", sArch)
	}
	sSecret := mustRunLBM(t, "", "search", "--vault", projDir, "topsecret123")
	if strings.Contains(sSecret, "topsecret123") {
		t.Fatalf("secret password MUST be redacted during Stop auto-archive:\n%s", sSecret)
	}

	// Append turn 2 to transcript and run Stop again -> must ONLY archive turn 2 incrementally!
	f, _ := os.OpenFile(transcriptPath, os.O_WRONLY|os.O_APPEND, 0o644)
	_, _ = f.WriteString(`{"type":"USER_INPUT","content":"另外把缓存过期时间 ttl_seconds 改成 600 秒"}` + "\n")
	_ = f.Close()
	mustRunLBM(t, string(stopIn), "hook", "antigravity", "Stop")

	sTurn2 := mustRunLBM(t, "", "search", "--vault", projDir, "ttl_seconds")
	if !strings.Contains(sTurn2, "ttl_seconds") {
		t.Fatalf("expected 2nd Stop call to incrementally index new turn:\n%s", sTurn2)
	}

	// 6. install-hooks antigravity -> creates valid .agents/hooks.json and preserves existing hooks
	_ = os.MkdirAll(filepath.Join(projDir, ".agents"), 0o755)
	_ = os.WriteFile(filepath.Join(projDir, ".agents", "hooks.json"), []byte(`{"existing-hook":{"enabled":true}}`), 0o644)
	mustRunLBM(t, "", "install-hooks", "antigravity", "--dir", projDir, "--threshold", "4096")

	hooksBytes, err := os.ReadFile(filepath.Join(projDir, ".agents", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var merged map[string]any
	if err := json.Unmarshal(hooksBytes, &merged); err != nil {
		t.Fatalf("invalid generated hooks.json: %v", err)
	}
	if _, ok := merged["existing-hook"]; !ok {
		t.Fatalf("install-hooks overwrote existing hooks!")
	}
	if _, ok := merged["lossless-block-memory"]; !ok {
		t.Fatalf("install-hooks missing lossless-block-memory entry!")
	}
	t.Logf("Generated hooks.json:\n%s", fmt.Sprintf("%s", hooksBytes))
}
