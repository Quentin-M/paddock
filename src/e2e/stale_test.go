package e2e

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A paddock binary older than its checkout's sources hands over to src/paddock.sh, which rebuilds
// it, before it renders anything: old code misreads the new checkout's config.
func TestStaleBinaryRebuildsBeforeItSyncs(t *testing.T) {
	hour := time.Hour
	for _, c := range []struct {
		name     string
		age      time.Duration
		env      map[string]string
		rebuilds bool
	}{
		{"sources newer", -hour, nil, true},
		{"sources older", 1000 * hour, nil, false},
		{"inside a sandbox", -hour, map[string]string{"SBX_SESSION": "abc", "SBX_SANDBOXED": "1"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			ran := filepath.Join(f.tmp, "ran")
			shim := filepath.Join(f.root, "src", "paddock.sh")
			write(t, shim, "#!/bin/sh\necho \"$@\" >> '"+ran+"'\nexec '"+harnessBin+"' \"$@\"\n")
			must(t, os.Chmod(shim, 0o755))
			at := time.Now().Add(-c.age)
			must(t, os.Chtimes(shim, at, at))
			eq(t, f.runEnv(c.env, "sync"), f.state+"\n", "sync output")
			got, _ := os.ReadFile(ran)
			want := ""
			if c.rebuilds {
				want = "sync\n"
			}
			eq(t, string(got), want, "paddock.sh runs")
		})
	}
}
