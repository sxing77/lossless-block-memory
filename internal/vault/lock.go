package vault

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	lockFileName  = "vault.lock"
	staleLockAge  = 30 * time.Second
	lockPollDelay = 15 * time.Millisecond
)

// WithLock acquires a cross-process cooperative file lock (.cache/vault.lock) using atomic O_CREATE|O_EXCL,
// automatically reclaiming stale locks older than 30s (crash-safe across Windows/macOS/Linux).
func WithLock(vaultDir string, timeout time.Duration, fn func() error) error {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	cacheDir := filepath.Join(vaultDir, ".cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return err
	}
	lockPath := filepath.Join(cacheDir, lockFileName)
	deadline := time.Now().Add(timeout)

	var lockFile *os.File
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			_, _ = fmt.Fprintf(f, "pid=%d ts=%d\n", os.Getpid(), time.Now().Unix())
			lockFile = f
			break
		}
		if !os.IsExist(err) {
			return fmt.Errorf("acquire vault lock: %w", err)
		}
		// Check if existing lock is stale (process crashed)
		if info, serr := os.Stat(lockPath); serr == nil && time.Since(info.ModTime()) > staleLockAge {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for vault lock %s", lockPath)
		}
		time.Sleep(lockPollDelay)
	}

	defer func() {
		if lockFile != nil {
			_ = lockFile.Close()
		}
		_ = os.Remove(lockPath)
	}()

	return fn()
}
