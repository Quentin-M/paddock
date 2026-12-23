package sandbox

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func tmp(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	return canonical(d)
}

func TestPolicyRejectsWhatModuleNixWouldNot(t *testing.T) {
	for name, raw := range map[string]string{
		"host with a quote":  `{"Network": {"Allow": ["evil\".com"]}}`,
		"method not allowed": `{"Network": {"Allow": ["TRACE example.com/x"]}}`,
		"http origin":        `{"Network": {"Browser": ["http://example.com"]}}`,
		"bad variable":       `{"Env": {"Pass": ["A-B"]}}`,
		"secret not op":      `{"Secrets": {"TOKEN": "vault://x"}}`,
		"not json":           `{`,
	} {
		if _, err := parsePolicy([]byte(raw)); err == nil {
			t.Errorf("%s: accepted %s", name, raw)
		}
	}
	p, err := parsePolicy([]byte(`{"Network": {"Allow": ["example.com", "GET api.github.com/repos/**"]}, "Secrets": {"T": "op://Dev/x/y"}}`))
	must(t, err)
	if len(p.Network.Allow) != 2 || p.Secrets["T"] != "op://Dev/x/y" {
		t.Errorf("parsed %+v", p)
	}
}

func TestExpand(t *testing.T) {
	for raw, want := range map[string]string{"~": "/h", "~/a": "/h/a", "./b": "/p/b", "/abs": "/abs"} {
		got, err := expand(raw, "/h", "/p")
		if err != nil || got != want {
			t.Errorf("expand(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, bad := range []string{"rel", "/a/../b", "~/a/", `/a"b`} {
		if _, err := expand(bad, "/h", "/p"); err == nil {
			t.Errorf("expand(%q) accepted", bad)
		}
	}
}

// A rule for ~/workspace must match files under ~/Workspace: Seatbelt compares exact names.
func TestCanonicalFixesCaseOnMacOS(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("case-insensitive APFS only")
	}
	d := tmp(t)
	must(t, os.Mkdir(filepath.Join(d, "Workspace"), 0o755))
	if got := canonical(filepath.Join(d, "workspace")); got != filepath.Join(d, "Workspace") {
		t.Errorf("canonical = %q", got)
	}
	if got := canonical(filepath.Join(d, "missing")); got != filepath.Join(d, "missing") {
		t.Errorf("missing path changed: %q", got)
	}
}

func profileOf(t *testing.T, l layout, p *Policy, g Grants) (map[string]any, [][2]string) {
	t.Helper()
	b, links, err := profile(l, p, g)
	must(t, err)
	var m map[string]any
	must(t, json.Unmarshal(b, &m))
	return m, links
}

func strs(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestProfileGrantsProtectsAndAllows(t *testing.T) {
	home, proj := tmp(t), tmp(t)
	for _, d := range []string{"/.config/agent", "/.local/share/atuin", "/state/claude/skills"} {
		must(t, os.MkdirAll(home+d, 0o755))
	}
	must(t, os.WriteFile(home+"/.gitconfig", nil, 0o644))
	must(t, os.WriteFile(home+"/state/claude/settings.json", nil, 0o644))
	p, err := parsePolicy([]byte(`{"Filesystem": {"Read": ["~/.gitconfig", "~/.not-here"], "Write": ["~/.local/share/atuin"], "Deny": ["./.env"]},
		"Network": {"Allow": ["example.com", "GET api.github.com/repos/**"]}, "Env": {"Pass": ["TERM"]}}`))
	must(t, err)
	l := layout{home: home, project: proj, self: "/bin/paddock", dir: home + "/session", runtime: "/private/tmp/sbx/run/x",
		zdot: home}
	g := Grants{Read: []string{home + "/.config/agent"}, Write: []string{home + "/state/claude"},
		Protect: []string{home + "/state/claude/settings.json", home + "/state/claude/skills"},
		Hosts:   []string{"api.anthropic.com"}, Env: []string{"HARNESS_STATE", "CLAUDE_CONFIG_DIR"}}
	m, links := profileOf(t, l, p, g)
	fs := m["filesystem"].(map[string]any)
	if r := strs(fs["read"]); !slices.Contains(r, home+"/.config/agent") || slices.Contains(r, home+"/.not-here") {
		t.Errorf("read = %v", r)
	}
	if f := strs(fs["read_file"]); !slices.Contains(f, home+"/.gitconfig") || !slices.Contains(f, "/bin/paddock") {
		t.Errorf("read_file = %v", f)
	}
	if w := strs(fs["allow"]); !slices.Contains(w, home+"/state/claude") || !slices.Contains(w, home+"/.local/share/atuin") {
		t.Errorf("allow = %v", w)
	}
	if want := [2]string{home + "/.local/share/atuin", home + "/session/data/atuin"}; !slices.Contains(links, want) {
		t.Errorf("links = %v", links)
	}
	rules := strings.Join(strs(m["unsafe_macos_seatbelt_rules"]), "\n")
	for _, want := range []string{
		`(deny file-write* (literal "` + home + `/state/claude/settings.json") (subpath "` + home + `/state/claude/skills"))`,
		`(literal "` + proj + `/devenv.nix")`,
		`(deny mach-lookup (global-name "com.apple.pasteboard.1"))`,
		`(deny file-read-data file-write* (subpath "` + proj + `/.env"))`,
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("rules lack %s:\n%s", want, rules)
		}
	}
	if strings.Contains(rules, "SecurityServer") {
		t.Error("keychain opened without isolation.keychain")
	}
	domains, _ := json.Marshal(m["network"].(map[string]any)["allow_domain"])
	for _, want := range []string{`"sbx.invalid"`, `"api.anthropic.com"`, `"example.com"`, `{"domain":"api.github.com","endpoints":[{"method":"GET","path":"/repos/**"}]}`} {
		if !strings.Contains(string(domains), want) {
			t.Errorf("allow_domain %s lacks %s", domains, want)
		}
	}
	vars := strs(m["environment"].(map[string]any)["allow_vars"])
	for _, want := range []string{"TERM", "HARNESS_STATE", "CLAUDE_CONFIG_DIR", "PATH"} {
		if !slices.Contains(vars, want) {
			t.Errorf("allow_vars %v lacks %s", vars, want)
		}
	}
}

// isolation.1password reaches the app's helper, which asks before it hands anything over, and op's
// own config; the rest of 1Password's data stays denied.
func TestProfileOnePassword(t *testing.T) {
	home := tmp(t)
	l := layout{home: home, project: tmp(t), self: "/bin/paddock", dir: home + "/session"}
	helper := `(allow mach-lookup (global-name "2BUA8C4S2C.com.1password.browser-helper"))`
	for _, on := range []bool{false, true} {
		p, err := parsePolicy([]byte(fmt.Sprintf(`{"Isolation": {"1password": %t}}`, on)))
		must(t, err)
		m, _ := profileOf(t, l, p, Grants{})
		fs := m["filesystem"].(map[string]any)
		rules := strings.Join(strs(m["unsafe_macos_seatbelt_rules"]), "\n")
		for what, got := range map[string]bool{
			"helper":     strings.Contains(rules, helper),
			"op config":  slices.Contains(strs(fs["allow"]), home+"/.config/op"),
			"op unguard": slices.Contains(strs(fs["bypass_protection"]), home+"/.config/op"),
		} {
			if got != on {
				t.Errorf("1password=%t: %s granted=%t", on, what, got)
			}
		}
		if st, err := os.Stat(home + "/.config/op"); on && (err != nil || st.Mode().Perm() != 0o700) {
			t.Errorf("op config dir not made 0700: %v %v", st, err)
		}
	}
}

// isolation.github is gh and git over https in one switch: gh's config, its token in the login
// Keychain, GitHub's hosts and the token variables.
func TestProfileGithub(t *testing.T) {
	home := tmp(t)
	must(t, os.MkdirAll(home+"/.config/gh", 0o755))
	l := layout{home: home, project: tmp(t), self: "/bin/paddock", dir: home + "/session"}
	for _, on := range []bool{false, true} {
		p, err := parsePolicy([]byte(fmt.Sprintf(`{"Isolation": {"Github": %t}}`, on)))
		must(t, err)
		m, _ := profileOf(t, l, p, Grants{})
		fs := m["filesystem"].(map[string]any)
		domains, _ := json.Marshal(m["network"].(map[string]any)["allow_domain"])
		for what, got := range map[string]bool{
			"gh config": slices.Contains(strs(fs["read"]), home+"/.config/gh"),
			"api host":  strings.Contains(string(domains), `"api.github.com"`),
			"token var": slices.Contains(strs(m["environment"].(map[string]any)["allow_vars"]), "GH_TOKEN"),
			"keychain":  strings.Contains(strings.Join(strs(m["unsafe_macos_seatbelt_rules"]), "\n"), "SecurityServer"),
		} {
			if got != on {
				t.Errorf("github=%t: %s granted=%t", on, what, got)
			}
		}
	}
}

func TestProfileRejectsABadHost(t *testing.T) {
	if _, _, err := profile(layout{home: "/h", project: "/p"}, &Policy{}, Grants{Hosts: []string{"evil.com\")"}}); err == nil {
		t.Error("bad host accepted")
	}
}

func TestCovers(t *testing.T) {
	home := tmp(t)
	p := Project{Dir: home + "/state/default"}
	pol, err := parsePolicy([]byte(`{"Filesystem": {"Write": ["~/workspace"]}}`))
	must(t, err)
	g := Grants{Read: []string{home + "/harness"}}
	for path, want := range map[string]bool{
		home + "/workspace": true, home + "/workspace/repo": true, home + "/workspaces": false,
		home + "/harness/skills": true, home + "/state/default": true, home + "/Downloads": false,
	} {
		if got := Covers(p, pol, g, home, path); got != want {
			t.Errorf("Covers(%s) = %v, want %v", path, got, want)
		}
	}
}

func TestWritesHonorsDenyProtectAndTheKernelsCase(t *testing.T) {
	home := tmp(t)
	must(t, os.MkdirAll(home+"/Workspace/repo/secrets", 0o755))
	must(t, os.MkdirAll(home+"/harness", 0o755))
	p := Project{Dir: home + "/state/default"}
	pol, err := parsePolicy([]byte(`{"Filesystem": {"Write": ["~/Workspace"], "Deny": ["~/Workspace/repo/secrets"]}}`))
	must(t, err)
	g := Grants{Read: []string{home + "/harness"}, Write: []string{home + "/Workspace/repo"}, Protect: []string{home + "/Workspace/repo/.git"}}
	want := map[string]bool{
		home + "/Workspace/repo": true, home + "/Workspace/repo/secrets": false, home + "/Workspace/repo/.git/hooks": false,
		home + "/harness": false, home + "/state/default/x": true, home + "/Downloads": false,
	}
	if runtime.GOOS == "darwin" {
		want[home+"/workspace/repo"] = true // APFS ignores case: the kernel names it ~/Workspace
	}
	for path, w := range want {
		if got := Writes(p, pol, g, home, path); got != w {
			t.Errorf("Writes(%s) = %v, want %v", path, got, w)
		}
	}
}

func TestLocateFindsTheNearestProject(t *testing.T) {
	d := tmp(t)
	must(t, os.MkdirAll(d+"/a/b/c", 0o755))
	must(t, os.WriteFile(d+"/a/devenv.nix", nil, 0o644))
	p, ok, err := Locate(d + "/a/b/c")
	must(t, err)
	if !ok || p.Dir != d+"/a" || p.Start != d+"/a/b/c" {
		t.Errorf("Locate = %+v, %v", p, ok)
	}
	if _, ok, _ := Locate(d); ok {
		t.Error("found a project above the fixture")
	}
}

func TestLocateStopsAtTheGitRoot(t *testing.T) {
	d := tmp(t)
	must(t, os.MkdirAll(d+"/repo/.git", 0o755))
	must(t, os.WriteFile(d+"/repo/devenv.nix", nil, 0o644))
	if p, ok, err := Locate(d + "/repo"); err != nil || !ok || p.Dir != d+"/repo" {
		t.Errorf("devenv.nix at the git root: %+v, %v, %v", p, ok, err)
	}

	// the parent's devenv.nix is above a nested repo, a .git dir or a .git file (submodule, worktree)
	must(t, os.WriteFile(d+"/devenv.nix", nil, 0o644))
	must(t, os.MkdirAll(d+"/dirrepo/.git", 0o755))
	must(t, os.MkdirAll(d+"/dirrepo/sub", 0o755))
	must(t, os.MkdirAll(d+"/filerepo/sub", 0o755))
	must(t, os.WriteFile(d+"/filerepo/.git", []byte("gitdir: ../x\n"), 0o644))
	for _, r := range []string{"/dirrepo", "/dirrepo/sub", "/filerepo", "/filerepo/sub"} {
		if p, ok, _ := Locate(d + r); ok {
			t.Errorf("Locate(%s) crossed the git root: %+v", r, p)
		}
	}
}

func TestDefaultCopiesTheLockOnce(t *testing.T) {
	d := tmp(t)
	t.Setenv("HOME", d)
	self := filepath.Join(d, "paddock")
	must(t, os.WriteFile(self, nil, 0o755))
	s, err := New(filepath.Join(d, "state"), self, "")
	must(t, err)
	p, err := s.Default([]byte("nix-1"), []byte("lock-1"), nil, d)
	must(t, err)
	if p.Dir != filepath.Join(d, "state", "default") || p.Start != d {
		t.Errorf("project = %+v", p)
	}
	_, err = s.Default([]byte("nix-2"), []byte("lock-2"), nil, d)
	must(t, err)
	nix, _ := os.ReadFile(filepath.Join(p.Dir, "devenv.nix"))
	lock, _ := os.ReadFile(filepath.Join(p.Dir, "devenv.lock"))
	if string(nix) != "nix-2" || string(lock) != "lock-1" {
		t.Errorf("devenv.nix %q, devenv.lock %q; want the new nix and the first lock", nix, lock)
	}
}

// A layer's devenv.local.nix sits beside the default devenv.nix, which devenv merges in; a
// launch without one removes the last.
func TestDefaultCarriesTheLayersLocalNix(t *testing.T) {
	d := tmp(t)
	t.Setenv("HOME", d)
	self := filepath.Join(d, "paddock")
	must(t, os.WriteFile(self, nil, 0o755))
	s, err := New(filepath.Join(d, "state"), self, "")
	must(t, err)
	p, err := s.Default([]byte("nix"), []byte("lock"), []byte("{ }: { }"), d)
	must(t, err)
	if local, _ := os.ReadFile(filepath.Join(p.Dir, "devenv.local.nix")); string(local) != "{ }: { }" {
		t.Errorf("devenv.local.nix = %q", local)
	}
	_, err = s.Default([]byte("nix"), []byte("lock"), nil, d)
	must(t, err)
	if exists(filepath.Join(p.Dir, "devenv.local.nix")) {
		t.Error("devenv.local.nix stayed after the layer dropped it")
	}
}

func TestInputLinesBecomeDevenvLocalYaml(t *testing.T) {
	d := tmp(t)
	path := filepath.Join(d, "devenv.local.yaml")
	must(t, writeInputs(d, []byte("# input nixpkgs: github:NixOS/nixpkgs/x\n  # input qpkgs: github:Quentin-M/nix\n# input other_1: git+https://example.com/r?ref=main\n{ }\n")))
	got, _ := os.ReadFile(path)
	want := inputsHeader + "inputs:\n  nixpkgs:\n    url: \"github:NixOS/nixpkgs/x\"\n  qpkgs:\n    url: \"github:Quentin-M/nix\"\n  other_1:\n    url: \"git+https://example.com/r?ref=main\"\n"
	if string(got) != want {
		t.Errorf("devenv.local.yaml = %q, want %q", got, want)
	}
	must(t, writeInputs(d, []byte("{ }\n")))
	if exists(path) {
		t.Error("paddock's devenv.local.yaml outlived its last input line")
	}
	for name, line := range map[string]string{
		"bad name": "# input 1x: github:a/b",
		"twice":    "# input a: github:a/b\n# input a: github:a/c",
		"quote":    `# input a: github:a/b"x`,
	} {
		if err := writeInputs(d, []byte(line+"\n")); err == nil {
			t.Errorf("%s: accepted %q", name, line)
		}
	}
	must(t, os.WriteFile(path, []byte("inputs: {}\n"), 0o644))
	if err := writeInputs(d, []byte("# input a: github:a/b\n")); err == nil {
		t.Error("overwrote a devenv.local.yaml paddock did not write")
	}
	must(t, writeInputs(d, []byte("{ }\n")))
	if !exists(path) {
		t.Error("removed a devenv.local.yaml paddock did not write")
	}
}

func TestApprovalHoldsOnlyOnIdenticalInputs(t *testing.T) {
	a := &approval{Context: "c", Inputs: []input{{Path: "/p/devenv.nix", Sum: "1"}}}
	for name, c := range map[string]struct {
		now  *approval
		want bool
	}{
		"same":            {&approval{Context: "c", Inputs: []input{{Path: "/p/devenv.nix", Sum: "1"}}}, true},
		"file changed":    {&approval{Context: "c", Inputs: []input{{Path: "/p/devenv.nix", Sum: "2"}}}, false},
		"tool updated":    {&approval{Context: "d", Inputs: []input{{Path: "/p/devenv.nix", Sum: "1"}}}, false},
		"new input":       {&approval{Context: "c", Inputs: []input{{Path: "/p/devenv.nix", Sum: "1"}, {Path: "/p/x.nix", Sum: "1"}}}, false},
		"input relocated": {&approval{Context: "c", Inputs: []input{{Path: "/q/devenv.nix", Sum: "1"}}}, false},
	} {
		if got := a.holds(c.now); got != c.want {
			t.Errorf("%s: holds = %v", name, got)
		}
	}
}

func TestTaskScriptOrdersDependenciesAndRejectsCycles(t *testing.T) {
	d := tmp(t)
	file := filepath.Join(d, "tasks.json")
	must(t, os.WriteFile(file, []byte(`[
		{"name": "devenv:enterShell", "after": ["app:b"]},
		{"name": "app:b", "after": ["app:a"], "command": "echo b"},
		{"name": "app:a", "command": "echo a", "env": {"X": "1"}},
		{"name": "devenv:processes:pg", "type": "process", "command": "postgres", "process": {"shutdown": {"signal": 2}}}
	]`), 0o644))
	script, up, err := taskScript(file)
	must(t, err)
	if a, b := strings.Index(script, "'echo a'"), strings.Index(script, "'echo b'"); a < 0 || b < a {
		t.Errorf("order wrong:\n%s", script)
	}
	if !strings.Contains(script, "X='1' ") || !strings.Contains(up, "_start 'pg' 2 'postgres'") {
		t.Errorf("script:\n%s\nup:\n%s", script, up)
	}
	must(t, os.WriteFile(file, []byte(`[{"name": "devenv:enterShell", "after": ["a"]}, {"name": "a", "after": ["devenv:enterShell"], "command": "x"}]`), 0o644))
	if _, _, err := taskScript(file); err == nil {
		t.Error("cycle accepted")
	}
}

// kill -1 outside a sandbox would end every process of the user: the reaper needs both the fence
// and the sandbox marker.
func TestSupervisorNeverReapsOnTheHost(t *testing.T) {
	if !strings.Contains(supervisor, `if [[ -n $_sbx_fenced && -n ${SBX_SANDBOXED:-} ]]; then`) {
		t.Error("reaper not gated on SBX_SANDBOXED")
	}
}

// isolation.ssh lets ssh read its config and known hosts, never the keys beside them.
func TestProfileSshReadsConfigNotKeys(t *testing.T) {
	home := tmp(t)
	must(t, os.MkdirAll(home+"/.ssh", 0o700))
	for _, f := range []string{"config", "known_hosts", "id_ed25519"} {
		must(t, os.WriteFile(home+"/.ssh/"+f, nil, 0o600))
	}
	l := layout{home: home, project: tmp(t), self: "/bin/paddock", dir: home + "/session"}
	for _, on := range []bool{false, true} {
		p := &Policy{}
		p.Isolation.Ssh = on
		m, _ := profileOf(t, l, p, Grants{})
		files := strs(m["filesystem"].(map[string]any)["read_file"])
		vars := strs(m["environment"].(map[string]any)["allow_vars"])
		if got := slices.Contains(files, home+"/.ssh/config") && slices.Contains(files, home+"/.ssh/known_hosts") &&
			slices.Contains(vars, "SSH_AUTH_SOCK"); got != on {
			t.Errorf("ssh=%v: read_file %v, allow_vars %v", on, files, vars)
		}
		if slices.Contains(files, home+"/.ssh/id_ed25519") || slices.Contains(strs(m["filesystem"].(map[string]any)["read"]), home+"/.ssh") {
			t.Errorf("ssh=%v opened the keys: %v", on, files)
		}
	}
}

// The tunnel speaks CONNECT with the proxy's credentials, then carries bytes both ways.
func TestTunnelConnectsThroughTheProxy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		var head strings.Builder
		for {
			line, err := r.ReadString('\n')
			if err != nil || line == "\r\n" {
				break
			}
			head.WriteString(line)
		}
		got <- head.String()
		io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\nSSH-2.0-test\r\n")
		echo, _ := r.ReadString('\n')
		io.WriteString(c, "echo:"+echo)
	}()
	var out strings.Builder
	must(t, Tunnel("http://nono:tok@"+ln.Addr().String(), "github.com", "22", strings.NewReader("ping\n"), &out))
	head := <-got
	for _, want := range []string{"CONNECT github.com:22 HTTP/1.1", "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("nono:tok"))} {
		if !strings.Contains(head, want) {
			t.Errorf("request %q lacks %q", head, want)
		}
	}
	if out.String() != "SSH-2.0-test\r\necho:ping\n" {
		t.Errorf("tunnel carried %q", out.String())
	}
}

