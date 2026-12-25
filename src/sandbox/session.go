package sandbox

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Session is one command in a project's environment.
type Session struct {
	Argv    []string // nil: an interactive zsh
	Env     []string // the command's environment, KEY=VALUE; nil is this process's
	Grants  Grants   // what the command needs beyond the project's policy
	Hook    bool     // started by the cd hook: leaving the project ends the session
	Sandbox bool     // force sandbox even when the project does not set sandbox.enforce
}

// Run runs the session and tears it down: inside nono when e is sandboxed, on the host otherwise.
// It returns the command's exit status.
func (s *Sandbox) Run(p Project, e *Env, sess Session) (int, error) {
	bash, err := s.tool("bash")
	if err != nil {
		return 1, err
	}
	scratch, err := s.scratch()
	if err != nil {
		return 1, err
	}
	// These come from the project's evaluation: a runtime directory outside our own state would
	// be a writable path the policy never showed.
	runtimeDir := envVar(e.script, "DEVENV_RUNTIME")
	if !strings.HasPrefix(runtimeDir, scratch+"/run/") || filepath.Clean(runtimeDir) != runtimeDir || unquotable(runtimeDir) != nil {
		return 1, fmt.Errorf("sandbox: devenv's runtime directory %q is outside %s/run", runtimeDir, scratch)
	}
	taskFile := envVar(e.script, "DEVENV_TASK_FILE")
	if taskFile != "" && !storePath.MatchString(taskFile) {
		return 1, fmt.Errorf("sandbox: task file %q is not in the nix store", taskFile)
	}
	tasks, up, err := taskScript(taskFile)
	if err != nil {
		return 1, err
	}
	sandboxed := (sess.Sandbox && e.HasPolicy()) || e.Enforced()

	var records string
	if sandboxed {
		if records, err = s.records(); err != nil {
			return 1, err
		}
		s.reap(scratch, records)
	}

	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return 1, err
	}
	sid := hex.EncodeToString(raw)
	name := "sbx-" + regexp.MustCompile(`[^A-Za-z0-9._-]`).ReplaceAllString(filepath.Base(p.Dir), "_") + "-" + sid
	dir := filepath.Join(s.root, "s", name)
	for _, d := range []string{"tmp", "cache", "state", "data", "bin", "zdot"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return 1, err
		}
	}
	if err := os.MkdirAll(filepath.Join(scratch, name), 0o700); err != nil {
		return 1, err
	}
	if err := os.WriteFile(filepath.Join(s.root, "live", name), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return 1, err
	}
	defer s.end(name, scratch, records)
	tmp, tmpEnv := filepath.Join(dir, "tmp"), [][2]string(nil)
	if sandboxed {
		if tmp, tmpEnv, err = sessionTmp(dir, name); err != nil {
			return 1, err
		}
		if err := unquotable(tmp); err != nil {
			return 1, err
		}
	}
	// Ctrl-C and Ctrl-\ belong to the command inside; the launcher lives on to tear down.
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	go func() {
		for sig := range signals {
			if sig == syscall.SIGTERM || sig == syscall.SIGHUP {
				s.end(name, scratch, records)
				os.Exit(130)
			}
		}
	}()

	zdot, err := s.zsh(dir, sess.Hook)
	if err != nil {
		return 1, err
	}
	shell, err := exec.LookPath("zsh")
	if err != nil {
		return 1, err
	}
	if shell, err = filepath.EvalSymlinks(shell); err != nil {
		return 1, err
	}
	// The command reaches paddock as `paddock` inside, so an agent starts from a sandboxed shell.
	if err := os.Symlink(s.self, filepath.Join(dir, "bin", "paddock")); err != nil {
		return 1, err
	}
	if !sandboxed {
		if err := s.writeOmpLauncher(dir); err != nil {
			return 1, err
		}
	}
	if up != "" {
		if err := os.WriteFile(filepath.Join(dir, "bin", "up"), []byte(up), 0o700); err != nil {
			return 1, err
		}
	}
	env := sess.Env
	if env == nil {
		env = os.Environ()
	}
	// ssh inside reaches its host through the session proxy, with the host's agent. git finds this
	// ssh whatever PATH the project sets.
	agent := ""
	if sandboxed && e.policy.Isolation.Ssh {
		if agent = lookup(env, "SSH_AUTH_SOCK"); agent == "" || unquotable(agent) != nil {
			fmt.Fprintln(os.Stderr, "sbx: isolation.ssh: no usable SSH_AUTH_SOCK, ssh has no agent inside")
			agent = ""
		} else {
			agent = canonical(agent)
		}
		bin := "/usr/bin/ssh"
		if found, err := exec.LookPath("ssh"); err == nil {
			if found, err = filepath.EvalSymlinks(found); err == nil {
				bin = found
			}
		}
		// In a Linux user namespace the system's root-owned ssh config shows as nobody's, which ssh
		// refuses: read the user's own config only.
		config := ""
		if runtime.GOOS == "linux" {
			config = "-F /dev/null "
			if exists(s.home + "/.ssh/config") {
				config = "-F " + shq(s.home+"/.ssh/config") + " "
			}
		}
		ssh := strings.NewReplacer("@SELF@", shq(s.self), "@SSH@", shq(bin), "@CONFIG@", config).Replace(sshScript)
		if err := os.WriteFile(filepath.Join(dir, "bin", "ssh"), []byte(ssh), 0o700); err != nil {
			return 1, err
		}
	}

	exports := [][2]string{{"XDG_RUNTIME_DIR", scratch + "/run"}, {"SHELL", shell}, {"ZDOTDIR", dir + "/zdot"},
		{"SBX_SESSION", sid}, {"SBX_DIR", dir}, {"SBX_PROJECT", p.Dir}, {"SBX_START", p.Start},
		{"SBX_LAUNCHER", strconv.Itoa(os.Getpid())}}
	if sandboxed {
		base, err := s.basePath()
		if err != nil {
			return 1, err
		}
		if runtime.GOOS == "linux" {
			exports = append(exports, [2]string{"SBX_PIDNS", "1"})
		}
		exports = append(exports, [2]string{"SBX_SANDBOXED", "1"}, [2]string{"SBX_BASE_PATH", base},
			[2]string{"TMPDIR", tmp}, [2]string{"XDG_CACHE_HOME", dir + "/cache"},
			[2]string{"XDG_STATE_HOME", dir + "/state"}, [2]string{"XDG_DATA_HOME", dir + "/data"},
			[2]string{"CLAUDE_CODE_TMPDIR", tmp},
			// Installers that ignore XDG keep their caches in the session too.
			[2]string{"npm_config_cache", dir + "/cache/npm"}, [2]string{"PIP_CACHE_DIR", dir + "/cache/pip"})
		exports = append(exports, tmpEnv...)
		if e.policy.Isolation.Ssh {
			exports = append(exports, [2]string{"GIT_SSH", dir + "/bin/ssh"})
		}
	}
	var export strings.Builder
	for _, kv := range exports {
		export.WriteString("export " + kv[0] + "=" + shq(kv[1]) + "\n")
	}
	files := map[string]string{"session.sh": export.String(), "env.sh": e.script, "tasks.sh": tasks, "supervisor.sh": supervisor}

	argv := sess.Argv
	if len(argv) == 0 {
		argv = []string{shell, "-i"}
		// The one sign of where the shell is: a prompt prefix would upset zsh's own width
		// arithmetic. $SBX_SESSION is set inside for a prompt that wants to show it.
		where, mode := p.Dir, "devenv shell (host)"
		if strings.HasPrefix(where, s.home+"/") {
			where = "~" + where[len(s.home):]
		}
		if sandboxed {
			mode = "sandbox active"
		}
		fmt.Fprintf(os.Stderr, "sbx: %s: %s\n", mode, where)
	}
	run := append([]string{bash, "--noprofile", "--norc", "-c", `source "$0/supervisor.sh"`, dir}, argv...)

	var enc *enclosure
	if sandboxed {
		var inputs []string
		if list, err := os.ReadFile(p.Dir + "/.devenv/input-paths.txt"); err == nil {
			inputs = strings.Split(string(list), "\n")
		}
		var sockets []string
		if e.policy.Claude.Messaging {
			for _, d := range sess.Grants.Sockets {
				if rest, ok := strings.CutPrefix(d, "$XDG_RUNTIME_DIR/"); ok {
					// The sandboxes' own, and on Linux the host's: sessions there bind under it.
					d = filepath.Join(scratch, "run", rest)
					if host := lookup(env, "XDG_RUNTIME_DIR"); host != "" && runtime.GOOS == "linux" {
						sockets = append(sockets, filepath.Join(host, rest))
					}
				}
				sockets = append(sockets, d)
			}
			for _, d := range sockets {
				// The first session to message creates the directory, private as its owner would.
				if err := os.MkdirAll(d, 0o700); err != nil {
					return 1, err
				}
			}
		}
		l := layout{home: s.home, project: p.Dir, self: s.self, dir: dir, tmp: strings.TrimSuffix(tmp, "/"), runtime: runtimeDir,
			zdot: zdot, inputs: inputs, sockets: sockets}
		in := encloseIn{p: p, e: e, sess: sess, l: l, name: name, sid: sid, scratch: scratch, records: records, agent: agent,
			run: run, env: env}
		if runtime.GOOS == "linux" {
			enc, err = s.bwrapEnclose(in)
		} else {
			enc, err = s.nonoEnclose(in)
		}
		if err != nil {
			return 1, err
		}
		run, env = enc.run, enc.env
		for f, c := range enc.files {
			files[f] += c
		}
	}
	for file, content := range files {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
			return 1, err
		}
	}

	cmd := exec.Command(run[0], run[1:]...)
	cmd.Dir, cmd.Env = p.Dir, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if enc != nil {
		cmd.ExtraFiles = enc.extra
	}
	code, err := exitCode(cmd.Run())
	if enc != nil {
		// The reaper inside marks the moment it kills what the session left running.
		for i := 0; i < 600 && !exists(dir+"/reaped"); i++ {
			time.Sleep(5 * time.Millisecond)
		}
		enc.done(cmd.Process)
	}
	if err != nil {
		return 1, err
	}
	if b, err := os.ReadFile(dir + "/rc"); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n >= 0 && n <= 255 {
			code = n
		}
	}
	// The shell left its project: tell the hook outside where to follow. A place that does not
	// exist sends it back here, and so back into the project.
	if target, err := os.ReadFile(dir + "/exit-dir"); sess.Hook && err == nil {
		if st, err := os.Stat(string(target)); err != nil || !st.IsDir() {
			fmt.Fprintf(os.Stderr, "cd: no such directory: %s\n", target)
			target = []byte(p.Start)
		}
		os.WriteFile(s.followFile(), target, 0o600)
	}
	return code, nil
}

