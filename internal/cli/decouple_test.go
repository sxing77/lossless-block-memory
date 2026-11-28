package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDecoupledMemoryFolderAndAutoRefresh(t *testing.T) {
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	_ = os.MkdirAll(fakeHome, 0o755)
	// Isolate ~/.lbm/config.yaml in temp home
	t.Setenv("HOME", fakeHome)
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("LBM_GLOBAL_DIR", "")

	// 1. Create a standalone dedicated memory repository/folder
	memRepo := filepath.Join(tmp, "my-private-brain")
	initOut := mustRunLBM(t, "", "init", "--global", "--dir", memRepo, "--name", "my-private-brain")
	if !strings.Contains(initOut, "set as active global_dir") {
		t.Fatalf("expected init --global --dir to set active global_dir:\n%s", initOut)
	}

	// Verify `lbm config show` resolves via ~/.lbm/config.yaml
	cfgOut := mustRunLBM(t, "", "config", "show")
	if !strings.Contains(cfgOut, "my-private-brain") || !strings.Contains(cfgOut, "config.yaml") {
		t.Fatalf("unexpected config show output:\n%s", cfgOut)
	}

	// Verify .gitignore inside standalone memory folder ignores .cache/
	giBytes, err := os.ReadFile(filepath.Join(memRepo, ".gitignore"))
	if err != nil || !strings.Contains(string(giBytes), ".cache/") {
		t.Fatalf("standalone memory folder missing .gitignore for .cache/")
	}

	// 2. Simulate another computer syncing a new device-sharded JSONL file via OneDrive / Syncthing / git pull
	// WITHOUT manually running `lbm sync`!
	hotMac := filepath.Join(memRepo, "hot", "active-macbook.jsonl")
	syncedLine := `{"ref_id":"c_mac_0001","ts":1795900000,"source_type":"note","session_id":"sync_test","seq":1,"speakers":["macbook"],"tags":["跨机同步"],"content":"另一台电脑通过网盘自动同步过来的核心架构备忘录：采用分片无损冷存。"}` + "\n"
	if err := os.WriteFile(hotMac, []byte(syncedLine), 0o644); err != nil {
		t.Fatal(err)
	}
	// Ensure file mtime is strictly newer than index.sqlite (avoid coarse filesystem clock granularity)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(hotMac, future, future)

	// Run `lbm search` directly -> Auto-Refresh MUST detect the new file and hit c_mac_0001 immediately!
	sOut := mustRunLBM(t, "", "search", "--scope", "global", "跨机同步 核心架构")
	if !strings.Contains(sOut, "c_mac_0001") {
		t.Fatalf("expected auto-refresh to index synced file without manual lbm sync:\n%s", sOut)
	}

	// 3. Switch pointer to a second local memory folder via `lbm config set-global --init`
	memRepo2 := filepath.Join(tmp, "work-brain")
	setOut := mustRunLBM(t, "", "config", "set-global", memRepo2, "--init", "--name", "work-brain")
	if !strings.Contains(setOut, "work-brain") {
		t.Fatalf("unexpected set-global output:\n%s", setOut)
	}
	cfgOut2 := mustRunLBM(t, "", "config", "show")
	if !strings.Contains(cfgOut2, "work-brain") {
		t.Fatalf("expected active global_dir switched to work-brain:\n%s", cfgOut2)
	}
}
