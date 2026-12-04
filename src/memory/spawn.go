package memory

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// SpawnGap spaces detached syncs: a burst of launches and prompts starts one.
const SpawnGap = 10 * time.Minute

// The sync's own files live in the index dir: a sandboxed session syncs the index too, and can
// write nowhere else under the state dir.
func spawnStamp(state string) string { return filepath.Join(IndexDir(state), "spawned") }

// SyncLog is where detached syncs write.
func SyncLog(state string) string { return filepath.Join(IndexDir(state), "sync.log") }

func archivedStamp(state string) string { return filepath.Join(state, "memory", "archived") }

// Archived reports whether one full archive sync has finished, so every transcript on disk then
// is in the archive.
func Archived(state string) bool {
	_, err := os.Stat(archivedStamp(state))
	return err == nil
}

// MarkArchived records a full archive sync.
func MarkArchived(state string) error {
	return os.WriteFile(archivedStamp(state), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// Spawn starts `exe memory sync args...` detached, at most once per SpawnGap across processes.
// Its output appends to the sync log; the caller never waits on it.
func Spawn(state, exe string, environ []string, now time.Time, args ...string) error {
	gate, err := lockFile(spawnStamp(state), syscall.LOCK_EX)
	if err != nil {
		return fmt.Errorf("spawn sync: %w", err)
	}
	defer gate.Close()
	if fi, err := gate.Stat(); err != nil {
		return fmt.Errorf("spawn sync: %w", err)
	} else if fi.Size() > 0 && now.Sub(fi.ModTime()) < SpawnGap {
		return nil
	}
	if _, err := gate.WriteString("x"); err != nil {
		return fmt.Errorf("spawn sync: %w", err)
	}
	if err := os.Chtimes(gate.Name(), now, now); err != nil {
		return fmt.Errorf("spawn sync: %w", err)
	}
	log, err := os.OpenFile(SyncLog(state), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("spawn sync: %w", err)
	}
	defer log.Close()
	cmd := exec.Command(exe, append([]string{"memory", "sync"}, args...)...)
	cmd.Env, cmd.Stdout, cmd.Stderr = environ, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("spawn sync: %w", err)
	}
	return cmd.Process.Release()
}

// RunLock is held for one whole sync: a second sync exits instead of walking the same files.
func RunLock(state string) (func(), bool, error) {
	f, err := lockFile(filepath.Join(IndexDir(state), "run.lock"), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return func() { f.Close() }, true, nil
}

// Writable reports whether this process may write the archive: never inside a sandbox, where the
// state dir outside the index is read-only.
func Writable(state string) bool {
	dir := filepath.Join(state, "memory")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return false
	}
	f.Close()
	os.Remove(f.Name())
	return true
}
