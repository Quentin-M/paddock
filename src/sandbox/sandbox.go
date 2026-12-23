// Package sandbox runs a command in a devenv project's environment: inside a sandbox when the
// project sets sandbox.enable (nono on macOS, bubblewrap on Linux), on the host otherwise. Either way the project's nix code is
// evaluated only once its exact state is approved, and everything it runs (tasks, enterShell,
// services) runs in the session, never during evaluation.
//
//	Locate ─▶ Prepare ─▶ Run
//	devenv.nix   approve on change    nono or bwrap (sandboxed), bash (plain), then tear down
package sandbox

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

const (
	// The tools that enforce a sandbox are pinned here, never by a project: devenv, the enforcer
	// and bash from one nixpkgs commit, fetched from the binary cache.
	toolsFlake = "github:NixOS/nixpkgs/619c39f6eac5d1ed6b8f073a9414baf7034b2356"
	// A project opts into the sandbox options by importing the module this package writes.
	modulePath = ".devenv/sandbox.nix"
	// Days nono keeps a session's audit record.
	auditDays = "30"
)

//go:embed module.nix
var moduleNix string

// Supported is whether this OS can enforce a sandbox: Seatbelt through nono on macOS, namespaces
// through bubblewrap on Linux. Elsewhere a project still gets its plain devenv environment.
var Supported = runtime.GOOS == "darwin" || runtime.GOOS == "linux"

// Sandbox is one user's sandbox state: approvals, live sessions and the pinned tools.
type Sandbox struct {
	self, home, root string
	shim             string // what the zsh hook calls; self when empty
}

// New opens the state under dir. self is the binary a session links in as `paddock`; shim, when
// set, is what the zsh hook calls instead (it rebuilds the binary on change).
func New(dir, self, shim string) (*Sandbox, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if home, err = filepath.EvalSymlinks(home); err != nil {
		return nil, err
	}
	for _, d := range []string{"run", "s", "live", "approved", "follow", "tools", "default"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return nil, err
		}
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	if self, err = filepath.EvalSymlinks(self); err != nil {
		return nil, err
	}
	s := &Sandbox{self: self, home: canonical(home), root: canonical(root), shim: shim}
	return s, unquotable(s.self, s.home, s.root, shim)
}

// Project is a devenv project: Dir holds devenv.nix, the command starts in Start.
type Project struct{ Dir, Start string }

// Locate finds the nearest devenv.nix at or above start; ok is false when there is none.
func Locate(start string) (p Project, ok bool, err error) {
	if start, err = filepath.EvalSymlinks(start); err != nil {
		return p, false, err
	}
	start = canonical(start)
	for d := start; ; d = filepath.Dir(d) {
		if exists(filepath.Join(d, "devenv.nix")) {
			return Project{Dir: d, Start: start}, true, unquotable(d, start)
		}
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil || filepath.Dir(d) == d {
			return Project{Start: start}, false, nil
		}
	}
}

// Default is the project an agent gets where no devenv.nix is found: nix and lock (a layer's config/devenv.nix and devenv.lock) copied into the state dir, started in start.
// The lock is copied once only: devenv records its pin there, and a rewrite would void the approval.
// local, a layer's config/devenv.local.nix, goes beside them for devenv to merge in; nil removes it.
func (s *Sandbox) Default(nix, lock, local []byte, start string) (Project, error) {
	return s.Owned("default", nix, lock, local, start)
}

// Owned is a project paddock keeps under its state dir by name, as Default does for "default".
func (s *Sandbox) Owned(name string, nix, lock, local []byte, start string) (Project, error) {
	dir := filepath.Join(s.root, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Project{}, err
	}
	if err := writeChanged(filepath.Join(dir, "devenv.nix"), nix); err != nil {
		return Project{}, err
	}
	if local == nil {
		if err := os.Remove(filepath.Join(dir, "devenv.local.nix")); err != nil && !os.IsNotExist(err) {
			return Project{}, err
		}
	} else if err := writeChanged(filepath.Join(dir, "devenv.local.nix"), local); err != nil {
		return Project{}, err
	}
	if !exists(filepath.Join(dir, "devenv.lock")) {
		if err := writeChanged(filepath.Join(dir, "devenv.lock"), lock); err != nil {
			return Project{}, err
		}
	}
	start = canonical(start)
	return Project{Dir: dir, Start: start}, unquotable(start)
}

