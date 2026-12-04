package memory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// openArchiveFor opens the archive to restore from: writable on the host, so the restore is
// recorded, read-only inside a sandbox. ok is false when there is no archive yet.
func openArchiveFor(state string) (*Archive, bool, error) {
	if _, err := os.Stat(ArchivePath(state)); errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	a, err := OpenArchive(state, !Writable(state))
	return a, err == nil, err
}

// Revive puts back on disk the archived session of harness whose id starts with prefix, for a
// resume whose transcript was pruned, and returns its id. "" when the archive has no such session.
func Revive(ctx context.Context, state, harness, prefix string) (string, []string, error) {
	a, ok, err := openArchiveFor(state)
	if !ok {
		return "", nil, err
	}
	defer a.Close()
	id, err := a.Find(ctx, harness, prefix)
	if errors.Is(err, ErrNotArchived) {
		return "", nil, nil
	} else if err != nil {
		return "", nil, err
	}
	paths, err := a.Restore(ctx, harness, id)
	if err != nil {
		return id, paths, fmt.Errorf("restore %s session %s: %w", harness, id, err)
	}
	return id, paths, nil
}

// ReviveNewest restores the newest pruned session whose transcript sat in dir (relative to the
// state dir) when it is newer than after: what a --continue there would have picked.
func ReviveNewest(ctx context.Context, state, harness, dir string, after time.Time) (string, error) {
	a, ok, err := openArchiveFor(state)
	if !ok {
		return "", err
	}
	defer a.Close()
	id, at, err := a.Newest(ctx, harness, dir)
	if err != nil || id == "" || !at.After(after) {
		return "", err
	}
	if _, err := a.Restore(ctx, harness, id); err != nil {
		return "", fmt.Errorf("restore %s session %s: %w", harness, id, err)
	}
	return id, nil
}
