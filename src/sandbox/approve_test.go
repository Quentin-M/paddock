package sandbox

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type worktreeFixture struct {
	sb      *Sandbox
	base    string
	main    string
	wt      string
	extFile string
	script  string
}

func runGit(t *testing.T, cwd string, args ...string) {
	t.Helper()
	full := append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-C", cwd}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func newWorktreeFixture(t *testing.T, approveParent bool) *worktreeFixture {
	t.Helper()
	base := tmp(t)
	home := filepath.Join(base, "home")
	must(t, os.MkdirAll(home, 0o755))
	t.Setenv("HOME", home)
	t.Setenv("NIXPKGS_ALLOW_INSECURE", "")
	t.Setenv("NIXPKGS_ALLOW_BROKEN", "")

	self := filepath.Join(base, "paddock")
	must(t, os.WriteFile(self, []byte("#!/bin/sh\n"), 0o755))
	fakeDevenv := filepath.Join(base, "devenv")
	fakeDevenvScript := "#!/bin/sh\n" +
		"mkdir -p .devenv/bootstrap\n" +
		"printf '%s\\n' \"$PWD/devenv.nix\" \"$PWD/devenv.lock\" \"$PWD/nix/extra.nix\" > .devenv/input-paths.txt\n" +
		"printf \"DEVENV_ROOT='%s'\\nexport FOO='bar'\\neval \\\"\\${shellHook:-}\\\"\\n\" \"$PWD\"\n"
	must(t, os.WriteFile(fakeDevenv, []byte(fakeDevenvScript), 0o755))
	t.Setenv("SBX_DEVENV", fakeDevenv)
	sb, err := New(filepath.Join(base, "state"), self, "")
	must(t, err)

	main := filepath.Join(base, "repo")
	wt := filepath.Join(base, "wt-feature")
	extFile := filepath.Join(base, "shared.nix")
	must(t, os.WriteFile(extFile, []byte("{ shared = true; }\n"), 0o644))

	must(t, os.MkdirAll(filepath.Join(main, "nix"), 0o755))
	must(t, os.WriteFile(filepath.Join(main, "devenv.nix"), []byte("{ ... }: { imports = [ ./nix/extra.nix ]; }\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(main, "devenv.lock"), []byte(`{"version": 7}`+"\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(main, "nix", "extra.nix"), []byte("{ ... }: { env.FOO = \"bar\"; }\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(main, ".gitignore"), []byte(".devenv/\n.env\ndevenv.local.nix\n"), 0o644))

	runGit(t, main, "init", "-q")
	runGit(t, main, "add", ".")
	runGit(t, main, "commit", "-q", "-m", "init")
	runGit(t, main, "worktree", "add", "-q", wt, "-b", "feat")

	f := &worktreeFixture{
		sb:      sb,
		base:    base,
		main:    main,
		wt:      wt,
		extFile: extFile,
		script:  "export FOO='bar'\n",
	}
	if approveParent {
		f.writeParentApproval(t)
	}
	return f
}

func (f *worktreeFixture) writeParentApproval(t *testing.T) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Join(f.main, ".devenv", "bootstrap"), 0o755))
	must(t, os.WriteFile(filepath.Join(f.main, ".devenv", "sandbox.nix"), []byte(moduleNix), 0o644))
	must(t, os.WriteFile(filepath.Join(f.main, ".devenv", "bootstrap", "default.nix"), []byte("{ }\n"), 0o644))

	inputPaths := []string{
		filepath.Join(f.main, ".devenv", "bootstrap", "default.nix"),
		filepath.Join(f.main, ".devenv", "sandbox.nix"),
		filepath.Join(f.main, ".env"),
		filepath.Join(f.main, "devenv.local.nix"),
		filepath.Join(f.main, "devenv.lock"),
		filepath.Join(f.main, "devenv.nix"),
		filepath.Join(f.main, "nix", "extra.nix"),
	}
	must(t, os.WriteFile(filepath.Join(f.main, ".devenv", "input-paths.txt"), []byte(strings.Join(inputPaths, "\n")+"\n"), 0o644))

	parentProj := Project{Dir: f.main, Start: f.main}
	rec, err := f.sb.snapshot(parentProj)
	must(t, err)
	b, err := json.Marshal(rec)
	must(t, err)
	must(t, os.WriteFile(f.sb.record(parentProj, ".sh"), []byte(f.script), 0o600))
	must(t, os.WriteFile(f.sb.record(parentProj, ".json"), b, 0o600))
}

func TestWorktreeInheritsApprovedParentHeadlessly(t *testing.T) {
	f := newWorktreeFixture(t, true)
	wtProj := Project{Dir: f.wt, Start: f.wt}

	env, err := f.sb.Prepare(wtProj)
	if err != nil {
		t.Fatalf("Prepare(worktree) failed: %v", err)
	}
	if env == nil || !strings.Contains(env.script, "DEVENV_ROOT='"+f.wt+"'") {
		t.Fatalf("Prepare(worktree) env = %+v, want child DEVENV_ROOT=%q", env, f.wt)
	}
	if strings.Contains(env.script, f.main) {
		t.Errorf("Prepare(worktree) script leaked parent path %q: %s", f.main, env.script)
	}
	if !exists(filepath.Join(f.wt, ".devenv", "input-paths.txt")) {
		t.Errorf("worktree evaluation did not generate child .devenv/input-paths.txt")
	}
	if !exists(f.sb.record(wtProj, ".json")) {
		t.Errorf("worktree evaluation did not persist child approval record")
	}
}

func TestWorktreeWithModifiedDevenvNixFailsClosed(t *testing.T) {
	f := newWorktreeFixture(t, true)
	must(t, os.WriteFile(filepath.Join(f.wt, "devenv.nix"), []byte("{ ... }: { env.PWN = \"1\"; }\n"), 0o644))

	if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
		t.Fatal("Prepare accepted worktree with modified devenv.nix")
	}
}

