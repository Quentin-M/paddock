package sandbox

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// enclosure is a session's first process wrapped in this OS's sandbox.
type enclosure struct {
	run, env []string
	files    map[string]string   // appended to the session's files of the same name
	extra    []*os.File          // the command's fds from 3 on
	done     func(p *os.Process) // after the command ended and the reaper ran
}

type encloseIn struct {
	p                                  Project
	e                                  *Env
	sess                               Session
	l                                  layout
	name, sid, scratch, records, agent string
	run, env                           []string
}

// nonoEnclose is macOS: nono under Seatbelt, with nono's proxy as the way out. nono keeps one
// record per session under XDG_STATE_HOME. It grants the sandbox its proxy's CA by resolved path:
// hand it a resolved one.
func (s *Sandbox) nonoEnclose(in encloseIn) (*enclosure, error) {
	nono, err := s.tool("nono")
	if err != nil {
		return nil, err
	}
	prof, links, err := profile(in.l, in.e.policy, in.sess.Grants)
	if err != nil {
		return nil, err
	}
	for _, l := range links {
		os.Symlink(l[0], l[1])
	}
	argv := []string{nono, "run", "-s", "--no-diagnostics", "--allow-cwd", "--no-rollback", "--name", in.name,
		"--profile", in.l.dir + "/profile.json", "--allow-unix-socket-subtree-bind", in.l.dir,
		"--allow-unix-socket-subtree-bind", in.l.runtime}
	if in.e.policy.Isolation.Nix.Daemon {
		if socket, err := filepath.EvalSymlinks("/nix/var/nix/daemon-socket/socket"); err == nil {
			argv = append(argv, "--allow-unix-socket", socket)
		}
	}
	if in.agent != "" {
		argv = append(argv, "--allow-unix-socket", in.agent)
	}
	for _, d := range in.l.sockets {
		argv = append(argv, "--allow-unix-socket-dir-bind", canonical(d))
	}
	// A recording needs a terminal; a scripted command has none.
	if in.e.policy.Record && isTerminal(os.Stdin) {
		argv = append(argv, "--record")
	}
	stateHome := filepath.Dir(filepath.Dir(in.records))
	return &enclosure{
		run: append(append(argv, "--"), in.run...),
		env: append(slices.Clip(in.env), "NONO_NO_UPDATE_CHECK=1", "XDG_STATE_HOME="+stateHome,
			"TMPDIR="+in.scratch+"/"+in.name),
		files: map[string]string{"profile.json": string(prof)},
		done: func(p *os.Process) {
			dropIntercepts(in.records, p)
			// Old audit records go, off the path of anyone waiting for a prompt.
			prune := exec.Command(nono, "-s", "audit", "cleanup", "--older-than", auditDays)
			prune.Env = append(os.Environ(), "NONO_NO_UPDATE_CHECK=1")
			prune.Start()
		},
	}, nil
}