func TestTunnelRefusesWhatTheProxyRefuses(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			io.WriteString(c, "HTTP/1.1 403 Forbidden\r\n\r\n")
			c.Close()
		}
	}()
	err = Tunnel("http://"+ln.Addr().String(), "example.com", "22", strings.NewReader(""), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("err = %v", err)
	}
	for _, bad := range [][3]string{{"socks5://x:1", "github.com", "22"}, {"http://x:1", "github.com\r\nX: y", "22"}, {"http://x:1", "github.com", "0"}} {
		if err := Tunnel(bad[0], bad[1], bad[2], strings.NewReader(""), io.Discard); err == nil {
			t.Errorf("Tunnel(%q) accepted", bad)
		}
	}
}

// claude.messaging: an agent reaches a peer by the name the peer published, through /tmp.
func TestProfileMessagingSocketsByTheirPublishedName(t *testing.T) {
	l := layout{home: "/h", project: "/p", self: "/bin/paddock", dir: "/h/s", sockets: []string{"/tmp/cc-socks"}}
	p := &Policy{}
	p.Claude.Messaging = true
	m, _ := profileOf(t, l, p, Grants{})
	rules := strings.Join(strs(m["unsafe_macos_seatbelt_rules"]), "\n")
	want := `(allow file-read-metadata (literal "/tmp/cc-socks") (literal "/tmp") (subpath "` + canonical("/tmp/cc-socks") + `"))`
	if !strings.Contains(rules, want) {
		t.Errorf("rules lack %s:\n%s", want, rules)
	}
	l.sockets = []string{`/tmp/cc"socks`}
	if _, _, err := profile(l, p, Grants{}); err == nil {
		t.Error("a quoted socket dir reached the profile")
	}
}

