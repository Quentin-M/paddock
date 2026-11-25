package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// jail is where a Linux session keeps what bubblewrap mounts from the host.
type jail struct {
	void, voidFile string // an empty directory and file, mode 000, mounted over what the policy denies
	net            string // the launcher's sockets: the proxy, the host's loopback ports
	agent          string // the SSH agent's socket, under isolation.sshAgent
	seccomp        bool   // fd 3 holds terminalFilter
	newSession     bool   // no filter, and the kernel lets a process push keys into its terminal
}

// proxyPort is the loopback port the session proxy answers on inside a Linux sandbox.
const proxyPort = 3128

// bwrapArgs is the bubblewrap command line, Linux: a fresh mount, PID, user and network
// namespace holding the OS, the nix store, the project and exactly the policy's and grants' paths.
// Each mount comes after its parent's, so a read-only one over a writable directory holds. It
// also returns what no mount can hold, checked after the session instead: a mount needs a target
// that exists and is no symlink.
func bwrapArgs(bwrap string, l layout, p *Policy, a *access, j jail) (argv []string, after *afterward) {
	after = &afterward{links: map[string]string{}}
	argv = []string{bwrap, "--die-with-parent", "--unshare-user", "--unshare-pid", "--unshare-net", "--unshare-uts",
		"--unshare-cgroup-try"}
	if !p.Isolation.Ipc {
		argv = append(argv, "--unshare-ipc")
	}
	if j.seccomp {
		argv = append(argv, "--seccomp", "3")
	} else if j.newSession {
		argv = append(argv, "--new-session")
	}
	add := func(flag string, paths ...string) {
		for _, path := range paths {
			argv = append(argv, flag, path, path)
		}
	}
	for _, d := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/lib32", "/etc", "/sys", "/nix"} {
		argv = append(argv, "--ro-bind-try", d, d)
	}
	argv = append(argv, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--tmpfs", "/run")
	// NixOS keeps its system profile and setuid wrappers here.
	add("--ro-bind-try", "/run/current-system", "/run/booted-system")

	add("--ro-bind", a.readDirs...)
	add("--ro-bind", a.readFiles...)
	add("--bind", l.dir, l.runtime, l.project)
	add("--bind", a.writeDirs...)
	add("--bind", a.writeFiles...)
	add("--bind", l.sockets...)
	add("--ro-bind", j.net)
	if j.agent != "" {
		add("--bind-try", j.agent)
	}
	if !p.Isolation.Nix.Daemon {
		argv = append(argv, "--ro-bind-try", j.void, "/nix/var/nix/daemon-socket")
	}

	// Read-only over the writable mounts: the project's guards, then what the agents load.
	guard := func(paths []string) {
		for _, path := range paths {
			switch st, err := os.Lstat(path); {
			case err != nil:
				after.missing = append(after.missing, path)
			case st.Mode()&os.ModeSymlink != 0:
				after.links[path], _ = os.Readlink(path)
			default:
				add("--ro-bind", path)
			}
		}
	}
	// .devenv stays writable for the link devenv's env script remakes on every entry (run) and
	// for state; everything else in it is read-only, and an entry the session adds is moved aside.
	devenv := l.project + "/.devenv"
	for _, d := range a.guardDirs {
		if d != devenv {
			guard([]string{d})
			continue
		}
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if n := e.Name(); n != "run" && n != "state" {
				guard([]string{d + "/" + n})
			}
		}
		after.watch = append(after.watch, d)
	}
	guard(a.guardFiles)
	guard(a.protectDirs)
	guard(a.protectFiles)
	for _, path := range append([]string{l.zdot + "/.zsh_history"}, a.denied...) {
		switch st, err := os.Stat(path); {
		case err != nil:
		case st.IsDir():
			argv = append(argv, "--ro-bind", j.void, path)
		default:
			argv = append(argv, "--ro-bind", j.voidFile, path)
		}
	}
	// Whatever no mount covers is the empty root bubblewrap made: read-only too.
	argv = append(argv, "--remount-ro", "/", "--chdir", l.project, "--")
	return argv, after
}

// bwrapEnv is the environment a Linux sandbox starts with: the variables the policy and the grants
// let in, the secrets, and the session proxy.
func bwrapEnv(env []string, a *access, secrets map[string]string) []string {
	allowed := map[string]bool{}
	for _, k := range a.env {
		allowed[k] = true
	}
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if allowed[k] && !proxyVar[k] {
			out = append(out, kv)
		}
	}
	for k, v := range secrets {
		out = append(out, k+"="+v)
	}
	proxy := "http://127.0.0.1:" + strconv.Itoa(proxyPort)
	for k := range proxyVar {
		out = append(out, k+"="+proxy)
	}
	return append(out, "NO_PROXY=localhost,127.0.0.1", "no_proxy=localhost,127.0.0.1", "NODE_USE_ENV_PROXY=1")
}

var proxyVar = map[string]bool{"HTTP_PROXY": true, "HTTPS_PROXY": true, "http_proxy": true, "https_proxy": true, "ALL_PROXY": true}

// afterward is what a Linux session is checked for once it ends: what no mount could hold.
type afterward struct {
	missing []string          // protected paths absent before: moved aside if the session made them
	watch   []string          // directories whose new entries are moved aside
	links   map[string]string // protected symlinks and their targets: put back if repointed
	before  map[string]bool   // what the watched directories held
}

func (af *afterward) snapshot() {
	af.before = map[string]bool{}
	for _, d := range af.watch {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			af.before[d+"/"+e.Name()] = true
		}
	}
}

// restore undoes what the session did to paths it may not write, and says what it found.
func (af *afterward) restore(sid string) []string {
	var notes []string
	fresh := slices.Clone(af.missing)
	for _, d := range af.watch {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if path := d + "/" + e.Name(); !af.before[path] && e.Name() != "run" && e.Name() != "state" {
				fresh = append(fresh, path)
			}
		}
	}
	for _, path := range fresh {
		if _, err := os.Lstat(path); err != nil {
			continue
		}
		if to := path + ".sbx-quarantine-" + sid; os.Rename(path, to) == nil {
			notes = append(notes, "made "+path+": moved to "+to)
		}
	}
	for path, target := range af.links {
		if now, err := os.Readlink(path); err == nil && now == target {
			continue
		}
		os.Remove(path)
		if os.Symlink(target, path) == nil {
			notes = append(notes, "repointed "+path+": put back")
		}
	}
	return notes
}

func voidPaths(dir string) (void, voidFile string, err error) {
	void, voidFile = filepath.Join(dir, "void"), filepath.Join(dir, "void-file")
	if err := os.MkdirAll(void, 0o700); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(voidFile, nil, 0o600); err != nil {
		return "", "", err
	}
	return void, voidFile, errors.Join(os.Chmod(void, 0), os.Chmod(voidFile, 0))
}