// OmpLauncher is the name omp starts under in a project's shell on the host. omp tells the terminal
// to restart it by that name (OSC 7577), so after a crash it comes back inside the project's
// environment. A sandboxed omp gets no OSC 7577 token: what it reports would run on the host.
func (s *Sandbox) OmpLauncher() string { return filepath.Join(s.root, "omp") }

// writeOmpLauncher goes through the session's own dir: sessions start at once after a reboot.
func (s *Sandbox) writeOmpLauncher(dir string) error {
	tmp := filepath.Join(dir, "omp-launcher")
	script := "#!/bin/sh\nexec " + shq(s.entry()) + " herdr omp \"$@\"\n"
	if err := os.WriteFile(tmp, []byte(script), 0o700); err != nil {
		return err
	}
	return os.Rename(tmp, s.OmpLauncher())
}

// zsh makes the session's ZDOTDIR, a writable view of the user's: each of their zsh files linked
// in, so their config finds what it expects and what it creates (a completion dump, say) lands in
// the session. Their config loads only where the policy lets it be read; zsh startup rebuilds
// PATH, so the session rc puts devenv's PATH back on top. History stays in the session.
func (s *Sandbox) zsh(dir string, hook bool) (zdot string, err error) {
	zdot, zs := s.home, dir+"/zdot"
	if z, err := filepath.EvalSymlinks(os.Getenv("ZDOTDIR")); err == nil && z != "" {
		zdot = z
	}
	if err := unquotable(zdot); err != nil {
		return "", err
	}
	entries, _ := os.ReadDir(zdot)
	for _, e := range entries {
		n := e.Name()
		if n == ".zshenv" || n == ".zshrc" || n == ".zsh_history" || zdot == s.home && !strings.HasPrefix(n, ".z") {
			continue
		}
		os.Symlink(zdot+"/"+n, zs+"/"+n)
	}
	rc := func(file string) string {
		return "[[ -r " + shq(zdot+"/"+file) + " ]] && source " + shq(zdot+"/"+file) + "; ZDOTDIR=" + shq(zs) + "\n"
	}
	zshrc := rc(".zshrc") + "path=(${(s.:.)SBX_PATH} $path); typeset -U path; HISTFILE=" + shq(zs+"/.zsh_history") + "\n"
	zshrc += `[[ -n ${SBX_SANDBOXED:-} ]] || function omp { ARGV0=` + shq(s.OmpLauncher()) + ` command omp "$@" }` + "\n"
	if hook {
		zshrc += leaveHook
	}
	// zsh writes here-documents to $TMPPREFIX, /tmp/zsh unless told otherwise, and a sandbox
	// cannot write /tmp. It does not follow TMPDIR, so the session says so before anything loads.
	zshenv := "TMPPREFIX=" + shq(dir+"/tmp/zsh") + "\n" + rc(".zshenv")
	if err := os.WriteFile(zs+"/.zshenv", []byte(zshenv), 0o600); err != nil {
		return "", err
	}
	return zdot, os.WriteFile(zs+"/.zshrc", []byte(zshrc), 0o600)
}