func TestBwrapArgsMountsInOrder(t *testing.T) {
	home, proj := tmp(t), tmp(t)
	for _, d := range []string{"/state/claude", "/.local/share/atuin"} {
		must(t, os.MkdirAll(home+d, 0o755))
	}
	for _, d := range []string{"/.git/hooks", "/.devenv/bootstrap", "/.devenv/state"} {
		must(t, os.MkdirAll(proj+d, 0o755))
	}
	must(t, os.Symlink("/nix/store/x-profile", proj+"/.devenv/profile"))
	for _, f := range []string{"/devenv.nix", "/secret"} {
		must(t, os.WriteFile(proj+f, nil, 0o644))
	}
	must(t, os.WriteFile(home+"/state/claude/settings.json", nil, 0o644))
	p, err := parsePolicy([]byte(`{"Filesystem": {"Write": ["~/.local/share/atuin"], "Deny": ["./secret"]}}`))
	must(t, err)
	l := layout{home: home, project: proj, self: "/bin/paddock", dir: home + "/session", runtime: "/tmp/sbx/run/x", zdot: home}
	a, err := resolve(l, p, Grants{Write: []string{home + "/state/claude"}, Protect: []string{home + "/state/claude/settings.json",
		home + "/state/claude/settings.local.json"}})
	must(t, err)
	j := jail{void: "/j/void", voidFile: "/j/void-file", net: "/j/net"}
	argv, after := bwrapArgs("bwrap", l, p, a, j)
	at := func(seq ...string) int {
		for i := 0; i+len(seq) <= len(argv); i++ {
			if slices.Equal(argv[i:i+len(seq)], seq) {
				return i
			}
		}
		return -1
	}
	for _, seq := range [][]string{{"--unshare-net"}, {"--unshare-ipc"}, {"--die-with-parent"},
		{"--ro-bind-try", "/j/void", "/nix/var/nix/daemon-socket"}, {"--ro-bind", "/j/void-file", proj + "/secret"},
		{"--ro-bind", "/j/net", "/j/net"}} {
		if at(seq...) < 0 {
			t.Errorf("argv lacks %v:\n%v", seq, argv)
		}
	}
	for _, pair := range [][2][]string{
		{{"--bind", home + "/state/claude", home + "/state/claude"}, {"--ro-bind", home + "/state/claude/settings.json", home + "/state/claude/settings.json"}},
		{{"--bind", proj, proj}, {"--ro-bind", proj + "/devenv.nix", proj + "/devenv.nix"}},
		{{"--bind", proj, proj}, {"--ro-bind", proj + "/.git/hooks", proj + "/.git/hooks"}},
		{{"--bind", proj, proj}, {"--ro-bind", proj + "/.devenv/bootstrap", proj + "/.devenv/bootstrap"}},
	} {
		if w, r := at(pair[0]...), at(pair[1]...); w < 0 || r < w {
			t.Errorf("%v must follow %v (at %d, %d)", pair[1], pair[0], r, w)
		}
	}
	if tail := argv[len(argv)-5:]; !slices.Equal(tail, []string{"--remount-ro", "/", "--chdir", proj, "--"}) {
		t.Errorf("argv ends %v", tail)
	}
	if after.links[proj+"/.devenv/profile"] != "/nix/store/x-profile" || at("--ro-bind", proj+"/.devenv/profile", proj+"/.devenv/profile") >= 0 {
		t.Errorf("the profile link is a mount or untracked: %v", after.links)
	}
	for _, m := range []string{proj + "/devenv.local.nix", home + "/state/claude/settings.local.json"} {
		if !slices.Contains(after.missing, m) {
			t.Errorf("missing %v lacks %s", after.missing, m)
		}
	}
	p.Isolation.Ipc, p.Isolation.Nix.Daemon = true, true
	if argv, _ := bwrapArgs("bwrap", l, p, a, j); slices.Contains(argv, "--unshare-ipc") || slices.Contains(argv, "/nix/var/nix/daemon-socket") {
		t.Errorf("isolation.ipc and nix.daemon still closed: %v", argv)
	}
}

