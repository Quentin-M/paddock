package sandbox

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// Policy is what module.nix renders. A project could forge the file, so every value is checked
// again here before it reaches the profile.
type Policy struct {
	Enforce    bool
	Filesystem struct{ Read, Write, List, Deny []string }
	Network    struct {
		Allow   []string
		Browser []string
		Ports   struct{ Host, Sandbox []int }
	}
	Record    bool
	Env       struct{ Pass []string }
	Secrets   map[string]string
	Isolation struct {
		Clipboard, Keychain, Ipc, Ssh, Github, Aws, Kube bool
		OnePassword                                      bool `json:"1password"`
		Nix                                              struct{ Daemon bool }
	}
	Claude struct{ Messaging bool }
}

// Grants is what the command needs beyond the project's policy: the agents' binaries, state and
// logins. Paths are absolute host paths, files or directories.
type Grants struct {
	Read     []string
	Write    []string
	Protect  []string // never writable, whatever else grants them: config an agent loads at startup
	Hosts    []string // reachable whole
	Origins  []string // the browser may open, macOS
	Loopback bool     // serve any loopback port: a browser login's callback
	Env      []string // host variables passed in
	// Sockets are the directories where agent sessions bind and reach each other's sockets, to
	// message across the sandbox; $XDG_RUNTIME_DIR/ starts one under the sessions' runtime dir.
	// Open only under claude.messaging.
	Sockets []string
	Deny    []string // neither readable nor writable, whatever else grants them
}

// What gh and git over https reach under isolation.github: the API, uploads, archives, raw files
// and release assets.
var githubHosts = []string{"github.com", "api.github.com", "uploads.github.com", "codeload.github.com",
	"objects.githubusercontent.com", "raw.githubusercontent.com", "release-assets.githubusercontent.com"}

var (
	hostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
	// "host", "host/path" or "METHOD host/path"; a host may start with "*." for its subdomains.
	netRule   = regexp.MustCompile(`^(?:(\*|GET|HEAD|POST|PUT|PATCH|DELETE) )?((?:\*\.)?[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?)(/[^"\\ ]*)?$`)
	originURL = regexp.MustCompile(`^(https://[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]+)?|http://localhost)$`)
	envName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	opRef     = regexp.MustCompile(`^op://[A-Za-z0-9 ._/-]+$`)
	taskName  = regexp.MustCompile(`^[A-Za-z0-9_:.-]+$`)
)

func loadPolicy(path string) (*Policy, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parsePolicy(b)
}

func parsePolicy(b []byte) (*Policy, error) {
	p := new(Policy)
	if err := json.Unmarshal(b, p); err != nil {
		return nil, fmt.Errorf("policy: %w", err)
	}
	match := func(re *regexp.Regexp, kind string, values ...string) error {
		for _, v := range values {
			if !re.MatchString(v) {
				return fmt.Errorf("policy: bad %s %q", kind, v)
			}
		}
		return nil
	}
	if err := match(netRule, "network rule", p.Network.Allow...); err != nil {
		return nil, err
	}
	if err := match(originURL, "origin", p.Network.Browser...); err != nil {
		return nil, err
	}
	if err := match(envName, "variable", p.Env.Pass...); err != nil {
		return nil, err
	}
	for name, ref := range p.Secrets {
		if !envName.MatchString(name) || !opRef.MatchString(ref) {
			return nil, fmt.Errorf("policy: bad secret %s = %q", name, ref)
		}
	}
	return p, nil
}

// expand resolves a policy path: `~` is home, `./` the project. An existing path is named the way
// the kernel names it.
func expand(p, home, project string) (string, error) {
	p, err := spell(p, home, project)
	if err != nil {
		return "", err
	}
	p = canonical(p)
	return p, unquotable(p)
}

// spell is p as a clean absolute path, by the names the policy wrote: symlinks kept.
func spell(p, home, project string) (string, error) {
	switch {
	case p == "~":
		p = home
	case strings.HasPrefix(p, "~/"):
		p = home + p[1:]
	case strings.HasPrefix(p, "./"):
		p = project + p[1:]
	}
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return "", fmt.Errorf("policy: %q is not a clean absolute path", p)
	}
	return p, nil
}

// linkNames are the symlinks a path ends in, itself first, then what each points at, each by its
// directory's kernel name. A grant opens the final target only; lstat and realpath on the name
// the policy wrote also read the links, as zsh's ${f:A} does on a home-manager dotfile.
func linkNames(path string) []string {
	var names []string
	for range 32 { // MAXSYMLINKS
		target, err := os.Readlink(path)
		if err != nil {
			break
		}
		path = filepath.Join(canonical(filepath.Dir(path)), filepath.Base(path))
		names = append(names, path)
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		path = target
	}
	return names
}