// records is nono's session store, private as nono requires; Linux has none.
func (s *Sandbox) records() (records string, err error) {
	if runtime.GOOS != "darwin" {
		return "", nil
	}
	stateHome := os.Getenv("XDG_STATE_HOME")
	if stateHome == "" {
		stateHome = s.home + "/.local/state"
	}
	if err := os.MkdirAll(stateHome, 0o700); err != nil {
		return "", err
	}
	if stateHome, err = filepath.EvalSymlinks(stateHome); err != nil {
		return "", err
	}
	records = stateHome + "/nono/sessions"
	if err := os.MkdirAll(records, 0o700); err != nil {
		return "", err
	}
	os.Chmod(filepath.Dir(records), 0o700)
	os.Chmod(records, 0o700)
	return records, nil
}

// end removes a session's files and its nono record. A sandbox still running without its
// launcher sees its directory vanish and kills itself (the watchdog in the supervisor).
func (s *Sandbox) end(name, scratch, records string) {
	os.RemoveAll(filepath.Join(s.root, "s", name))
	dropSessionTmp(name)
	os.Remove(filepath.Join(s.root, "live", name))
	os.RemoveAll(filepath.Join(scratch, name))
	if records == "" {
		return
	}
	mine := regexp.MustCompile(`"name":\s*"` + regexp.QuoteMeta(name) + `"`)
	files, _ := filepath.Glob(records + "/*.json")
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && mine.Match(b) {
			os.Remove(f)
		}
	}
}