// What a Linux session made where it may not write is gone after it: moved aside, or put back.
func TestAfterwardUndoesTheSession(t *testing.T) {
	d := tmp(t)
	must(t, os.Mkdir(d+"/.devenv", 0o755))
	must(t, os.Symlink("/nix/store/good", d+"/.devenv/profile"))
	af := &afterward{missing: []string{d + "/devenv.local.nix"}, watch: []string{d + "/.devenv"},
		links: map[string]string{d + "/.devenv/profile": "/nix/store/good"}}
	af.snapshot()
	must(t, os.WriteFile(d+"/devenv.local.nix", []byte("{ }"), 0o644))
	must(t, os.WriteFile(d+"/.devenv/planted", nil, 0o644))
	must(t, os.Symlink(d+"/.devenv/state", d+"/.devenv/run"))
	must(t, os.Remove(d+"/.devenv/profile"))
	must(t, os.Symlink("/evil", d+"/.devenv/profile"))
	notes := af.restore("s1")
	if exists(d+"/devenv.local.nix") || exists(d+"/.devenv/planted") || !exists(d+"/devenv.local.nix.sbx-quarantine-s1") {
		t.Errorf("planted files stayed: %v", notes)
	}
	if target, _ := os.Readlink(d + "/.devenv/profile"); target != "/nix/store/good" {
		t.Errorf("profile points at %s", target)
	}
	if _, err := os.Lstat(d + "/.devenv/run"); err != nil {
		t.Error("devenv's own run link was moved")
	}
	if len(notes) != 3 {
		t.Errorf("notes = %v", notes)
	}
}