// Covers reports whether the policy or the grants let a session read path: the project, or a
// path under a read or write grant. path is named as the kernel names it first, so a path typed
// in another case than the grant still matches it.
func Covers(p Project, pol *Policy, g Grants, home, path string) bool {
	path = canonical(path)
	return under(path, p.Dir) || within(p, home, path, slices.Concat(pol.Filesystem.Read, pol.Filesystem.Write), slices.Concat(g.Read, g.Write))
}

// Writes reports whether the policy or the grants let a session write path: the project, or a
// path under a write grant, and not under a denied or protected one.
func Writes(p Project, pol *Policy, g Grants, home, path string) bool {
	path = canonical(path)
	if within(p, home, path, pol.Filesystem.Deny, g.Protect) {
		return false
	}
	return under(path, p.Dir) || within(p, home, path, pol.Filesystem.Write, g.Write)
}

// within is whether path sits under a policy path in raw or a grant in abs.
func within(p Project, home, path string, raw, abs []string) bool {
	for _, r := range raw {
		if a, err := expand(r, home, p.Dir); err == nil && under(path, a) {
			return true
		}
	}
	return slices.ContainsFunc(abs, func(a string) bool { return under(path, canonical(a)) })
}

func under(path, root string) bool {
	return root != "" && (path == root || strings.HasPrefix(path, root+"/"))
}

// taskScript turns devenv's task file into the commands that precede enterShell, dependencies
// first. The session runs them; devenv itself would run them on the host at evaluation.
func taskScript(file string) (script, up string, err error) {
	var tasks []struct {
		Name            string
		After, Before   []string
		Command, Status *string
		Cwd             *string
		Env             map[string]string
		Input           json.RawMessage
		Type            string
		Process         struct{ Shutdown struct{ Signal int } }
	}
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", "", err
		}
		if err := json.Unmarshal(b, &tasks); err != nil {
			return "", "", fmt.Errorf("%s: %w", file, err)
		}
	}
	index, first := map[string]int{}, map[string][]string{}
	for i, t := range tasks {
		index[t.Name] = i
		first[t.Name] = append(first[t.Name], t.After...)
		for _, b := range t.Before {
			first[b] = append(first[b], t.Name)
		}
	}
	var order []string
	state := map[string]int{}
	var visit func(string) error
	visit = func(name string) error {
		switch state[name] {
		case 1:
			return fmt.Errorf("task %s depends on itself", name)
		case 2:
			return nil
		}
		state[name] = 1
		deps := first[name]
		slices.Sort(deps)
		for _, d := range deps {
			if err := visit(d); err != nil {
				return err
			}
		}
		state[name] = 2
		order = append(order, name)
		return nil
	}
	if err := visit("devenv:enterShell"); err != nil {
		return "", "", err
	}
	var s strings.Builder
	s.WriteString("_sbx_tasks() {\n")
	for _, name := range order {
		i, ok := index[name]
		// devenv:enterShell only hands exports to devenv's own shell; the session applies them itself.
		if !ok || name == "devenv:enterShell" || tasks[i].Command == nil || *tasks[i].Command == "" {
			continue
		}
		t := tasks[i]
		if !taskName.MatchString(name) {
			return "", "", fmt.Errorf("bad task name %q", name)
		}
		s.WriteString("  : >\"$SBX_DIR/exports\"\n  ( ")
		if t.Cwd != nil && *t.Cwd != "" {
			s.WriteString("cd " + shq(*t.Cwd) + " || exit 1; ")
		}
		if t.Status != nil && *t.Status != "" {
			s.WriteString(shq(*t.Status) + " >/dev/null 2>&1 && exit 0; ")
		}
		keys := make([]string, 0, len(t.Env))
		for k := range t.Env {
			if !envName.MatchString(k) {
				return "", "", fmt.Errorf("task %s: bad variable %q", name, k)
			}
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			s.WriteString(k + "=" + shq(t.Env[k]) + " ")
		}
		in := "{}"
		if len(t.Input) > 0 && string(t.Input) != "null" {
			in = string(t.Input)
		}
		s.WriteString(`DEVENV_TASK_EXPORTS_FILE="$SBX_DIR/exports" DEVENV_TASK_OUTPUT_FILE="$SBX_DIR/task-output" DEVENV_TASK_INPUT=` +
			shq(in) + " " + shq(*t.Command) + ` ) >&2 || { echo "sbx: task ` + name + ` failed" >&2; return 1; }` + "\n  _sbx_exports\n")
	}
	s.WriteString("  :\n}\n")
	// devenv's processes (services.postgres and the like) become one command inside: `up`. Each
	// service runs in its own process group, noted with the signal that stops it cleanly.
	var u strings.Builder
	for _, t := range tasks {
		if t.Type != "process" || t.Command == nil || *t.Command == "" {
			continue
		}
		name := t.Name[strings.LastIndex(t.Name, ":")+1:]
		if !taskName.MatchString(name) {
			return "", "", fmt.Errorf("bad process name %q", t.Name)
		}
		signal := t.Process.Shutdown.Signal
		if signal <= 0 {
			signal = int(syscall.SIGTERM)
		}
		u.WriteString("_start " + shq(name) + " " + strconv.Itoa(signal) + " " + shq(*t.Command) + "\n")
	}
	if u.Len() > 0 {
		up = upScript + u.String()
	}
	return s.String(), up, nil
}

