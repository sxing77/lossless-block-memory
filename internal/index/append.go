package index

import (
	"os"
	"path/filepath"
	"time"

	"github.com/lossless-block-memory/lbm/internal/model"
	"github.com/lossless-block-memory/lbm/internal/pack"
	"github.com/lossless-block-memory/lbm/internal/vault"
)

// AppendSingle keeps the hot offset and the SQL transaction under one lock.
// A seal, stale index or deletion filter requires a full rebuild.
func AppendSingle(v *vault.Vault, rec model.Record) (pack.SealResult, RebuildStats, error) {
	var sealed pack.SealResult
	var stats RebuildStats
	var needsSeal bool
	err := vault.WithLock(v.RootDir, 15*time.Second, func() error {
		info, statErr := os.Stat(filepath.Join(v.RootDir, ".cache", IndexDBName))
		fresh := statErr == nil && !isVaultNewerThan(v.RootDir, info.ModTime())
		tomb, err := vault.LoadTombstones(v)
		if err != nil {
			return err
		}
		if rec.Namespace == "" {
			rec.Namespace = vault.InferNamespace(rec.SourceType)
		}
		if rec.ContentSHA256 == "" && rec.Content != "" {
			rec.ContentSHA256 = pack.ComputeContentSHA256(rec.Content)
		}
		if tomb.IsDeleted(rec.RefID, rec.Namespace, rec.TS) {
			fresh = false
		}
		records := []model.Record{rec}
		path, start, err := pack.AppendHotLocked(v.RootDir, v.Config.DeviceID, records)
		if err != nil {
			return err
		}
		needsSeal = pack.NeedsSeal(v.RootDir, v.Config)
		if needsSeal {
			return nil
		}
		begin := time.Now()
		if fresh {
			rel := filepath.ToSlash(filepath.Join("hot", filepath.Base(path)))
			if err := appendHotRecordsUnlocked(v, rel, start, records); err == nil {
				stats.DurationMs = time.Since(begin).Milliseconds()
				return nil
			}
		}
		stats, err = rebuildUnlocked(v)
		return err
	})
	if err == nil && needsSeal {
		sealed, err = pack.Seal(v.RootDir, v.Config, false)
		if err == nil {
			stats, err = Rebuild(v)
		}
	}
	return sealed, stats, err
}
