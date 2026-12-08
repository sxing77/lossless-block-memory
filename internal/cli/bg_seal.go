package cli

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/lossless-block-memory/lbm/internal/index"
	"github.com/lossless-block-memory/lbm/internal/pack"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

// triggerAsyncSeal checks whether hot files reached the seal threshold and, if so,
// dispatches a detached background `_bg-seal` process so foreground hooks/wrap never stall.
// Inside `go test` (or when LBM_SYNC_SEAL=1), it falls back to synchronous sealing to avoid
// leaked child handles during test TempDir cleanup.
func triggerAsyncSeal(v *vault.Vault) {
	if v == nil || !pack.NeedsSeal(v.RootDir, v.Config) {
		return
	}
	exe, err := os.Executable()
	inTest := err != nil || exe == "" || strings.HasSuffix(strings.ToLower(exe), ".test") || strings.HasSuffix(strings.ToLower(exe), ".test.exe")
	if inTest || os.Getenv("LBM_SYNC_SEAL") == "1" {
		sealRes, serr := pack.Seal(v.RootDir, v.Config, false)
		if serr == nil && len(sealRes.CreatedPacks) > 0 {
			_, _ = index.Rebuild(v)
		}
		return
	}

	cmd := exec.Command(exe, "_bg-seal", "--vault", v.RootDir)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	detachCmd(cmd)
	_ = cmd.Start()
}

// cmdBgSeal is an internal detached worker invoked by Stop/wrap when hot files hit seal_threshold.
func cmdBgSeal(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("_bg-seal", flag.ContinueOnError)
	var cf commonFlags
	var force bool
	bindCommonFlags(fs, &cf)
	fs.BoolVar(&force, "force", false, "Force seal regardless of hot byte threshold")
	if err := parseFlagsFlexible(fs, args); err != nil {
		return err
	}
	v, err := resolveFromCommon(cf)
	if err != nil {
		return err
	}
	if !force && !pack.NeedsSeal(v.RootDir, v.Config) {
		fmt.Fprintln(stdout, "bg-seal: nothing to seal")
		return nil
	}
	sealRes, err := pack.Seal(v.RootDir, v.Config, force)
	if err != nil {
		return err
	}
	if len(sealRes.CreatedPacks) > 0 {
		// Auto-defrag: if any single namespace drawer has accumulated > 24 fragmented small packs,
		// quietly compact that drawer in the background so the vault stays crisp (~3-8 packs).
		if discovered, derr := pack.DiscoverPacks(v.RootDir); derr == nil {
			byNS := make(map[string]int)
			for _, dp := range discovered {
				if dp.Namespace != "" && dp.Namespace != "default" {
					byNS[dp.Namespace]++
				}
			}
			for ns, cnt := range byNS {
				if cnt > 24 {
					if tb, terr := vault.LoadTombstones(v); terr == nil {
						_, _ = pack.Compact(v.RootDir, v.Config, ns, false, tb.IsDeleted)
					}
				}
			}
		}
		stats, err := index.Rebuild(v)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "bg-seal: sealed %d pack(s) (%d items) and reindexed in %dms\n",
			len(sealRes.CreatedPacks), sealRes.TotalItems, stats.DurationMs)
		return nil
	}
	fmt.Fprintln(stdout, "bg-seal: no packs created")
	return nil
}