// layout is where a sandboxed session lives on the host.
type layout struct {
	home, project, self string
	dir                 string // the session's own directory: tmp, XDG dirs, zdot, scripts
	tmp                 string // the session's TMPDIR, outside dir on macOS: by its /var name, as nono grants nothing for the /private/var one
	runtime             string // devenv's runtime directory, under scratch/run
	zdot                string // the user's zsh config directory
	inputs              []string
	sockets             []string // message socket directories, as the agents name them
}

// access is what a session may touch, resolved to this machine's paths: the policy and the
// grants, without what does not exist here. Each enforcer renders it: nono.go, bwrap.go.
type access struct {
	readDirs, readFiles, writeDirs, writeFiles []string
	listed, denied                             []string
	protectDirs, protectFiles                  []string // what the agents load at startup
	guardFiles, guardDirs                      []string // the project's own: what an approval covers, git's hooks
	links                                      [][2]string
	symlinks                                   []string // granted paths' own symlinks, read-only
	whole                                      map[string]bool                // hosts opened whole
	paths                                      map[string][]map[string]string // hosts opened by method and path
	hosts                                      []string                       // both, sorted
	env, sharedEnv                             []string                       // variables let in; the isolation switches' among them
	secrets                                    map[string]string              // op:// reference -> variable
	origins                                    []string                       // the isolation switches' browser origins
	loopback                                   bool                           // serve any loopback port
}