// bwrapEnclose is Linux: bubblewrap namespaces, with the launcher's own proxy as the way out. The
// network namespace holds loopback only; a bridge inside joins its ports to Unix sockets the
// launcher serves outside.
func (s *Sandbox) bwrapEnclose(in encloseIn) (*enclosure, error) {
	p := in.e.policy
	// Keychain, clipboard and 1Password only open things; these two promise something Linux does not do.
	for what, on := range map[string]bool{"sandbox.record": p.Record, "network.browser": len(p.Network.Browser) > 0} {
		if on {
			fmt.Fprintf(os.Stderr, "sbx: %s is macOS only; nothing is recorded or opened here\n", what)
		}
	}
	if err := Namespaces(); err != nil {
		return nil, fmt.Errorf("sandbox: %w (or launch with --no-sandbox)", err)
	}
	bwrap, err := s.tool("bwrap")
	if err != nil {
		return nil, err
	}
	jailDir := filepath.Join(in.scratch, in.name)
	void, voidFile, err := voidPaths(jailDir)
	if err != nil {
		return nil, err
	}
	j := jail{void: void, voidFile: voidFile, net: filepath.Join(jailDir, "net"), agent: in.agent}
	// The seccomp filter keeps the terminal shared, Ctrl-C included; without one, the sandbox gets
	// a session of its own where the kernel still honours TIOCSTI.
	var extra []*os.File
	if prog, err := terminalFilter(runtime.GOARCH); err == nil {
		f, err := writeOpen(filepath.Join(jailDir, "seccomp.bpf"), prog)
		if err != nil {
			return nil, err
		}
		extra, j.seccomp = []*os.File{f}, true
	} else {
		j.newSession = tiocsti()
	}
	if err := os.MkdirAll(j.net, 0o700); err != nil {
		return nil, err
	}
	// A guarded directory needs a mount target: an empty one, where git and Claude Code look.
	for _, d := range []string{in.p.Dir + "/.claude", in.p.Dir + "/.git/hooks", in.p.Dir + "/.devenv/state"} {
		if st, err := os.Stat(filepath.Dir(d)); err == nil && st.IsDir() {
			os.Mkdir(d, 0o755)
		}
	}
	a, err := resolve(in.l, p, in.sess.Grants)
	if err != nil {
		return nil, err
	}
	argv, after := bwrapArgs(bwrap, in.l, p, a, j)
	after.snapshot()
	for _, l := range a.links {
		os.Symlink(l[0], l[1])
	}
	secrets, err := opSecrets(a.secrets)
	if err != nil {
		return nil, err
	}

	// Outside: the proxy, and the host's loopback ports the policy opens. Inside: the bridge.
	var listeners []net.Listener
	closeAll := func() {
		for _, l := range listeners {
			l.Close()
		}
	}
	listen := func(network, address string) (net.Listener, error) {
		l, err := net.Listen(network, address)
		if err == nil {
			listeners = append(listeners, l)
		}
		return l, err
	}
	sock := filepath.Join(j.net, "proxy.sock")
	pl, err := listen("unix", sock)
	if err != nil {
		return nil, err
	}
	go (&http.Server{Handler: newGate(a)}).Serve(pl)
	pairs := []string{"tcp:127.0.0.1:" + strconv.Itoa(proxyPort) + "=unix:" + sock}
	for _, port := range p.Network.Ports.Host {
		hs := filepath.Join(j.net, "host-"+strconv.Itoa(port)+".sock")
		l, err := listen("unix", hs)
		if err != nil {
			closeAll()
			return nil, err
		}
		go forward(l, "tcp", "127.0.0.1:"+strconv.Itoa(port))
		pairs = append(pairs, "tcp:127.0.0.1:"+strconv.Itoa(port)+"=unix:"+hs)
	}
	for _, port := range p.Network.Ports.Sandbox {
		ss := filepath.Join(in.l.dir, "sandbox-"+strconv.Itoa(port)+".sock")
		l, err := listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("sandbox: network.ports.sandbox %d: %w", port, err)
		}
		go forward(l, "unix", ss)
		pairs = append(pairs, "unix:"+ss+"=tcp:127.0.0.1:"+strconv.Itoa(port))
	}
	quoted := make([]string, len(pairs))
	for i, pr := range pairs {
		quoted[i] = shq(pr)
	}
	bridge := shq(s.self) + ` bridge "$SBX_DIR/bridge-ready" ` + strings.Join(quoted, " ") + " >/dev/null 2>&1 &\n" +
		`for _i in {1..500}; do [[ -e $SBX_DIR/bridge-ready ]] && break; sleep 0.01; done` + "\n"
	return &enclosure{
		run:   append(argv, in.run...),
		env:   bwrapEnv(in.env, a, secrets),
		files: map[string]string{"bridge.sh": bridge},
		extra: extra,
		done: func(*os.Process) {
			closeAll()
			for _, f := range extra {
				f.Close()
			}
			for _, note := range after.restore(in.sid) {
				fmt.Fprintf(os.Stderr, "sbx: the session %s; review it\n", note)
			}
		},
	}, nil
}

// tiocsti reports whether this kernel lets a process type into its terminal: before Linux 6.2,
// or with dev.tty.legacy_tiocsti set. A sandbox then gets a session of its own.
func tiocsti() bool {
	b, err := os.ReadFile("/proc/sys/dev/tty/legacy_tiocsti")
	return err != nil || strings.TrimSpace(string(b)) != "0"
}

func writeOpen(path string, data []byte) (*os.File, error) {
	if err := os.WriteFile(path, data, 0o400); err != nil {
		return nil, err
	}
	return os.Open(path)
}

// opSecrets resolves the policy's 1Password references on the host, for this session only.
func opSecrets(refs map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for ref, name := range refs {
		v, err := exec.Command("op", "read", "--no-newline", ref).Output()
		if err != nil {
			return nil, fmt.Errorf("sandbox: secret %s: op read failed: %w", name, err)
		}
		out[name] = string(v)
	}
	return out, nil
}
