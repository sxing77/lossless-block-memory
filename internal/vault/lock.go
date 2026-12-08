package vault

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	lockFileName  = "vault.lock"
	lockPollDelay = 10 * time.Millisecond
)

var (
	inProcLockMu sync.Mutex
	inProcLocks  = make(map[string]*sync.Mutex)
)

func getInProcMutex(key string) *sync.Mutex {
	inProcLockMu.Lock()
	defer inProcLockMu.Unlock()
	m, ok := inProcLocks[key]
	if !ok {
		m = &sync.Mutex{}
		inProcLocks[key] = m
	}
	return m
}

// WithLock acquires a cross-process OS-level exclusive file lock (.cache/vault.lock)
// using LockFileEx on Windows and flock on Unix. Because the OS kernel automatically
// releases the lock on process exit or crash, there is zero stale-lock risk and no
// fixed-age false-reclaim during long Compacts.
func WithLock(vaultDir string, timeout time.Duration, fn func() error) error {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	absDir, err := filepath.Abs(vaultDir)
	if err != nil {
		absDir = vaultDir
	}
	cacheDir := filepath.Join(absDir, ".cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return err
	}

	// Serialize same-process goroutines first (instantaneous, zero polling)
	pm := getInProcMutex(strings.ToLower(filepath.Clean(absDir)))
	pm.Lock()
	defer pm.Unlock()

	lockPath := filepath.Join(cacheDir, lockFileName)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return fmt.Errorf("open vault lock %s: %w", lockPath, err)
	}
	defer f.Close()

	deadline := time.Now().Add(timeout)
	for {
		ok, lerr := tryOSLock(f)
		if lerr != nil {
			return fmt.Errorf("acquire vault lock %s: %w", lockPath, lerr)
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for vault lock %s", lockPath)
		}
		time.Sleep(lockPollDelay)
	}
	defer osUnlock(f)

	return fn()
}