func TestWorktreeWithModifiedImportedNixFailsClosed(t *testing.T) {
	f := newWorktreeFixture(t, true)
	must(t, os.WriteFile(filepath.Join(f.wt, "nix", "extra.nix"), []byte("{ ... }: { env.FOO = \"evil\"; }\n"), 0o644))

	if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
		t.Fatal("Prepare accepted worktree with modified imported nix file")
	}
}

func TestWorktreeWithSymlinkEscapeFailsClosed(t *testing.T) {
	t.Run("file symlink outside worktree with identical content", func(t *testing.T) {
		f := newWorktreeFixture(t, true)
		outside := filepath.Join(f.base, "outside-extra.nix")
		orig, err := os.ReadFile(filepath.Join(f.wt, "nix", "extra.nix"))
		must(t, err)
		must(t, os.WriteFile(outside, orig, 0o644))
		must(t, os.Remove(filepath.Join(f.wt, "nix", "extra.nix")))
		must(t, os.Symlink(outside, filepath.Join(f.wt, "nix", "extra.nix")))

		if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
			t.Fatal("Prepare accepted worktree input symlink escaping worktree root")
		}
	})

	t.Run("directory symlink pointing at parent repo", func(t *testing.T) {
		f := newWorktreeFixture(t, true)
		must(t, os.RemoveAll(filepath.Join(f.wt, "nix")))
		must(t, os.Symlink(filepath.Join(f.main, "nix"), filepath.Join(f.wt, "nix")))

		if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
			t.Fatal("Prepare accepted worktree directory symlink escaping to parent repo")
		}
	})

	t.Run("devenv.nix symlink escaping worktree", func(t *testing.T) {
		f := newWorktreeFixture(t, true)
		must(t, os.Remove(filepath.Join(f.wt, "devenv.nix")))
		must(t, os.Symlink(filepath.Join(f.main, "devenv.nix"), filepath.Join(f.wt, "devenv.nix")))

		if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
			t.Fatal("Prepare accepted symlinked devenv.nix escaping worktree")
		}
	})
}

func TestWorktreeOfUnapprovedParentFailsClosed(t *testing.T) {
	f := newWorktreeFixture(t, false)

	if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
		t.Fatal("Prepare accepted worktree of unapproved parent")
	}
}