// dropIntercepts removes the intercept-<pid>-<n> directories nono leaves beside its records, one
// per session that inspected TLS: those of the nono process given, or with none given, the empty
// ones whose process is gone.
func dropIntercepts(records string, nono *os.Process) {
	dirs, _ := filepath.Glob(records + "/intercept-*")
	for _, d := range dirs {
		pid, err := strconv.Atoi(strings.SplitN(strings.TrimPrefix(filepath.Base(d), "intercept-"), "-", 2)[0])
		switch {
		case err != nil:
		case nono != nil && pid == nono.Pid:
			os.RemoveAll(d)
		case nono == nil && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH):
			os.Remove(d)
		}
	}
}

// reap ends sessions whose launcher died without tearing down (kill -9, power loss), and drops
// the records nono wrote for them afterwards. The owner record lives outside the sandbox's reach.
func (s *Sandbox) reap(scratch, records string) {
	live, _ := os.ReadDir(filepath.Join(s.root, "live"))
	for _, e := range live {
		b, _ := os.ReadFile(filepath.Join(s.root, "live", e.Name()))
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err == nil && pid > 0 && !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			continue
		}
		s.end(e.Name(), scratch, records)
	}
	dropIntercepts(records, nil)
	exited := regexp.MustCompile(`"status":\s*"exited"`)
	named := regexp.MustCompile(`"name":\s*"(sbx-[^"]*-[0-9a-f]{16})"`)
	files, _ := filepath.Glob(records + "/*.json")
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil || !exited.Match(b) {
			continue
		}
		if m := named.FindSubmatch(b); m != nil && !exists(filepath.Join(s.root, "live", string(m[1]))) {
			os.Remove(f)
		}
	}
}

// lookup is the value of key in a KEY=VALUE environment.
func lookup(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], key+"="); ok {
			return v
		}
	}
	return ""
}