func TestGateOpensOnlyWholeHosts(t *testing.T) {
	g := newGate(&access{whole: map[string]bool{"example.com": true}, paths: map[string][]map[string]string{"api.github.com": nil}})
	for host, want := range map[string]string{"example.com": "", "EXAMPLE.com.": "", "api.github.com": "by path", "evil.com": "not in the allowlist"} {
		err := g.check(host)
		if (want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("check(%s) = %v, want %q", host, err, want)
		}
	}
	for addr, ok := range map[string]bool{"127.0.0.1:80": false, "[::1]:443": false, "169.254.169.254:80": false, "0.0.0.0:22": false,
		"10.1.2.3:443": true, "93.184.215.14:443": true} {
		if err := publicOnly("tcp", addr, nil); (err == nil) != ok {
			t.Errorf("publicOnly(%s) = %v", addr, err)
		}
	}
	srv := httptest.NewServer(g)
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	must(t, err)
	defer conn.Close()
	io.WriteString(conn, "CONNECT evil.com:443 HTTP/1.1\r\nHost: evil.com:443\r\n\r\n")
	status, _ := bufio.NewReader(conn).ReadString('\n')
	if !strings.Contains(status, "403") {
		t.Errorf("CONNECT evil.com answered %q", status)
	}
}

func TestBridgeJoinsAListenerToItsTarget(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	d, err := os.MkdirTemp("/tmp", "br")
	must(t, err)
	defer os.RemoveAll(d)
	go Bridge([]string{"unix:" + d + "/in.sock=tcp:" + echo.Addr().String()}, d+"/ready")
	for i := 0; i < 200 && !exists(d+"/ready"); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	c, err := net.Dial("unix", d+"/in.sock")
	must(t, err)
	io.WriteString(c, "ping\n")
	line, _ := bufio.NewReader(c).ReadString('\n')
	c.Close()
	if line != "ping\n" {
		t.Errorf("bridge carried %q", line)
	}
	if Bridge([]string{"udp:1=tcp:2"}, d+"/x") == nil {
		t.Error("a udp pair was accepted")
	}
}

