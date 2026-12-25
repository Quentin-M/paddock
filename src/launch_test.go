package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Quentin-M/paddock/agents"
	"github.com/Quentin-M/paddock/sandbox"
	"github.com/Quentin-M/paddock/sys"
)

func TestShouldPinSessionID(t *testing.T) {
	cases := []struct {
		argv []string
		want bool
	}{
		{[]string{"claude"}, true},
		{[]string{"claude", "--model", "opus"}, true},
		{[]string{"claude", "--resume"}, false},
		{[]string{"claude", "-r"}, false},
		{[]string{"claude", "--resume=abc-123"}, false},
		{[]string{"claude", "--resume", "abc-123"}, false},
		{[]string{"claude", "--resume", "abc-123", "--fork-session"}, false},
		{[]string{"claude", "--resume", "--model", "opus"}, false},
		{[]string{"claude", "--fork-session"}, false},
		{[]string{"claude", "--continue"}, false},
		{[]string{"claude", "-c"}, false},
		{[]string{"claude", "--session-id", "x"}, false},
		{[]string{"claude", "--session-id=x"}, false},
		{[]string{"claude", "--", "--resume"}, true},
	}
	for _, c := range cases {
		if got := shouldPinSessionID(c.argv); got != c.want {
			t.Errorf("shouldPinSessionID(%v) = %v, want %v", c.argv, got, c.want)
		}
	}
}

func TestLaunchFailsClosedOnLocateError(t *testing.T) {
	if !sandbox.Supported {
		t.Skip("sandbox not supported on this OS")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "devenv.nix"), []byte("{ ... }: { }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(root, `sub"dir`)
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	d, ok := agents.Named("omp")
	if !ok {
		t.Fatal("omp driver missing")
	}
	env := sys.Env{"HOME": t.TempDir()}
	ctx := &agents.Ctx{
		Cwd:   bad,
		State: t.TempDir(),
		Env:   env,
		Sys:   sys.New(env),
	}
	code, err := launch(ctx, args{agent: d})
	if code != 1 || err == nil {
		t.Fatalf("launch in unquotable project path = (%d, %v), want (1, non-nil error)", code, err)
	}
}