func writeChanged(path string, data []byte) error {
	if have, err := os.ReadFile(path); err == nil && string(have) == string(data) {
		return nil
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// unquotable rejects strings that cannot sit inside a Seatbelt or shell literal.
func unquotable(values ...string) error {
	for _, v := range values {
		if strings.ContainsAny(v, "\"\\\n") {
			return fmt.Errorf("sandbox: quote, backslash or newline in %q", v)
		}
	}
	return nil
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// Hook is the zsh side, kept to what only a shell can do: notice a cd, start `enter --hook` on
// the terminal, and follow a sandboxed shell that left for another directory.
func (s *Sandbox) Hook() string {
	if os.Getenv("SBX_SESSION") != "" {
		return ""
	}
	return strings.NewReplacer("@SELF@", shq(s.entry()), "@FOLLOW@", shq(filepath.Join(s.root, "follow"))).Replace(zshHook)
}

// entry is the paddock a shell outside a session runs: paddock.sh, which rebuilds a stale binary.
func (s *Sandbox) entry() string {
	if s.shim != "" {
		return s.shim
	}
	return s.self
}

func (s *Sandbox) followFile() string {
	return filepath.Join(s.root, "follow", strconv.Itoa(os.Getppid()))
}

// ForgetFollow drops the hook's follow note before it looks for a project.
func (s *Sandbox) ForgetFollow() { os.Remove(s.followFile()) }

// Nono hands a command line to nono itself: audit (list, show <id>, verify <id>, cleanup), and
// transcript or replay of a session recorded with sandbox.record. macOS only.
func (s *Sandbox) Nono(args []string) (int, error) {
	if _, ok := tools["nono"]; !ok {
		return 1, errors.New("sandbox: session records are nono's, macOS only")
	}
	nono, err := s.tool("nono")
	if err != nil {
		return 1, err
	}
	cmd := exec.Command(nono, args...)
	cmd.Env = append(os.Environ(), "NONO_NO_UPDATE_CHECK=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return exitCode(cmd.Run())
}

func exitCode(err error) (int, error) {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// scratch is this user's private directory outside the home directory. nono needs its temp files
// there, a Linux session keeps its jail there, and devenv's runtime directory (scratch/run) has to be short: a service's Unix socket
// lives under it, and macOS caps a socket path at 103 bytes.
func (s *Sandbox) scratch() (string, error) {
	dir := scratchRoot + strconv.Itoa(os.Getuid())
	if err := os.MkdirAll(dir+"/run", 0o700); err != nil {
		return "", err
	}
	st, err := os.Stat(dir)
	if err != nil || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) || st.Mode().Perm() != 0o700 {
		return "", fmt.Errorf("sandbox: %s is not a private directory of this user", dir)
	}
	return dir, nil
}

// tool returns a pinned tool, fetching it on first use, as its nix store path: a sandbox reads
// /nix but not the state dir its out-link lives in. SBX_<NAME> overrides it, for tests.
func (s *Sandbox) tool(name string) (string, error) {
	if p := os.Getenv("SBX_" + strings.ToUpper(name)); p != "" {
		return p, nil
	}
	p := filepath.Join(s.root, "tools", name, tools[name][1])
	if !exists(p) {
		if err := s.fetch(name); err != nil {
			return "", err
		}
	}
	return filepath.EvalSymlinks(p)
}

// Tools reports each pinned tool's path, "" for one not fetched yet.
func (s *Sandbox) Tools() map[string]string {
	out := map[string]string{}
	for name, t := range tools {
		if p := filepath.Join(s.root, "tools", name, t[1]); exists(p) {
			out[name] = p
		} else {
			out[name] = ""
		}
	}
	return out
}

func nixBin() (string, error) {
	const system = "/nix/var/nix/profiles/default/bin/nix"
	if exists(system) {
		return system, nil
	}
	if p, err := exec.LookPath("nix"); err == nil {
		return p, nil
	}
	return "", errors.New("sandbox: Nix is not installed (infra/nix provides it), or launch without --sandbox")
}

// fetch realises a tool from the pinned nixpkgs commit. The out-link is a GC root.
func (s *Sandbox) fetch(name string) error {
	nix, err := nixBin()
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "sbx: fetching the pinned %s\n", name)
	cmd := exec.Command(nix, "--extra-experimental-features", "nix-command flakes", "build",
		toolsFlake+"#"+tools[name][0], "--out-link", filepath.Join(s.root, "tools", name))
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sandbox: fetching %s: %w", name, err)
	}
	return nil
}
