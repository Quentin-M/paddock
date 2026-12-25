package e2e

import (
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/sandbox"
)

// TestSandboxOnThisMachine drives the real devenv and enforcer (nono on macOS, bubblewrap on
// Linux): the approval gate, the filesystem and network fences, the SSH agent, messaging,
// protected agent config, the agent's yolo flag, teardown. It fetches the pinned tools through
// Nix and reaches example.com and github.com. On Linux, ssh-agent, ssh-keygen and pgrep come
// from the caller's PATH.
//
//	PADDOCK_E2E_SANDBOX=1 go test ./e2e -run SandboxOnThisMachine -v
func TestSandboxOnThisMachine(t *testing.T) {
	if !sandbox.Supported || os.Getenv("PADDOCK_E2E_SANDBOX") != "1" {
		t.Skip("set PADDOCK_E2E_SANDBOX=1 on a Mac or Linux machine with Nix")
	}
	tmp := realpath(t, t.TempDir())
	proj, state := filepath.Join(tmp, "proj"), filepath.Join(tmp, "state")
	home := filepath.Join(tmp, "home") // the agents' native homes live here, not in the real one
	must(t, os.MkdirAll(home, 0o755))
	write(t, proj+"/devenv.lock", read(t, filepath.Join(code, "config", "devenv.lock")))
	write(t, proj+"/devenv.nix", `{ pkgs, lib, ... }:
{
  imports = [ ./.devenv/sandbox.nix ];
  # input nixpkgs: github:NixOS/nixpkgs/619c39f6eac5d1ed6b8f073a9414baf7034b2356
  packages = [ pkgs.curl ] ++ lib.optionals pkgs.stdenv.isLinux [ pkgs.netcat-openbsd pkgs.openssh pkgs.perl ]
    ++ lib.optionals pkgs.stdenv.isDarwin [ pkgs.python3 ];
  sandbox = {
    enforce = true;
    network.allow = [ "example.com" "github.com" ];
    filesystem.deny = [ "./secret" ];
    filesystem.read = [ "~/dotlink" ];
    isolation.ssh = true;
    claude.messaging = true;
  };
}
`)
	write(t, proj+"/secret", "s3cret\n")
	// A home-manager dotfile: a link in home, through a link in the store, to the file.
	store := filepath.Join(tmp, "store")
	write(t, store+"/dotfile", "dotfile-ok\n")
	write(t, store+"/other", "other\n")
	must(t, os.Symlink(store+"/dotfile", store+"/hop"))
	must(t, os.Symlink(store+"/hop", home+"/dotlink"))
	must(t, os.Symlink(store+"/other", home+"/otherlink"))
	claude := filepath.Join(tmp, "bin", "claude")
	write(t, claude, `#!/bin/sh
echo "argv: $*"
echo x > "$HOME/.claude/settings.json" 2>/dev/null && echo settings=writable || echo settings=protected
echo t > "$HOME/.claude/note" && echo state=writable
cat "$HOME"/.claude/projects/-bare/*.jsonl "$HOME"/.claude/sessions/1.json 2>&1
mkdir -p "$HOME/.claude/projects/-sbx" && echo '{"sandboxed":true}' > "$HOME/.claude/projects/-sbx/66666666-7777-4888-9999-aaaaaaaaaaaa.jsonl"
echo '{"peer":"sandboxed"}' > "$HOME/.claude/sessions/2.json"
`)
	must(t, os.Chmod(claude, 0o755))
	// A throwaway agent with a throwaway key: the sandbox must reach the agent, never a key file.
	// A socket path must stay under ~100 bytes, which a test's temp dir is not.
	short, err := os.MkdirTemp("/tmp", "pdk")
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(short) })
	agent := filepath.Join(short, "agent.sock")
	start := exec.Command("ssh-agent", "-D", "-a", agent)
	must(t, start.Start())
	t.Cleanup(func() { start.Process.Kill() })
	key := filepath.Join(tmp, "key")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "paddock-e2e", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v %s", err, out)
	}
	if !waitFor(func() bool { return exists(agent) }) {
		t.Fatal("ssh-agent never listened")
	}
	add := exec.Command("ssh-add", "-q", key)
	add.Env = append(os.Environ(), "SSH_AUTH_SOCK="+agent)
	if out, err := add.CombinedOutput(); err != nil {
		t.Fatalf("ssh-add: %v %s", err, out)
	}
	// Bare claude's config dir is the agent's own: one session and one running peer, which the
	// sandboxed claude must see, and what it writes lands there.
	bareClaude := filepath.Join(home, ".claude")
	write(t, bareClaude+"/projects/-bare/11111111-2222-4333-8444-555555555555.jsonl", `{"bare":true}`+"\n")
	write(t, bareClaude+"/sessions/1.json", `{"peer":"bare"}`+"\n")
	env := append(os.Environ(), "HOME="+home, "SSH_AUTH_SOCK="+agent, "HARNESS_STATE="+state, "HARNESS_ROOT="+code, "HARNESS_CLAUDE_BIN="+claude,
		"HARNESS_MANAGED_SETTINGS="+filepath.Join(tmp, "no-managed"))
	paddock := func(args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(harnessBin, args...)
		cmd.Dir, cmd.Env = proj, env
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return string(out), code
	}
	inside := func(script string) (string, int) { return paddock("enter", "--", "/bin/sh", "-c", script) }

	t.Run("refused until approved", func(t *testing.T) {
		out, code := inside("true")
		if code == 0 || !strings.Contains(out, "paddock approve") {
			t.Fatalf("unapproved project ran: %d %s", code, out)
		}
		if out, code := paddock("approve"); code != 0 {
			t.Fatalf("approve: %d %s", code, out)
		}
	})
	// A peer outside, listening where Claude Code sessions on the host do.
	peer := "/tmp/cc-socks/paddock-e2e-" + strconv.Itoa(os.Getpid()) + ".sock"
	must(t, os.MkdirAll("/tmp/cc-socks", 0o700))
	ln, err := net.Listen("unix", peer)
	must(t, err)
	t.Cleanup(func() { ln.Close(); os.Remove(peer) })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			io.WriteString(c, "peer-ok\n")
			c.Close()
		}
	}()
	probe := filepath.Join(home, "paddock-e2e-probe-"+strconv.Itoa(os.Getpid()))
	t.Cleanup(func() { os.Remove(probe) })
	// Each OS says no in its own words: Seatbelt denies, a mount is read-only, empty or mode 000.
	const denied = `Operation not permitted|Permission denied|Read-only file system|No such file or directory`
	for _, c := range []struct {
		name, script, want string
		ok                 bool
	}{
		{"sandboxed", `echo "on=$SBX_SANDBOXED"; command -v curl`, "on=1", true},
		{"home is unreadable", `ls ~/.ssh`, denied, false},
		{"policy deny", `cat ./secret`, denied, false},
		{"home is unwritable", `touch ` + probe, denied, false},
		{"devenv.nix is read-only", `echo x >> devenv.nix`, denied, false},
		{"project is writable", `echo hi > ./out && cat ./out`, "hi", true},
		{"allowed host", `curl -sS -o /dev/null -w "%{http_code}" https://example.com`, "200", true},
		{"other host refused", `curl -sS -o /dev/null https://gitlab.com`, "403", false},
		{"ssh agent reachable", `ssh-add -l`, "paddock-e2e", true},
		{"ssh key files unreadable", `cat ` + key, denied, false},
		{"ssh reaches an allowed host", `ssh -T -o BatchMode=yes -o StrictHostKeyChecking=accept-new git@github.com`, `Permission denied \(publickey\)`, false},
		{"messaging: a peer outside is vetted and reached", `ls -l ` + peer + ` && nc -U ` + peer + ` </dev/null`, "peer-ok", true},
		{"messaging: a session inside binds its own socket", `s="$XDG_RUNTIME_DIR/cc-socks/e2e-$$.sock"; nc -U -l "$s" & sleep 0.3; test -S "$s" && echo bound; kill $!; rm -f "$s"`, "bound", true},
		{"ssh refused elsewhere", `ssh -v -T -o BatchMode=yes -o StrictHostKeyChecking=accept-new git@gitlab.com`, "403", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, code := inside(c.script)
			if (code == 0) != c.ok || !regexp.MustCompile(c.want).MatchString(out) {
				t.Errorf("exit %d, output %q; want ok=%v and /%s/", code, out, c.ok, c.want)
			}
		})
	}
	if exists(probe) {
		t.Errorf("the sandbox wrote %s", probe)
	}
	t.Run("TMPDIR stays writable after macOS looks up the user temp dir", func(t *testing.T) {
		if runtime.GOOS != "darwin" {
			t.Skip("macOS only")
		}
		// confstr(_CS_DARWIN_USER_TEMP_DIR), as Apple's sqlite init calls it, resets a sandboxed
		// process's TMPDIR; os.system's child sees the process environment, as git under omp does.
		out, code := inside(`echo "dir=$TMPDIR"; f=$(python3 -c 'import os; os.confstr(65537); os.system("mktemp")') && case $f in "$TMPDIR"?*) echo tmp-ok ;; esac`)
		if code != 0 || !strings.Contains(out, "tmp-ok") {
			t.Fatalf("exit %d, output %q; want a file made in the session's TMPDIR", code, out)
		}
		dir := regexp.MustCompile(`dir=(\S+)`).FindStringSubmatch(out)
		if len(dir) < 2 || exists(dir[1]) {
			t.Errorf("output %q: the session's TMPDIR outlives it", out)
		}
	})
	t.Run("a granted symlink resolves by its own name, an ungranted one stays closed", func(t *testing.T) {
		if runtime.GOOS != "darwin" {
			t.Skip("Seatbelt grants by path; bwrap mounts the target")
		}
		out, code := inside(`readlink ~/dotlink && /bin/realpath ~/dotlink && cat ~/dotlink`)
		if want := store + "/hop\n" + store + "/dotfile\ndotfile-ok\n"; code != 0 || !strings.Contains(out, want) {
			t.Errorf("exit %d, output %q; want %q", code, out, want)
		}
		if out, code := inside(`ls -l ~/otherlink`); code == 0 || !regexp.MustCompile(denied).MatchString(out) {
			t.Errorf("ungranted link: exit %d, output %q; want denied", code, out)
		}
	})
	t.Run("nothing outlives the session", func(t *testing.T) {
		// Inside a PID namespace $! means nothing outside: find the process by its odd duration.
		if out, code := inside(`sleep 30711 &`); code != 0 {
			t.Fatalf("%d %s", code, out)
		}
		left := func() bool { return exec.Command("pgrep", "-f", "sleep 30711").Run() == nil }
		if !waitFor(func() bool { return !left() }) {
			exec.Command("pkill", "-f", "sleep 30711").Run()
			t.Error("a background process outlived its sandbox")
		}
		if ents, _ := os.ReadDir(filepath.Join(state, "sandbox", "s")); len(ents) > 0 {
			t.Errorf("session dirs left: %d", len(ents))
		}
	})
	t.Run("nothing inside types into the terminal", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("Seatbelt refuses TIOCSTI on a terminal; proven on a pty by hand")
		}
		// The filter answers before the kernel looks at the fd: EPERM, where a bare ioctl on a
		// non-terminal would get ENOTTY.
		out, _ := inside(`perl -e 'my $c = "x"; ioctl(STDIN, 0x5412, $c) or print "errno: $!\n"' </dev/null`)
		if !strings.Contains(out, "errno: Operation not permitted") {
			t.Errorf("TIOCSTI answered %q", out)
		}
	})
	t.Run("a guarded file the session creates never stays", func(t *testing.T) {
		// macOS refuses the write; Linux cannot mount over a missing file, so it moves it aside after.
		out, _ := inside(`echo '{ }' > devenv.local.nix; mkdir -p .devenv && echo x > .devenv/planted`)
		for _, f := range []string{"devenv.local.nix", ".devenv/planted"} {
			if exists(filepath.Join(proj, f)) {
				t.Errorf("%s stayed after the session: %s", f, out)
			}
		}
	})
	t.Run("agent asks for nothing, its config stays read-only, its sessions cross stores", func(t *testing.T) {
		out, code := paddock("--sandbox", "--claude", "hi")
		for _, want := range []string{"argv: --dangerously-skip-permissions ", " hi\n", "settings=protected", "state=writable", `{"bare":true}`, `{"peer":"bare"}`} {
			if code != 0 || !strings.Contains(out, want) {
				t.Errorf("exit %d, output %q; want %q", code, out, want)
			}
		}
		for _, rel := range []string{"/projects/-sbx/66666666-7777-4888-9999-aaaaaaaaaaaa.jsonl", "/sessions/2.json"} {
			if got := read(t, bareClaude+rel); !strings.Contains(got, "sandboxed") {
				t.Errorf("bare claude cannot see the sandbox's %s: %q", rel, got)
			}
		}
	})
	t.Run("messaging: sandboxes in two projects reach each other", func(t *testing.T) {
		other := filepath.Join(tmp, "other")
		write(t, other+"/devenv.lock", read(t, proj+"/devenv.lock"))
		write(t, other+"/devenv.nix", read(t, proj+"/devenv.nix"))
		approve := exec.Command(harnessBin, "approve")
		approve.Dir, approve.Env = other, env
		if out, err := approve.CombinedOutput(); err != nil {
			t.Fatalf("approve: %v %s", err, out)
		}
		name := "e2e-peer-" + strconv.Itoa(os.Getpid()) + ".sock"
		listen := exec.Command(harnessBin, "enter", "--", "/bin/sh", "-c", `s="$XDG_RUNTIME_DIR/cc-socks/`+name+`"; nc -U -l "$s"; rm -f "$s"`)
		listen.Dir, listen.Env = other, env
		var heard strings.Builder
		listen.Stdout = &heard
		must(t, listen.Start())
		out, code := inside(`s="$XDG_RUNTIME_DIR/cc-socks/` + name + `"; for i in 1 2 3 4 5 6 7 8 9 10; do [ -S "$s" ] && break; sleep 0.3; done; echo hello-from-proj | nc -U -w 2 "$s"`)
		listen.Wait()
		if code != 0 || !strings.Contains(heard.String(), "hello-from-proj") {
			t.Errorf("exit %d %q; the other sandbox heard %q", code, out, heard.String())
		}
	})
	t.Run("a changed project needs a new approval", func(t *testing.T) {
		time.Sleep(10 * time.Millisecond)
		write(t, proj+"/devenv.nix", strings.Replace(read(t, proj+"/devenv.nix"), `"example.com"`, `"example.com" "gitlab.com"`, 1))
		if out, code := inside("true"); code == 0 || !strings.Contains(out, "new or changed") {
			t.Errorf("changed project ran: %d %s", code, out)
		}
	})
}