func TestBwrapEnvLetsInOnlyWhatIsAllowed(t *testing.T) {
	env := bwrapEnv([]string{"TERM=xterm", "AWS_SECRET_ACCESS_KEY=no", "HTTPS_PROXY=http://host-proxy:1"},
		&access{env: []string{"TERM", "HTTPS_PROXY"}}, map[string]string{"DB_URL": "postgres://x"})
	for _, want := range []string{"TERM=xterm", "DB_URL=postgres://x", "HTTPS_PROXY=http://127.0.0.1:3128", "NO_PROXY=localhost,127.0.0.1"} {
		if !slices.Contains(env, want) {
			t.Errorf("env %v lacks %s", env, want)
		}
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "AWS_") || strings.Contains(kv, "host-proxy") {
			t.Errorf("env let in %s", kv)
		}
	}
}

// The filter, run by hand over the inputs that matter: ioctl TIOCSTI and TIOCLINUX get EPERM, any
// other ioctl or syscall passes, another ABI dies.
func TestTerminalFilter(t *testing.T) {
	if _, err := terminalFilter("mips"); err == nil {
		t.Error("an unknown architecture got a filter")
	}
	for goarch, a := range seccompArch {
		prog, err := terminalFilter(goarch)
		must(t, err)
		run := func(arch, nr, arg1 uint32) uint32 {
			var acc uint32
			for pc := 0; pc < len(prog)/8; {
				i := prog[8*pc : 8*pc+8]
				code, jt, jf, k := binary.LittleEndian.Uint16(i), i[2], i[3], binary.LittleEndian.Uint32(i[4:])
				switch code {
				case bpfLoad:
					acc = map[uint32]uint32{dataArch: arch, dataNr: nr, dataArg1: arg1}[k]
					pc++
				case bpfJeq, bpfJge:
					if code == bpfJeq && acc == k || code == bpfJge && acc >= k {
						pc += 1 + int(jt)
					} else {
						pc += 1 + int(jf)
					}
				case bpfRet:
					return k
				default:
					t.Fatalf("%s: unknown instruction %#x", goarch, code)
				}
			}
			t.Fatalf("%s: ran off the end", goarch)
			return 0
		}
		for _, c := range []struct {
			arch, nr, arg1, want uint32
		}{
			{a[0], a[1], ioctlSTI, retEPERM}, {a[0], a[1], ioctlLinux, retEPERM}, {a[0], a[1], 0x5401, retAllow},
			{a[0], a[1] + 1, ioctlSTI, retAllow}, {a[0], x32Bit | a[1], ioctlSTI, retKill}, {0x40000003, a[1], ioctlSTI, retKill},
		} {
			if got := run(c.arch, c.nr, c.arg1); got != c.want {
				t.Errorf("%s: arch %#x nr %#x arg %#x: %#x, want %#x", goarch, c.arch, c.nr, c.arg1, got, c.want)
			}
		}
	}
}