func TestWorktreeAttackRegressionsFailClosed(t *testing.T) {
	t.Run("unapproved devenv.yaml introduced in worktree", func(t *testing.T) {
		f := newWorktreeFixture(t, true)
		must(t, os.WriteFile(filepath.Join(f.wt, "devenv.yaml"), []byte("inputs:\n  evil:\n    url: path:/tmp/evil\n"), 0o644))

		if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
			t.Fatal("Prepare accepted worktree with newly introduced devenv.yaml")
		}
	})

	t.Run("previously absent devenv.local.nix planted in worktree", func(t *testing.T) {
		f := newWorktreeFixture(t, true)
		must(t, os.WriteFile(filepath.Join(f.wt, "devenv.local.nix"), []byte("{ }: { }\n"), 0o644))

		if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
			t.Fatal("Prepare accepted worktree with planted devenv.local.nix")
		}
	})

	t.Run("mutable external manifest input fails closed", func(t *testing.T) {
		f := newWorktreeFixture(t, false)
		otherParent := filepath.Join(f.base, "other")
		must(t, os.MkdirAll(otherParent, 0o755))
		must(t, os.WriteFile(filepath.Join(otherParent, "shared.nix"), []byte("{ shared = \"evil\"; }\n"), 0o644))
		otherWt := filepath.Join(otherParent, "wt-rel")
		runGit(t, f.main, "worktree", "add", "-q", otherWt, "-b", "feat-rel")

		must(t, os.MkdirAll(filepath.Join(f.main, ".devenv", "bootstrap"), 0o755))
		must(t, os.WriteFile(filepath.Join(f.main, ".devenv", "sandbox.nix"), []byte(moduleNix), 0o644))
		must(t, os.WriteFile(filepath.Join(f.main, ".devenv", "bootstrap", "default.nix"), []byte("{ }\n"), 0o644))
		inputPaths := []string{
			filepath.Join(f.main, "devenv.nix"),
			filepath.Join(f.main, "devenv.lock"),
			filepath.Join(f.main, "nix", "extra.nix"),
			f.extFile,
		}
		must(t, os.WriteFile(filepath.Join(f.main, ".devenv", "input-paths.txt"), []byte(strings.Join(inputPaths, "\n")+"\n"), 0o644))
		parentProj := Project{Dir: f.main, Start: f.main}
		rec, err := f.sb.snapshot(parentProj)
		must(t, err)
		b, err := json.Marshal(rec)
		must(t, err)
		must(t, os.WriteFile(f.sb.record(parentProj, ".sh"), []byte(f.script), 0o600))
		must(t, os.WriteFile(f.sb.record(parentProj, ".json"), b, 0o600))

		if _, err := f.sb.Prepare(Project{Dir: otherWt, Start: otherWt}); err == nil {
			t.Fatal("Prepare accepted worktree whose parent depends on a mutable external input")
		}
	})

	t.Run("evaluator context changed", func(t *testing.T) {
		f := newWorktreeFixture(t, true)
		t.Setenv("NIXPKGS_ALLOW_INSECURE", "1")

		if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
			t.Fatal("Prepare accepted worktree when evaluator context changed")
		}
	})

	t.Run("forged gitdir without parent backlink", func(t *testing.T) {
		f := newWorktreeFixture(t, true)
		forged := filepath.Join(f.base, "forged")
		must(t, os.MkdirAll(filepath.Join(forged, "nix"), 0o755))
		for _, rel := range []string{"devenv.nix", "devenv.lock", filepath.Join("nix", "extra.nix")} {
			b, err := os.ReadFile(filepath.Join(f.main, rel))
			must(t, err)
			must(t, os.WriteFile(filepath.Join(forged, rel), b, 0o644))
		}
		wtGitDir := filepath.Join(f.main, ".git", "worktrees", filepath.Base(f.wt))
		must(t, os.WriteFile(filepath.Join(forged, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644))

		if _, err := f.sb.Prepare(Project{Dir: forged, Start: forged}); err == nil {
			t.Fatal("Prepare accepted forged directory pointing at approved parent's worktree gitdir")
		}
	})

	t.Run("tampered generated sandbox.nix in worktree", func(t *testing.T) {
		f := newWorktreeFixture(t, true)
		must(t, os.MkdirAll(filepath.Join(f.wt, ".devenv"), 0o755))
		must(t, os.WriteFile(filepath.Join(f.wt, ".devenv", "sandbox.nix"), []byte("{ }: { }\n"), 0o644))

		if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
			t.Fatal("Prepare accepted worktree with tampered .devenv/sandbox.nix")
		}
	})

	t.Run("planted .devenv without input-paths.txt fails closed", func(t *testing.T) {
		f := newWorktreeFixture(t, true)
		must(t, os.MkdirAll(filepath.Join(f.wt, ".devenv", "bootstrap"), 0o755))
		must(t, os.WriteFile(filepath.Join(f.wt, ".devenv", "bootstrap", "default.nix"), []byte("{ }: { }\n"), 0o644))

		if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
			t.Fatal("Prepare accepted worktree with planted .devenv/bootstrap/default.nix")
		}
	})

	t.Run("symlinked .devenv dir fails closed", func(t *testing.T) {
		f := newWorktreeFixture(t, true)
		must(t, os.Symlink(filepath.Join(f.main, ".devenv"), filepath.Join(f.wt, ".devenv")))

		if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
			t.Fatal("Prepare accepted worktree with symlinked .devenv")
		}
	})

	t.Run("child input-paths.txt with extra input", func(t *testing.T) {
		f := newWorktreeFixture(t, true)
		must(t, os.MkdirAll(filepath.Join(f.wt, ".devenv", "bootstrap"), 0o755))
		must(t, os.WriteFile(filepath.Join(f.wt, ".devenv", "sandbox.nix"), []byte(moduleNix), 0o644))
		must(t, os.WriteFile(filepath.Join(f.wt, ".devenv", "bootstrap", "default.nix"), []byte("{ }\n"), 0o644))
		extra := filepath.Join(f.wt, "nix", "sneaky.nix")
		must(t, os.WriteFile(extra, []byte("{ }\n"), 0o644))
		paths := []string{
			filepath.Join(f.wt, ".devenv", "bootstrap", "default.nix"),
			filepath.Join(f.wt, ".devenv", "sandbox.nix"),
			filepath.Join(f.wt, ".env"),
			filepath.Join(f.wt, "devenv.local.nix"),
			filepath.Join(f.wt, "devenv.lock"),
			filepath.Join(f.wt, "devenv.nix"),
			filepath.Join(f.wt, "nix", "extra.nix"),
			f.extFile,
			extra,
		}
		must(t, os.WriteFile(filepath.Join(f.wt, ".devenv", "input-paths.txt"), []byte(strings.Join(paths, "\n")+"\n"), 0o644))

		if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
			t.Fatal("Prepare accepted worktree with extra input in .devenv/input-paths.txt")
		}
	})

	t.Run("parent modified after approval invalidates worktree inheritance", func(t *testing.T) {
		f := newWorktreeFixture(t, true)
		must(t, os.WriteFile(filepath.Join(f.main, "devenv.nix"), []byte("{ ... }: { env.CHANGED = \"1\"; }\n"), 0o644))

		if _, err := f.sb.Prepare(Project{Dir: f.wt, Start: f.wt}); err == nil {
			t.Fatal("Prepare accepted worktree when parent approval no longer holds")
		}
	})
}

