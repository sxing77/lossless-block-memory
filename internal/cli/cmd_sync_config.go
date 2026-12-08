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

// ---------- 10. sync ----------

func cmdSync(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	var cf commonFlags
	var forceSeal, gitPull, gitPush bool
	var commitMsg string
	bindCommonFlags(fs, &cf)
	fs.BoolVar(&forceSeal, "seal", false, "Force sealing hot JSONL into immutable .zstpack regardless of size")
	fs.BoolVar(&gitPull, "pull", false, "Run `git pull --rebase` in the vault repository before rebuilding index")
	fs.BoolVar(&gitPush, "push", false, "Commit and push vault changes to Git remote after syncing")
	fs.StringVar(&commitMsg, "message", "", "Optional commit message for --push")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}

	gitWorkDir := v.WorkDir
	if v.Scope == "global" {
		gitWorkDir = v.RootDir
	}

	// Ensure legacy single-file packs/manifest.json is removed & ignored so multi-device Git sync never conflicts
	ensureZeroConflictGitignore(v.RootDir)
	_ = os.Remove(filepath.Join(v.RootDir, "packs", pack.ManifestFile))

	sealRes, err := pack.Seal(v.RootDir, v.Config, forceSeal)
	if err != nil {
		return err
	}

	pulled := false
	pushed := false
	if gitPush {
		// Order-independent multi-device sync:
		// 1. Commit local device-sharded changes FIRST (clean working tree)
		// 2. Pull --rebase from remote (disjoint pack/hot/ledger filenames merge with 0 conflict!)
		// 3. Push if local is ahead of remote
		// 4. Rebuild local index AFTER pull so both machines' memories are immediately searchable!
		if err := runGit(gitWorkDir, "add", "-A"); err != nil {
			return fmt.Errorf("git add failed: %w", err)
		}
		committed := false
		if err := runGitQuiet(gitWorkDir, "diff", "--cached", "--quiet"); err != nil {
			msg := commitMsg
			if msg == "" {
				msg = fmt.Sprintf("lbm sync (%s @ %s)", v.Config.DeviceID, time.Now().Format("2006-01-02 15:04"))
			}
			if err := runGit(gitWorkDir, "commit", "-m", msg); err != nil {
				return fmt.Errorf("git commit failed: %w", err)
			}
			committed = true
		}
		if err := runGit(gitWorkDir, "pull", "--rebase"); err != nil {
			_ = runGitQuiet(gitWorkDir, "rebase", "--abort")
			return fmt.Errorf("git pull --rebase before push failed (rebase aborted cleanly): %w", err)
		}
		pulled = true
		ahead := committed || gitHasUnpushedCommits(gitWorkDir)
		if ahead {
			if err := runGit(gitWorkDir, "push"); err != nil {
				return fmt.Errorf("git push failed: %w", err)
			}
			pushed = true
		}
	} else if gitPull {
		if err := runGit(gitWorkDir, "pull", "--rebase", "--autostash"); err != nil {
			_ = runGitQuiet(gitWorkDir, "rebase", "--abort")
			return fmt.Errorf("git pull failed in %s: %w", gitWorkDir, err)
		}
		pulled = true
	}

	stats, err := index.Rebuild(v)
	if err != nil {
		return err
	}

	if cf.asJSON {
		return writeJSON(stdout, map[string]any{
			"seal":   sealRes,
			"index":  stats,
			"pulled": pulled,
			"pushed": pushed,
		})
	}
	fmt.Fprintf(stdout, "Synced %q in %dms (packs=%d, hot=%d, ledger=%d, assets=%d, lookup_pins=%d, unreadable=%d",
		v.Config.Name, stats.DurationMs, stats.PackItems, stats.HotItems, stats.LedgerItems, stats.AssetItems, stats.PinItems, stats.Unreadable)
	if len(sealRes.CreatedPacks) > 0 && sealRes.PackBytes > 0 {
		ratio := float64(sealRes.RawBytes) / float64(sealRes.PackBytes)
		fmt.Fprintf(stdout, " | sealed %d pack(s), %.2fx", len(sealRes.CreatedPacks), ratio)
	}
	if pulled {
		fmt.Fprint(stdout, " | git pulled")
	}
	if pushed {
		fmt.Fprint(stdout, " | git pushed")
	}
	fmt.Fprintln(stdout, ")")
	return nil
}

func ensureZeroConflictGitignore(vaultRoot string) {
	giPath := filepath.Join(vaultRoot, ".gitignore")
	data, err := os.ReadFile(giPath)
	if err != nil {
		return
	}
	text := string(data)
	if !strings.Contains(text, "packs/manifest.json") {
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		text += "packs/manifest.json\n"
		_ = os.WriteFile(giPath, []byte(text), 0o644)
	}
}

func gitHasUnpushedCommits(dir string) bool {
	cmd := exec.Command("git", "rev-list", "--count", "@{u}..HEAD")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != "" && strings.TrimSpace(string(out)) != "0"
}

