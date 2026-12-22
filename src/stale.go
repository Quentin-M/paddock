package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Quentin-M/paddock/sys"
)

const rebuiltEnv = "HARNESS_REBUILT"

// rebuildIfStale execs src/paddock.sh, which rebuilds the binary, when this one predates a source
// of its checkout. Hooks and swarm turns run the binary directly, and after a pull old code would
// render the new config. A sandbox cannot write the binary, so it keeps the one it has.
func rebuildIfStale(env sys.Env, argv []string) error {
	rebuilt := env.Get(rebuiltEnv) != ""
	env.Unset(rebuiltEnv)
	os.Unsetenv(rebuiltEnv)
	if rebuilt || env.Get("SBX_SANDBOXED") == "1" {
		return nil
	}
	root, err := harnessRoot(env)
	if err != nil {
		return err
	}
	shim := filepath.Join(root, "src", "paddock.sh")
	if _, err := os.Stat(shim); err != nil {
		return nil // a root with no launcher sources has nothing to rebuild from
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	st, err := os.Stat(exe)
	if err != nil {
		return err
	}
	stale, err := newerFile(filepath.Dir(shim), st.ModTime())
	if err != nil || !stale {
		return err
	}
	next := env.Clone()
	next.Set(rebuiltEnv, "1")
	return syscall.Exec(shim, append([]string{shim}, argv...), next.Environ())
}

// newerFile reports whether a regular file under dir changed after t.
func newerFile(dir string, t time.Time) (bool, error) {
	found := false
	err := filepath.WalkDir(dir, func(_ string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		st, err := e.Info()
		if err != nil {
			return err
		}
		if st.ModTime().After(t) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found, err
}