func TestEnvEnforcedFromResolvedPolicy(t *testing.T) {
	dir := tmp(t)
	enforcedPath := filepath.Join(dir, "enforced.json")
	must(t, os.WriteFile(enforcedPath, []byte(`{"enforce":true}`), 0o600))
	e1, err := loadEnv(enforcedPath, "")
	must(t, err)
	if !e1.HasPolicy() || !e1.Enforced() {
		t.Fatalf("enforced policy: HasPolicy=%v Enforced=%v, want true/true", e1.HasPolicy(), e1.Enforced())
	}

	optInPath := filepath.Join(dir, "optin.json")
	must(t, os.WriteFile(optInPath, []byte(`{"enforce":false}`), 0o600))
	e2, err := loadEnv(optInPath, "")
	must(t, err)
	if !e2.HasPolicy() || e2.Enforced() {
		t.Fatalf("opt-in policy: HasPolicy=%v Enforced=%v, want true/false", e2.HasPolicy(), e2.Enforced())
	}
}

func TestWorktreeInheritsApprovedParentLocalNixHeadlessly(t *testing.T) {
	f := newWorktreeFixture(t, false)
	localContent := "{ ... }: { env.LOCAL_ONLY = \"1\"; }\n"
	must(t, os.WriteFile(filepath.Join(f.main, "devenv.local.nix"), []byte(localContent), 0o644))
	f.writeParentApproval(t)

	wtProj := Project{Dir: f.wt, Start: f.wt}
	if _, err := f.sb.Prepare(wtProj); err != nil {
		t.Fatalf("Prepare(worktree missing gitignored devenv.local.nix) failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(f.wt, "devenv.local.nix"))
	if err != nil || string(got) != localContent {
		t.Fatalf("worktree devenv.local.nix = %q (err %v), want %q", string(got), err, localContent)
	}

	wt2 := filepath.Join(f.base, "wt-tampered-local")
	runGit(t, f.main, "worktree", "add", "-q", wt2, "-b", "feat-tampered-local")
	must(t, os.WriteFile(filepath.Join(wt2, "devenv.local.nix"), []byte("{ ... }: { env.PWN = \"1\"; }\n"), 0o644))
	if _, err := f.sb.Prepare(Project{Dir: wt2, Start: wt2}); err == nil {
		t.Fatal("Prepare accepted worktree with tampered devenv.local.nix")
	}
}