func runGit(dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runGitQuiet(dir string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return cmd.Run()
}

// ---------- 12. config ----------

func cmdConfig(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		args = []string{"show"}
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "show":
		gdir, err := vault.DefaultGlobalDir()
		if err != nil {
			return err
		}
		uc, _ := vault.LoadUserConfig()
		envVal := os.Getenv("LBM_GLOBAL_DIR")
		source := "default (~/.lbm/global)"
		if envVal != "" {
			source = "env $LBM_GLOBAL_DIR"
		} else if uc.DefaultVault != "" || uc.GlobalDir != "" {
			source = "~/.lbm/config.yaml"
		}
		fmt.Fprintf(stdout, "Active default global memory folder: %s\n", gdir)
		fmt.Fprintf(stdout, "Resolved via: %s\n", source)
		if len(uc.Vaults) > 0 {
			fmt.Fprintln(stdout, "\nMounted Vaults (federated read):")
			var names []string
			for k := range uc.Vaults {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, k := range names {
				ve := uc.Vaults[k]
				defMark := ""
				if k == uc.DefaultVault {
					defMark = " [default]"
				}
				kwStr := ""
				if len(ve.Keywords) > 0 {
					kwStr = " | keywords=" + strings.Join(ve.Keywords, ",")
				}
				fmt.Fprintf(stdout, "  - %s%s: %s (read=%v%s)\n", k, defMark, ve.Path, ve.Readable(), kwStr)
			}
		}
		if len(uc.Routes) > 0 {
			fmt.Fprintln(stdout, "\nDirectory Write Routes:")
			for _, r := range uc.Routes {
				fmt.Fprintf(stdout, "  - %s -> %s\n", r.Match, r.Vault)
			}
		}
		return nil

	case "add-vault":
		fs := flag.NewFlagSet("config add-vault", flag.ContinueOnError)
		var doInit, setDefault bool
		var keywords string
		fs.BoolVar(&doInit, "init", false, "Initialize vault folder if not yet initialized")
		fs.BoolVar(&setDefault, "default", false, "Set as default write vault")
		fs.StringVar(&keywords, "keywords", "", "Comma-separated industry terminology keywords for auto-routing")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return fmt.Errorf("usage: lbm config add-vault <name> <dir> [--init] [--default] [--keywords 'BMS,PCS,MPPT']")
		}
		name := fs.Arg(0)
		dir := fs.Arg(1)
		absDir, err := vault.AddVault(name, dir, splitCSV(keywords), setDefault)
		if err != nil {
			return err
		}
		if doInit {
			v, err := vault.Init(absDir, name, "global", false)
			if err != nil {
				return err
			}
			_, _ = index.Rebuild(v)
		}
		fmt.Fprintf(stdout, "Mounted vault %q -> %s\n", name, absDir)
		return nil

	case "add-route":
		fs := flag.NewFlagSet("config add-route", flag.ContinueOnError)
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return fmt.Errorf("usage: lbm config add-route <dir-pattern> <vault-name>")
		}
		if err := vault.AddRoute(fs.Arg(0), fs.Arg(1)); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Added route: %s -> %s\n", fs.Arg(0), fs.Arg(1))
		return nil

	case "set-keywords":
		fs := flag.NewFlagSet("config set-keywords", flag.ContinueOnError)
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return fmt.Errorf("usage: lbm config set-keywords <vault-name> <kw1,kw2,...>")
		}
		kws := splitCSV(fs.Arg(1))
		if err := vault.SetVaultKeywords(fs.Arg(0), kws); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Updated terminology routing keywords for %q: %s\n", fs.Arg(0), strings.Join(kws, ", "))
		return nil

	case "set-global":
		fs := flag.NewFlagSet("config set-global", flag.ContinueOnError)
		var doInit bool
		var name string
		fs.BoolVar(&doInit, "init", false, "Initialize the folder as a standalone memory vault if not already initialized")
		fs.StringVar(&name, "name", "", "Vault name when used with --init")
		if err := parseFlagsFlexible(fs, rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: lbm config set-global <local-memory-dir> [--init] [--name <name>]")
		}
		target := fs.Arg(0)
		absDir, err := vault.SetGlobalDir(target)
		if err != nil {
			return err
		}
		if doInit {
			if name == "" {
				name = filepath.Base(absDir)
			}
			v, err := vault.Init(absDir, name, "global", false)
			if err != nil {
				return err
			}
			_, _ = index.Rebuild(v)
			fmt.Fprintf(stdout, "Initialized & pointed global memory -> %s\n", absDir)
			return nil
		}
		fmt.Fprintf(stdout, "Pointed global memory -> %s (takes effect immediately across all agents)\n", absDir)
		return nil

	default:
		return fmt.Errorf("unknown config subcommand %q (expected show | set-global | add-vault | add-route | set-keywords)", sub)
	}
}