// resolve checks every path and host once and sorts them for the enforcers. A path that does not
// exist on this machine is skipped, so one project file serves people with different setups. It
// also notes the XDG symlinks the session dir needs: a granted directory directly under one of the
// user's XDG roots appears in the session's, so atuin or zoxide find their data.
func resolve(l layout, p *Policy, g Grants) (*access, error) {
	a := &access{readFiles: []string{l.self}, whole: map[string]bool{}, paths: map[string][]map[string]string{},
		secrets: map[string]string{}}
	grant := func(paths []string, dirs, files *[]string, policyPaths bool) error {
		for _, raw := range paths {
			name := raw
			if policyPaths {
				var err error
				if name, err = spell(raw, l.home, l.project); err != nil {
					return err
				}
			}
			path := canonical(name)
			if err := unquotable(path); err != nil {
				return err
			}
			switch st, err := os.Stat(path); {
			case err != nil: // not on this machine; the approval said so
				continue
			case st.IsDir():
				*dirs = append(*dirs, path)
				for root, sub := range map[string]string{"/.local/share": "data", "/.cache": "cache", "/.local/state": "state"} {
					if filepath.Dir(path) == l.home+root {
						a.links = append(a.links, [2]string{path, filepath.Join(l.dir, sub, filepath.Base(path))})
					}
				}
			default:
				*files = append(*files, path)
			}
			for _, link := range linkNames(name) {
				if unquotable(link) == nil {
					a.symlinks = append(a.symlinks, link)
				}
			}
		}
		return nil
	}
	var sharedRead, sharedWrite, sharedHosts []string
	for _, s := range shares(p, l.home) {
		sharedRead, sharedWrite = append(sharedRead, s.read...), append(sharedWrite, s.write...)
		sharedHosts, a.origins = append(sharedHosts, s.hosts...), append(a.origins, s.origins...)
		a.sharedEnv = append(a.sharedEnv, s.env...)
		a.loopback = a.loopback || s.loopback
	}
	for _, step := range []struct {
		paths       []string
		dirs, files *[]string
		policy      bool
	}{
		{p.Filesystem.Read, &a.readDirs, &a.readFiles, true}, {p.Filesystem.Write, &a.writeDirs, &a.writeFiles, true},
		{g.Read, &a.readDirs, &a.readFiles, false}, {g.Write, &a.writeDirs, &a.writeFiles, false},
		{sharedRead, &a.readDirs, &a.readFiles, false}, {sharedWrite, &a.writeDirs, &a.writeFiles, false},
	} {
		if err := grant(step.paths, step.dirs, step.files, step.policy); err != nil {
			return nil, err
		}
	}
	for _, step := range []struct {
		raw []string
		out *[]string
	}{{p.Filesystem.List, &a.listed}, {p.Filesystem.Deny, &a.denied}} {
		for _, raw := range step.raw {
			path, err := expand(raw, l.home, l.project)
			if err != nil {
				return nil, err
			}
			*step.out = append(*step.out, path)
		}
	}
	for _, path := range g.Deny {
		path = canonical(path)
		if err := unquotable(path); err != nil {
			return nil, err
		}
		a.denied = append(a.denied, path)
	}

	// The sandbox cannot widen its own next session or plant code that runs outside it: the files
	// an approval covers, what devenv and the agents load at startup, and git's hooks stay read-only.
	pr := l.project
	a.guardFiles = []string{pr + "/devenv.nix", pr + "/devenv.yaml", pr + "/devenv.lock", pr + "/devenv.local.nix",
		pr + "/devenv.local.yaml", pr + "/.envrc", pr + "/secretspec.toml", pr + "/.mcp.json", pr + "/.git/config"}
	a.guardDirs = []string{pr + "/.claude", pr + "/.git/hooks", pr + "/.devenv"}
	for _, f := range l.inputs {
		if strings.HasPrefix(f, pr+"/") && unquotable(f) == nil && !slices.Contains(a.guardFiles, f) {
			a.guardFiles = append(a.guardFiles, f)
		}
	}
	for _, path := range g.Protect {
		path = canonical(path)
		if err := unquotable(path); err != nil {
			return nil, err
		}
		if st, err := os.Stat(path); err == nil && st.IsDir() {
			a.protectDirs = append(a.protectDirs, path)
		} else {
			a.protectFiles = append(a.protectFiles, path)
		}
	}
	for _, d := range l.sockets {
		if err := unquotable(d); err != nil {
			return nil, err
		}
	}

	// The allowlist: the policy's rules and the grants' hosts. A host opened whole needs no path rules.
	for _, rule := range p.Network.Allow {
		m := netRule.FindStringSubmatch(rule)
		method, host, path := m[1], m[2], m[3]
		if method == "" && path == "" {
			a.whole[host] = true
			continue
		}
		if method == "" {
			method = "*"
		}
		if path == "" {
			path = "/**"
		}
		a.paths[host] = append(a.paths[host], map[string]string{"method": method, "path": path})
	}
	for _, h := range g.Hosts {
		if !hostName.MatchString(h) {
			return nil, fmt.Errorf("sandbox: bad host %q", h)
		}
		a.whole[h] = true
	}
	for _, h := range sharedHosts {
		if !hostPattern.MatchString(h) {
			return nil, fmt.Errorf("sandbox: bad host %q", h)
		}
		a.whole[h] = true
	}
	a.origins, a.loopback = append(a.origins, g.Origins...), a.loopback || g.Loopback
	slices.Sort(a.origins)
	a.origins = slices.Compact(a.origins)
	for _, o := range a.origins {
		if !originURL.MatchString(o) {
			return nil, fmt.Errorf("sandbox: bad origin %q", o)
		}
	}
	for h := range a.whole {
		a.hosts = append(a.hosts, h)
	}
	for h := range a.paths {
		if !a.whole[h] {
			a.hosts = append(a.hosts, h)
		}
	}
	slices.Sort(a.hosts)

	for name, ref := range p.Secrets {
		a.secrets[ref] = name
	}
	a.env = slices.Concat(p.Env.Pass, []string{"HOME", "PATH", "TMPDIR", "BROWSER", "HTTP_PROXY", "HTTPS_PROXY", "http_proxy",
		"https_proxy", "ALL_PROXY", "NO_PROXY", "no_proxy", "NODE_USE_ENV_PROXY", "SSL_CERT_FILE", "CURL_CA_BUNDLE",
		"GIT_SSL_CAINFO", "REQUESTS_CA_BUNDLE", "NIX_SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS"}, g.Env, a.sharedEnv)
	return a, nil
}