// omp reports its argv[0] as the command that restarts it after a crash, so a project's shell on
// the host starts it under the launcher's name. A sandboxed shell must not: that command runs on
// the host.
func TestShellStartsOmpUnderTheLauncher(t *testing.T) {
	d := tmp(t)
	for _, p := range []string{"/bin", "/s/zdot", "/z"} {
		must(t, os.MkdirAll(d+p, 0o755))
	}
	must(t, os.Symlink("/bin/sh", d+"/bin/omp"))
	t.Setenv("ZDOTDIR", d+"/z")
	s := &Sandbox{home: d, root: d, self: "/bin/echo"}
	if _, err := s.zsh(d+"/s", false); err != nil {
		t.Fatal(err)
	}
	shell := func(sandboxed string) string {
		cmd := exec.Command("zsh", "-i", "-c", `omp -c 'echo "$0"'`)
		cmd.Env = []string{"HOME=" + d, "ZDOTDIR=" + d + "/s/zdot", "SBX_PATH=" + d + "/bin:/usr/bin:/bin", "SBX_SANDBOXED=" + sandboxed}
		out, err := cmd.Output()
		must(t, err)
		return strings.TrimSpace(string(out))
	}
	if got := shell(""); got != s.OmpLauncher() {
		t.Errorf("omp on the host starts as %q, want %q", got, s.OmpLauncher())
	}
	if got := shell("1"); got != "omp" {
		t.Errorf("omp in a sandbox starts as %q, want omp", got)
	}
	must(t, s.writeOmpLauncher(d+"/s"))
	out, err := exec.Command(s.OmpLauncher(), "--restore", "a b").Output()
	must(t, err)
	if got := string(out); got != "herdr omp --restore a b\n" {
		t.Errorf("launcher ran paddock with %q", got)
	}
}
