// Package e2e runs the launcher binary against fixture layers in temp dirs.
package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Quentin-M/paddock/judge/judgetest"
)

// realModels is the repo's own catalog, which a fixture copies when a test reads real model ids.
var realModels string

var (
	harnessBin string
	code       string // the real harness checkout
)

var models = map[string]any{
	"provider": "gw", "api": "openai", "disable_strict_tools": true,
	"models": map[string]any{"big": map[string]any{"api": "anthropic", "context": 1000000, "subscription": "anthropic"},
		"rev": map[string]any{"context": 500000, "subscription": "openai-codex", "retry_fallback": "big"}, "small": map[string]any{"fallback": "rev"}},
	"roles":     map[string]any{"default": "big", "review": "rev", "fast": "small", "vision": "rev", "tiny": "small"},
	"overrides": map[string]any{"omp": map[string]any{"smol": "small"}},
}

func TestMain(m *testing.M) {
	wd, _ := os.Getwd()
	code = filepath.Clean(filepath.Join(wd, "..", ".."))
	dir, err := os.MkdirTemp("", "harness-e2e-bin")
	if err != nil {
		panic(err)
	}
	harnessBin = filepath.Join(dir, "paddock")
	build := exec.Command("go", "build", "-o", harnessBin, "..")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "build harness:", err)
		os.Exit(1)
	}
	rc := m.Run()
	os.RemoveAll(dir)
	os.Exit(rc)
}

// ── fixture ──────────────────────────────────────────────────────────────────

type fixture struct {
	t                               *testing.T
	env                             map[string]string
	tmp, state, root, home, managed string
	sandbox                         bool // launch with --sandbox
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, text string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must(t, os.WriteFile(path, []byte(text), 0o644))
}

func dumpYAML(t *testing.T, v any) string {
	t.Helper()
	b, err := yaml.Marshal(v)
	must(t, err)
	return string(b)
}

func md(t *testing.T, path, text string, fm map[string]any) {
	t.Helper()
	head := ""
	if len(fm) > 0 {
		head = "---\n" + dumpYAML(t, fm) + "---\n"
	}
	write(t, path, head+text)
}

type kv = map[string]any

func newFixture(t *testing.T) *fixture {
	tmp := realpath(t, t.TempDir()) // like pytest's tmp_path; harness resolves HARNESS_STATE and HARNESS_ROOT
	root := filepath.Join(tmp, "harness")
	home := filepath.Join(tmp, "home")
	h, extra := root, filepath.Join(home, ".paddock")
	md(t, h+"/AGENTS.md", "# BASE\n", nil)
	md(t, h+"/rules/a.md", "RULE-A\n", kv{"paths": []string{"**/*.go"}})
	md(t, h+"/rules/communication.md", "STYLE-BODY\n", kv{"name": "i-have-adhd"})
	write(t, h+"/config/omp.yml", read(t, filepath.Join(code, "config", "omp.yml")))
	write(t, h+"/config/devenv.nix", "{ ... }: { }\n")
	write(t, h+"/config/devenv.lock", "{}\n")
	md(t, h+"/skills/trace/SKILL.md", "harness trace\n", kv{"name": "trace"})
	md(t, h+"/skills/only-base/SKILL.md", "x\n", kv{"name": "only-base"})
	md(t, h+"/skills/tdd/SKILL.md", "pstack tdd\n", kv{"name": "tdd"})
	write(t, h+"/skills/pstack-sheet.yaml", "\"judgment and prose\": default\n\"interrogate reviewers\": [default, review]\n")
	md(t, extra+"/AGENTS.md", "# EXTRA\n", nil)
	md(t, extra+"/skills/trace/SKILL.md", "extra trace\n", kv{"name": "trace"})
	md(t, extra+"/rules/z.md", "RULE-EXTRA\n", nil)
	write(t, h+"/config/models.yaml", dumpYAML(t, models))
	managed := filepath.Join(tmp, "managed")
	write(t, managed+"/00-env.json", `{"env": {"ANTHROPIC_BASE_URL": "https://gw.example"}}`)
	write(t, managed+"/05-auth.json", `{"apiKeyHelper": "gw-key"}`)

	bins, shims := filepath.Join(tmp, "bin"), filepath.Join(tmp, "shims")
	for _, d := range []string{bins, shims, home} {
		must(t, os.MkdirAll(d, 0o755))
	}
	// A shim dir ahead of the real binaries: each name links to a paddock.sh, which FindBin skips.
	write(t, filepath.Join(tmp, "src", "paddock.sh"), "#!/bin/sh\nexit 9\n")
	for _, name := range []string{"omp", "claude"} {
		write(t, filepath.Join(bins, name), "#!/bin/sh\necho real\n")
		must(t, os.Symlink(filepath.Join(tmp, "src", "paddock.sh"), filepath.Join(shims, name)))
	}
	must(t, os.Chmod(filepath.Join(tmp, "src", "paddock.sh"), 0o755))
	for _, d := range []string{bins, shims} {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if e.Type().IsRegular() {
				must(t, os.Chmod(filepath.Join(d, e.Name()), 0o755))
			}
		}
	}
	env := map[string]string{
		"PATH": shims + ":" + bins + ":/usr/bin:/bin", "HOME": home, "HARNESS_ROOT": root,
		"HARNESS_STATE":            filepath.Join(tmp, "state"),
		"HARNESS_MANAGED_SETTINGS": managed, "HARNESS_DRY_RUN": "1",
	}
	return &fixture{t: t, env: env, tmp: tmp, state: filepath.Join(tmp, "state"), root: root, home: home, managed: managed}
}

func (f *fixture) p(rel string) string { return filepath.Join(f.state, rel) }

// claude and omp are paths in the agents' native homes.
func (f *fixture) claude(rel string) string { return filepath.Join(f.home, ".claude", rel) }
func (f *fixture) omp(rel string) string    { return filepath.Join(f.home, ".omp", "agent", rel) }

func (f *fixture) run(args ...string) string { return f.runEnv(nil, args...) }

func (f *fixture) runEnv(extra map[string]string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command(harnessBin, args...)
	cmd.Dir = f.tmp
	merged := map[string]string{}
	for k, v := range f.env {
		merged[k] = v
	}
	for k, v := range extra {
		merged[k] = v
	}
	for k, v := range merged {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		f.t.Fatalf("harness %v: %v\n%s", args, err, stderr.String())
	}
	return string(out)
}

type launchOut struct {
	Argv    []string           `json:"argv"`
	Env     map[string]*string `json:"env"`
	Sandbox *string            `json:"sandbox"`
	MCP     string             // claude's --mcp-config, taken out of Argv
}

// launch is a dry run on the host unless the fixture asks for --sandbox.
func (f *fixture) launch(args ...string) launchOut { return f.launchEnv(nil, args...) }

func (f *fixture) launchEnv(extra map[string]string, args ...string) launchOut {
	f.t.Helper()
	var out launchOut
	if f.sandbox {
		args = append([]string{"--sandbox"}, args...)
	}
	s := f.runEnv(extra, args...)
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		f.t.Fatalf("bad dry-run json %q: %v", s, err)
	}
	if i := slices.Index(out.Argv, "--mcp-config"); i > 0 && i+1 < len(out.Argv) {
		out.MCP = out.Argv[i+1]
		out.Argv = slices.Delete(out.Argv, i, i+2)
	}
	return out
}

func envVal(o launchOut, k string) string {
	if v := o.Env[k]; v != nil {
		return *v
	}
	return "<nil>"
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	return string(b)
}

func readYAML(t *testing.T, path string) map[string]any {
	t.Helper()
	var m map[string]any
	must(t, yaml.Unmarshal([]byte(read(t, path)), &m))
	return m
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	var m map[string]any
	must(t, json.Unmarshal([]byte(read(t, path)), &m))
	return m
}

// hasBig asserts an omp provider lists the gateway's 1M-context anthropic model.
func hasBig(t *testing.T, provider map[string]any) {
	t.Helper()
	models, _ := provider["models"].([]any)
	for _, m := range models {
		if reflect.DeepEqual(m, map[string]any{"id": "big", "api": "anthropic-messages", "contextWindow": 1000000}) {
			return
		}
	}
	t.Errorf("big model missing from %v", provider["models"])
}

// get walks nested maps and slices: get(m, "a", "b", 0, "c").
func get(v any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, ok := v.(map[string]any)
			if !ok {
				return nil
			}
			v = m[k]
		case int:
			switch s := v.(type) {
			case []any:
				if k >= len(s) {
					return nil
				}
				v = s[k]
			case []map[string]any: // toml arrays of tables
				if k >= len(s) {
					return nil
				}
				v = s[k]
			default:
				return nil
			}
		}
	}
	return v
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	must(t, err)
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func eq(t *testing.T, got, want any, what string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: got %#v, want %#v", what, got, want)
	}
}

func contains(t *testing.T, text, sub, what string) {
	t.Helper()
	if !strings.Contains(text, sub) {
		t.Errorf("%s: %q not in %q", what, sub, text)
	}
}

func inOrder(t *testing.T, text string, parts ...string) {
	t.Helper()
	last := -1
	for _, p := range parts {
		i := strings.Index(text, p)
		if i < 0 || i < last {
			t.Errorf("order: %q at %d after %d in %q", p, i, last, text)
		}
		last = i
	}
}

func realpath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	must(t, err)
	return r
}

func git(t *testing.T, cwd string, args ...string) {
	t.Helper()
	full := append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-C", cwd}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// ── tests ────────────────────────────────────────────────────────────────────

func TestSyncGeneratesEveryHarness(t *testing.T) {
	f := newFixture(t)
	f.run("sync")
	for _, path := range []string{f.omp("config.yml"), f.omp("models.yml"), f.omp("AGENTS.md"), f.omp("APPEND_SYSTEM.md"),
		f.claude("CLAUDE.md"), f.claude("settings.json"), f.claude("output-styles/i-have-adhd.md")} {
		if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
			t.Errorf("missing %s", path)
		}
	}
	for _, path := range []string{f.omp("agents"), f.claude("agents")} {
		if exists(path) {
			t.Errorf("%s generated", path)
		}
	}
	for _, dir := range []string{f.omp("skills"), f.claude("skills")} {
		eq(t, names(t, dir), []string{"only-base", "tdd", "trace"}, dir+" skills")
	}
}

// Herdr restores every pane at once after a reboot: each launcher syncs the same state dir together.
func TestConcurrentSyncs(t *testing.T) {
	f := newFixture(t)
	f.run("sync")
	errs := make(chan error, 24)
	for range cap(errs) {
		go func() {
			cmd := exec.Command(harnessBin, "sync")
			cmd.Dir = f.tmp
			for k, v := range f.env {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				errs <- fmt.Errorf("%v: %s", err, out)
				return
			}
			errs <- nil
		}()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	readJSON(t, f.claude("settings.json"))
	readYAML(t, f.omp("config.yml"))
	for _, dir := range []string{f.omp("skills"), f.claude("skills")} {
		eq(t, names(t, dir), []string{"only-base", "tdd", "trace"}, dir+" skills")
	}
}

func TestInstructionOrderAndPstackSheet(t *testing.T) {
	f := newFixture(t)
	f.run("sync")
	text := read(t, f.omp("AGENTS.md"))
	inOrder(t, text, "# BASE", "# EXTRA", "RULE-A", "RULE-EXTRA", "## pstack models")
	if strings.Contains(text, "paths:") {
		t.Error("rule frontmatter leaked")
	}
	contains(t, text, "judgment and prose: gw/big", "sheet")
	contains(t, text, "interrogate reviewers: gw/big, gw/rev", "sheet")
	eq(t, strings.TrimSpace(read(t, f.omp("APPEND_SYSTEM.md"))), "STYLE-BODY", "APPEND_SYSTEM")
}

func TestLaterLayerWins(t *testing.T) {
	f := newFixture(t)
	f.run("sync")
	if !strings.HasSuffix(read(t, f.claude("skills/trace/SKILL.md")), "extra trace\n") {
		t.Error("extra trace skill should win")
	}
}

func TestOmpRoles(t *testing.T) {
	f := newFixture(t)
	f.run("sync")
	cfg := readYAML(t, f.omp("config.yml"))
	roles := cfg["modelRoles"].(map[string]any)
	eq(t, roles["review"], "gw/rev", "review")
	eq(t, roles["slow"], "gw/big", "slow falls back to default")
	eq(t, roles["default"], "gw/big", "default")
	eq(t, roles["smol"], "gw/small", "smol")
	eq(t, roles["fast"], "gw/small", "fast")
	eq(t, cfg["personality"], "pragmatic", "config/omp.yml merged")
	eq(t, get(cfg, "retry", "fallbackChains"), map[string]any{"gw/rev": []any{"gw/big"}}, "only retry_fallback makes a runtime chain; small's fallback does not")
}

func TestGatewayConfigs(t *testing.T) {
	f := newFixture(t)
	f.run("sync")
	p := get(readYAML(t, f.omp("models.yml")), "providers", "gw").(map[string]any)
	eq(t, p["apiKey"], "!/usr/bin/env -u LITELLM_URL ANTHROPIC_BASE_URL='https://gw.example' gw-key", "apiKey")
	eq(t, p["api"], "openai-responses", "api")
	eq(t, p["disableStrictTools"], true, "disableStrictTools")
	eq(t, p["baseUrl"], "https://gw.example/v1", "baseUrl")
	hasBig(t, p)
	cl := readJSON(t, f.claude("settings.json"))
	eq(t, cl["model"], "big[1m]", "claude model")
	eq(t, cl["apiKeyHelper"], "gw-key", "apiKeyHelper")
	eq(t, cl["outputStyle"], "i-have-adhd", "outputStyle")
	contains(t, fmt.Sprint(get(cl, "permissions", "allow")), "Bash(git push --force-with-lease *)", "allow")
	eq(t, get(cl, "hooks", "SessionStart", 0, "hooks", 0, "command"), "'"+f.p("bin/paddock")+"' herdr start", "herdr start hook")
	eq(t, get(cl, "hooks", "SessionEnd", 0, "hooks", 0, "command"), "'"+f.p("bin/paddock")+"' herdr end", "herdr end hook")
	out := f.launch("--claude")
	eq(t, envVal(out, "ANTHROPIC_BASE_URL"), "https://gw.example", "ANTHROPIC_BASE_URL")
	eq(t, out.Argv[1:], []string{"--permission-mode", "auto"}, "argv on the host: auto mode")
}

// Without a gateway each harness runs on its own subscription login. Gateway leftovers go, and a
// role whose model no login serves takes the catalog fallback, else the default role.
func TestSubscriptionWithoutGateway(t *testing.T) {
	f := newFixture(t)
	f.run("sync") // a gateway launch first, so its leftovers must go
	must(t, os.RemoveAll(f.managed))
	must(t, os.MkdirAll(f.managed, 0o755))
	f.run("sync")

	eq(t, fmt.Sprint(get(readYAML(t, f.omp("models.yml")), "providers")), "map[]", "omp providers")
	roles := get(readYAML(t, f.omp("config.yml")), "modelRoles").(map[string]any)
	eq(t, roles["default"], "anthropic/big", "omp default")
	eq(t, roles["review"], "openai-codex/rev", "omp review")
	eq(t, roles["fast"], "openai-codex/rev", "omp fast: small falls back to rev")
	eq(t, roles["smol"], "openai-codex/rev", "omp smol: small falls back to rev")

	cl := readJSON(t, f.claude("settings.json"))
	if _, ok := cl["apiKeyHelper"]; ok {
		t.Errorf("apiKeyHelper left from the gateway launch: %v", cl["apiKeyHelper"])
	}
	eq(t, cl["model"], "big[1m]", "claude model")
	eq(t, get(cl, "env", "CLAUDE_CODE_SUBAGENT_MODEL"), "big", "claude subagents: no claude login serves rev")

	shell := map[string]string{"ANTHROPIC_BASE_URL": "https://old.example", "LITELLM_URL": "https://old-mint.example"}
	for _, h := range []string{"--claude", "--omp"} {
		out := f.launchEnv(shell, h)
		for _, k := range []string{"ANTHROPIC_BASE_URL", "LITELLM_URL"} {
			eq(t, envVal(out, k), "<nil>", h+" "+k)
		}
	}
	eq(t, f.launch("--claude", "--model", "review").Argv[1:3], []string{"--model", "big"}, "claude review falls back")
	eq(t, f.launch("--omp", "--model", "review").Argv[1:3], []string{"--model", "openai-codex/rev"}, "omp review")
	contains(t, f.run("doctor"), "none: subscription logins", "doctor names the auth mode")
}

// A personal laptop may name a keyless gateway in models.yaml, with no managed settings: every
// agent uses that gateway without a key.
func TestPersonalGatewayWithoutKeyHelper(t *testing.T) {
	f := newFixture(t)
	must(t, os.RemoveAll(f.managed))
	must(t, os.MkdirAll(f.managed, 0o755))
	withGateway(t, f, kv{"url": "https://home.example/"})
	f.run("sync")
	p := get(readYAML(t, f.omp("models.yml")), "providers", "gw").(map[string]any)
	eq(t, p["apiKey"], "not-required", "omp apiKey")
	eq(t, p["baseUrl"], "https://home.example/v1", "omp baseUrl")
	eq(t, get(readYAML(t, f.omp("config.yml")), "modelRoles", "fast"), "gw/small", "gateway serves every model")
	if _, ok := readJSON(t, f.claude("settings.json"))["apiKeyHelper"]; ok {
		t.Error("apiKeyHelper set without a helper")
	}
	eq(t, envVal(f.launch("--claude"), "ANTHROPIC_BASE_URL"), "https://home.example", "claude gateway")
	doc := f.run("doctor")
	contains(t, doc, "https://home.example ("+f.root+"/config/models.yaml)", "doctor gateway")
	contains(t, doc, "key cmd        none", "doctor key")
}

// withGateway gives the fixture's models.yaml a gateway block.
func withGateway(t *testing.T, f *fixture, g kv) {
	t.Helper()
	m := kv{}
	for k, v := range models {
		m[k] = v
	}
	m["gateway"] = g
	write(t, f.root+"/config/models.yaml", dumpYAML(t, m))
}

func TestDefaultHarnessIsOmp(t *testing.T) {
	f := newFixture(t)
	eq(t, f.launch("hello").Argv, []string{filepath.Join(f.tmp, "bin/omp"), "hello"}, "default argv")
}

func TestClaudeLaunch(t *testing.T) {
	f := newFixture(t)
	out := f.launch("--claude", "hello")
	eq(t, out.Argv, []string{filepath.Join(f.tmp, "bin/claude"), "--permission-mode", "auto", "hello"}, "argv")
	eq(t, out.Sandbox, (*string)(nil), "no sandbox")
	var mcp map[string]any
	must(t, json.Unmarshal([]byte(out.MCP), &mcp))
	eq(t, get(mcp, "mcpServers", "memory", "command"), f.p("bin/paddock"), "claude memory server")
	eq(t, get(mcp, "mcpServers", "memory", "alwaysLoad"), true, "memory tools load up front")
	eq(t, get(mcp, "mcpServers", "memory", "env", "HARNESS_STATE"), f.state, "memory server's state dir")
	// the user's own permission flag wins over the launcher's
	eq(t, f.launch("--claude", "--permission-mode", "plan").Argv[1:], []string{"--permission-mode", "plan"}, "user mode")
}

func TestOmpEnvAndModelFlag(t *testing.T) {
	f := newFixture(t)
	out := f.launchEnv(map[string]string{"HERDR_ENV": "1"}, "--omp", "--model", "review", "hello")
	eq(t, out.Argv, []string{filepath.Join(f.tmp, "bin/omp"), "--model", "gw/rev", "hello"}, "argv")
	eq(t, envVal(out, "PI_FORCE_IMAGE_PROTOCOL"), "kitty", "image protocol")
}

// The key helper picks its gateway from ANTHROPIC_BASE_URL and LITELLM_URL. Claude Code passes
// managed env to it; omp doesn't, so a key from the wrong gateway would 401. The shell's
// own pair never wins: the gateway is models.yaml's or managed settings'.
func TestKeyHelperGetsTheGatewayEnv(t *testing.T) {
	f := newFixture(t)
	write(t, f.managed+"/90-canary.json", `{"env": {"ANTHROPIC_BASE_URL": "https://gw2.example", "LITELLM_URL": "https://mint.example"}}`)
	out := f.launch("--omp")
	eq(t, envVal(out, "ANTHROPIC_BASE_URL"), "https://gw2.example", "ANTHROPIC_BASE_URL")
	eq(t, envVal(out, "LITELLM_URL"), "https://mint.example", "LITELLM_URL")
	out = f.launchEnv(map[string]string{"ANTHROPIC_BASE_URL": "https://mine.example", "LITELLM_URL": "https://mine-mint.example"}, "--omp")
	eq(t, envVal(out, "ANTHROPIC_BASE_URL"), "https://gw2.example", "managed base beats the shell's")
	eq(t, envVal(out, "LITELLM_URL"), "https://mint.example", "managed mint beats the shell's")
	eq(t, envVal(out, "HARNESS_KEY_ENV"), "<nil>", "no tag")
}

func TestBinaryResolutionSkipsHarnessShims(t *testing.T) {
	f := newFixture(t)
	for _, h := range []string{"omp", "claude"} {
		eq(t, f.launch("--" + h).Argv[0], filepath.Join(f.tmp, "bin", h), h)
	}
}

func TestModelsGatewayOverridesManagedSettings(t *testing.T) {
	f := newFixture(t)
	withGateway(t, f, kv{"url": "https://mine.example", "key_cmd": "my-key", "env": kv{"LITELLM_URL": "https://my-mint.example"}})
	out := f.launch("--omp")
	eq(t, envVal(out, "ANTHROPIC_BASE_URL"), "https://mine.example", "models.yaml base wins")
	eq(t, envVal(out, "LITELLM_URL"), "https://my-mint.example", "models.yaml mint")
	f.run("sync")
	eq(t, readJSON(t, f.claude("settings.json"))["apiKeyHelper"], "my-key", "models.yaml key cmd")
	eq(t, get(readYAML(t, f.omp("models.yml")), "providers", "gw", "baseUrl"), "https://mine.example/v1", "omp base")
	contains(t, f.run("doctor"), "key cmd        my-key", "doctor key")
}

func TestDoctorShowsManagedSources(t *testing.T) {
	f := newFixture(t)
	doc := f.run("doctor")
	contains(t, doc, "https://gw.example ("+filepath.Join(f.managed, "00-env.json")+", "+filepath.Join(f.managed, "05-auth.json")+")", "gateway source")
	contains(t, doc, "key cmd        gw-key", "key")
}

// Launching renders into the agents' native homes and nothing else: the home holds only those
// dirs and the machine's own ~/.paddock, which is read, never written.
func TestNothingWrittenOutsideNativeHomes(t *testing.T) {
	f := newFixture(t)
	snap := func(dir string) []string {
		var out []string
		filepath.WalkDir(dir, func(p string, _ fs.DirEntry, _ error) error { out = append(out, p); return nil })
		return out
	}
	layer := snap(filepath.Join(f.home, ".paddock"))
	f.run("sync")
	for _, h := range []string{"omp", "claude"} {
		f.launchEnv(map[string]string{"HERDR_ENV": "1"}, "--"+h)
	}
	f.run("doctor")
	for _, name := range names(t, f.home) {
		if !slices.Contains([]string{".claude", ".claude.json", ".omp", ".paddock"}, name) {
			t.Errorf("stray %s in home", name)
		}
	}
	eq(t, snap(filepath.Join(f.home, ".paddock")), layer, "~/.paddock untouched")
	var files []string
	filepath.WalkDir(f.root, func(p string, d fs.DirEntry, _ error) error {
		if d != nil && d.Type().IsRegular() {
			files = append(files, d.Name())
		}
		return nil
	})
	want := []string{"AGENTS.md", "a.md", "communication.md", "omp.yml", "devenv.nix", "devenv.lock", "models.yaml",
		"SKILL.md", "SKILL.md", "SKILL.md", "pstack-sheet.yaml"}
	sort.Strings(files)
	sort.Strings(want)
	eq(t, files, want, "root files")
}

func TestStandaloneWithTheRepoCatalog(t *testing.T) {
	f := newFixture(t)
	must(t, os.RemoveAll(f.home+"/.paddock"))
	must(t, os.RemoveAll(f.managed))
	write(t, f.root+"/config/models.yaml", read(t, filepath.Join(code, "config", "models.yaml")))
	f.run("sync")
	eq(t, names(t, f.claude("skills")), []string{"only-base", "tdd", "trace"}, "skills")
	if !strings.HasSuffix(read(t, f.claude("skills/trace/SKILL.md")), "harness trace\n") {
		t.Error("harness trace should be used")
	}
	text := read(t, f.claude("CLAUDE.md"))
	contains(t, text, "# BASE", "base")
	if strings.Contains(text, "# EXTRA") {
		t.Error("extra layer leaked")
	}
	// Each agent's default is the one the catalog names for it, whatever the catalog holds today.
	catalog := readYAML(t, f.root+"/config/models.yaml")
	def := func(agent string) string {
		if id, ok := get(catalog, "overrides", agent, "default").(string); ok {
			return id
		}
		id, _ := get(catalog, "roles", "default").(string)
		return id
	}
	claude, _ := readJSON(t, f.claude("settings.json"))["model"].(string)
	eq(t, strings.TrimSuffix(claude, "[1m]"), def("claude"), "claude model")
	omp, _ := get(readYAML(t, f.omp("config.yml")), "modelRoles", "default").(string)
	if provider, id, ok := strings.Cut(omp, "/"); !ok || provider == "" || id != def("omp") {
		t.Errorf("omp default: got %q, want <provider>/%s", omp, def("omp"))
	}
}

// ~/.paddock layers over the checkout: its instructions and skills come after the root's, and its
// config file replaces the root's.
func TestHomeLayerOverlaysRoot(t *testing.T) {
	f := newFixture(t)
	write(t, f.home+"/.paddock/config/omp.yml", "personality: terse\n")
	md(t, f.home+"/.paddock/skills/x/SKILL.md", "home x\n", kv{"name": "x"})
	f.run("sync")
	if !strings.HasSuffix(read(t, f.claude("skills/x/SKILL.md")), "home x\n") {
		t.Error("home skill missing")
	}
	inOrder(t, read(t, f.claude("CLAUDE.md")), "# BASE", "# EXTRA", "RULE-A", "RULE-EXTRA")
	eq(t, readYAML(t, f.omp("config.yml"))["personality"], "terse", "home omp.yml replaces the root's")
}

func TestEveryAgentReachesTheSameMemory(t *testing.T) {
	f := newFixture(t)
	f.run("sync")
	self := "'" + f.p("bin/paddock") + "'"
	cl := readJSON(t, f.claude("settings.json"))
	eq(t, cl["autoMemoryEnabled"], true, "claude writes memory files")
	eq(t, cl["autoDreamEnabled"], false, "claude's own dream off")
	eq(t, get(cl, "hooks", "UserPromptSubmit", 0, "hooks", 0, "command"), self+" memory recall", "claude recall hook")
	eq(t, get(cl, "hooks", "SessionStart", 0, "hooks", 1, "command"), self+" memory context --no-index", "claude opening hook")
	eq(t, get(cl, "hooks", "UserPromptSubmit", 0, "hooks", 1, "command"), self+" warm prompt", "claude warm prompt hook")
	eq(t, get(cl, "hooks", "Stop", 0, "hooks", 0, "command"), self+" warm stop", "claude warm stop hook")
	eq(t, get(cl, "hooks", "SessionEnd", 0, "hooks", 1, "command"), self+" warm end", "claude warm end hook")
	cfg := readYAML(t, f.omp("config.yml"))
	eq(t, cfg["memory"], map[string]any{"backend": "off"}, "omp memory")
	eq(t, get(cfg, "sharpshooter", "enabled"), false, "omp sharpshooter")
	eq(t, get(readJSON(t, f.omp("mcp.json")), "mcpServers", "memory", "command"), f.p("bin/paddock"), "omp memory server")
	contains(t, read(t, f.omp("extensions/paddock-memory.ts")), `"before_agent_start"`, "omp recall extension")
	contains(t, read(t, f.omp("extensions/paddock-handoff.ts")), `const WARN_AT = 380000;`, "omp handoff extension")
}

func TestHarnessDefaultPicksHarness(t *testing.T) {
	f := newFixture(t)
	out := f.launchEnv(map[string]string{"HARNESS_DEFAULT": "claude"}, "hello")
	eq(t, out.Argv, []string{filepath.Join(f.tmp, "bin/claude"), "--permission-mode", "auto", "hello"}, "argv")
	eq(t, f.launchEnv(map[string]string{"HARNESS_DEFAULT": "claude"}, "--omp").Argv[0], filepath.Join(f.tmp, "bin/omp"), "flag wins")
}

func TestDiagramsLintsFilesAndFailsOnIssues(t *testing.T) {
	f := newFixture(t)
	good, bad := filepath.Join(f.tmp, "good.md"), filepath.Join(f.tmp, "bad.md")
	write(t, good, "# ok\n\n    ╭────╮\n    │ db │\n    ╰─┬──╯\n      ▼\n")
	write(t, bad, "# off by one\n\n    ╭────╮\n    ╰─┬──╯\n       │\n")
	eq(t, f.run("diagrams", good), "", "clean file prints nothing")
	cmd := exec.Command(harnessBin, "diagrams", good, bad)
	out, err := cmd.Output()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Fatalf("diagrams on a broken file: err %v, want exit 1", err)
	}
	inOrder(t, string(out), bad+":4:3: ┬ has an open down arm", bad+":5:4: │ reaches up into ─")
	if _, err := exec.Command(harnessBin, "diagrams", filepath.Join(f.tmp, "missing.md")).Output(); err == nil {
		t.Error("missing file succeeded")
	}
}

// claudeKey is Claude's project dir name for a short ASCII path.
func claudeKey(p string) string {
	return regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(p, "-")
}

// memoryFixture holds one claude session about make in a project dir.
func memoryFixture(t *testing.T) (*fixture, string, string) {
	f := newFixture(t)
	proj := filepath.Join(f.tmp, "proj")
	must(t, os.MkdirAll(proj, 0o755))
	var lines []string
	for i, text := range []string{"always use make up for the docker stacks, never docker compose", "Noted: make up runs buildx."} {
		role := []string{"user", "assistant"}[i]
		content := any(text)
		if role == "assistant" {
			content = []any{map[string]any{"type": "text", "text": text}}
		}
		rec, _ := json.Marshal(map[string]any{"type": role, "sessionId": "0b1c2d3e-0000-4000-8000-00000000000a", "cwd": proj,
			"timestamp": time.Now().Add(-time.Hour).Format(time.RFC3339Nano), "message": map[string]any{"role": role, "content": content}})
		lines = append(lines, string(rec))
	}
	rel := f.claude("projects/" + claudeKey(proj) + "/0b1c2d3e-0000-4000-8000-00000000000a.jsonl")
	write(t, rel, strings.Join(lines, "\n")+"\n")
	return f, proj, rel
}

// waitFor polls until cond holds or 20s pass.
func waitFor(cond func() bool) bool {
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if cond() {
			return true
		}
	}
	return cond()
}

// awaitSync waits for the detached sync a real launch spawned and returns its log. The cost line is
// the last thing it writes: ending a test sooner races it for the temp dir.
func (f *fixture) awaitSync() string {
	f.t.Helper()
	var log string
	if !waitFor(func() bool {
		log = read(f.t, f.p("memory/index/sync.log"))
		return strings.Contains(log, " cost: ") || strings.Contains(log, "cost ingest: ")
	}) {
		f.t.Fatalf("sync never finished: %s", log)
	}
	return log
}

func TestLaunchesSpawnOneMemorySyncAndDoNotWait(t *testing.T) {
	f, _, _ := memoryFixture(t)
	real := map[string]string{"HARNESS_DRY_RUN": "0"}
	start := time.Now()
	for _, h := range []string{"--claude", "--omp"} {
		eq(t, strings.TrimSpace(f.runEnv(real, h)), "real", h+" execs")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("two launches took %s", d)
	}
	log := f.awaitSync()
	if n := strings.Count(log, "archive: "); n != 1 {
		t.Errorf("%d syncs across two launches, want one:\n%s", n, log)
	}
	contains(t, log, "archive: 1 files of 1 sessions", "the transcript archived")
	contains(t, log, "prune: pruned 0 files", "nothing idle pruned")
	if !exists(f.p("memory/archive.db")) || !exists(f.p("memory/index/index.db")) || !exists(f.p("memory/archived")) {
		t.Error("archive, index or full-archive stamp missing")
	}
}

func TestDryRunSpawnsNoSync(t *testing.T) {
	f, _, _ := memoryFixture(t)
	f.run("--claude")
	time.Sleep(300 * time.Millisecond)
	if exists(f.p("memory/index/sync.log")) {
		t.Error("a dry run spawned a sync")
	}
}

// memory runs a memory command in dir the way a hook does: no checkout, the state dir from env.
func (f *fixture) memory(dir, stdin string, args ...string) (string, string, error) {
	cmd := exec.Command(harnessBin, append([]string{"memory"}, args...)...)
	cmd.Dir, cmd.Env = dir, []string{"HOME=" + f.home, "HARNESS_STATE=" + f.state, "PATH=/usr/bin:/bin"}
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return out.String(), errb.String(), err
}

func TestMemoryHooksAndToolsThroughTheBinary(t *testing.T) {
	f, proj, _ := memoryFixture(t)
	out, stderr, err := f.memory(f.tmp, "", "sync")
	if err != nil {
		t.Fatalf("sync: %v %s", err, stderr)
	}
	contains(t, out, "index: 1 sessions, 2 turns", "sync log")

	prompt, _ := json.Marshal(map[string]any{"cwd": proj, "hook_event_name": "UserPromptSubmit", "session_id": "now",
		"prompt": "how do we start the docker stacks, make or compose?"})
	out, stderr, err = f.memory(f.tmp, string(prompt), "recall")
	must(t, err)
	var hook map[string]any
	if err := json.Unmarshal([]byte(out), &hook); err != nil {
		t.Fatalf("recall printed %q (stderr %q)", out, stderr)
	}
	eq(t, get(hook, "hookSpecificOutput", "hookEventName"), "UserPromptSubmit", "recall event")
	contains(t, get(hook, "hookSpecificOutput", "additionalContext").(string), "0b1c2d3e-0000-4000-8000-00000000000a#0", "recall names the past turn")
	out, _, err = f.memory(f.tmp, string(prompt), "recall")
	must(t, err)
	eq(t, out, "", "the next prompt does not repeat the lead")

	start, _ := json.Marshal(map[string]any{"cwd": proj, "hook_event_name": "SessionStart", "session_id": "now"})
	out, _, err = f.memory(f.tmp, string(start), "context", "--text", "--no-index")
	must(t, err)
	contains(t, out, "Latest sessions in this project", "opening")
	contains(t, out, "always use make up", "opening names the session")

	req := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search","arguments":{"query":"buildx"}}}`,
	}, "\n") + "\n"
	out, stderr, err = f.memory(proj, req, "mcp")
	if err != nil {
		t.Fatalf("mcp: %v %s", err, stderr)
	}
	contains(t, out, "#1", "the MCP search finds the assistant turn")
	contains(t, out, "make up runs [buildx]", "with its snippet")

	out, _, err = f.memory(proj, "", "search", "docker", "compose")
	must(t, err)
	contains(t, out, "#0", "CLI search")
	out, _, err = f.memory(proj, "", "read", "0b1c2d3e#1")
	must(t, err)
	contains(t, out, "#1 assistant", "CLI read")
	out, _, err = f.memory(proj, "", "status")
	must(t, err)
	contains(t, out, "1 sessions, 1 files", "status")
}

func TestIdleSessionIsPrunedAndResumeBringsItBack(t *testing.T) {
	f, proj, rel := memoryFixture(t)
	old := time.Now().Add(-80 * time.Hour)
	must(t, os.Chtimes(rel, old, old))
	out, stderr, err := f.memory(f.tmp, "", "sync", "--prune", "--dry-run")
	must(t, err)
	contains(t, out, "would prune 1 files of 1 sessions", "dry run "+stderr)
	if !exists(rel) {
		t.Fatal("a dry run pruned")
	}
	out, _, err = f.memory(f.tmp, "", "sync", "--prune")
	must(t, err)
	contains(t, out, "prune: pruned 1 files of 1 sessions", "prune")
	if exists(rel) {
		t.Fatal("the idle transcript is still on disk")
	}
	// Still searchable once off disk.
	out, _, err = f.memory(proj, "", "search", "buildx")
	must(t, err)
	contains(t, out, "#1", "search after prune")

	got := f.runEnv(map[string]string{"HARNESS_DRY_RUN": "0"}, "--claude", "--resume", "0b1c2d3e-0000-4000-8000-00000000000a")
	f.awaitSync()
	eq(t, strings.TrimSpace(got), "real", "claude resumes")
	if !exists(rel) {
		t.Fatal("resume did not restore the transcript")
	}
	contains(t, read(t, rel), "always use make up", "restored bytes")
}

func TestMemoryCLIWithoutRoot(t *testing.T) {
	f := newFixture(t)
	proj := filepath.Join(f.tmp, "proj")
	must(t, os.MkdirAll(filepath.Join(proj, "sub"), 0o755))
	git(t, proj, "init", "-q")
	memdir := f.claude("projects/" + claudeKey(proj) + "/memory")
	run := func(dir, stdin string, args ...string) (string, string, error) {
		cmd := exec.Command(harnessBin, args...)
		cmd.Dir, cmd.Env = dir, []string{"HOME=" + f.home, "HARNESS_STATE=" + f.state, "PATH=/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader(stdin)
		var out, errb strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		return out.String(), errb.String(), err
	}
	out, _, err := run(filepath.Join(proj, "sub"), "", "memory", "path")
	must(t, err)
	eq(t, out, memdir+"\n", "memory path from a subdir")
	out, _, err = run(f.tmp, "", "memory", "path", "proj/sub")
	must(t, err)
	eq(t, out, memdir+"\n", "memory path for a relative dir")

	payload, _ := json.Marshal(map[string]any{"cwd": proj, "hook_event_name": "SessionStart"})
	out, _, err = run(f.tmp, string(payload), "memory", "context")
	must(t, err)
	eq(t, out, "", "empty memory injects nothing")
	write(t, filepath.Join(memdir, "MEMORY.md"), "- [Make](make.md) - always use make up\n")
	out, _, err = run(f.tmp, string(payload), "memory", "context")
	must(t, err)
	var hook map[string]any
	must(t, json.Unmarshal([]byte(out), &hook))
	ctx, _ := get(hook, "hookSpecificOutput", "additionalContext").(string)
	contains(t, ctx, "- [Make](make.md) - always use make up", "injected index")
	contains(t, ctx, memdir, "injected dir")

	out, stderr, err := run(f.tmp, "not json", "memory", "context")
	if err != nil || out != "" || !strings.Contains(stderr, "hook payload") {
		t.Errorf("bad payload: err %v, out %q, stderr %q; want exit 0 with the error on stderr", err, out, stderr)
	}
	if _, _, err := run(f.tmp, "", "memory", "bogus"); err == nil {
		t.Error("memory bogus succeeded")
	}
}

// classifierFixture is a launch on a capable Mac: the gate extension checked out, uv installed, the
// gate battery committed, and a judge answering on the port the launch is told to use.
func classifierFixture(t *testing.T, f *fixture) (extension string, env map[string]string, srv *judgetest.Server) {
	t.Helper()
	extension = filepath.Join(f.root, "judge", "extension", "gate.ts")
	write(t, extension, "export default () => {}\n")
	write(t, f.root+"/judge/gates/jev-9b-ft-v3.json", judgetest.GateJSON)
	uv := filepath.Join(f.tmp, "bin", "uv")
	write(t, uv, "#!/bin/sh\nexit 1\n")
	must(t, os.Chmod(uv, 0o755))
	srv = judgetest.NewServer(t)
	return extension, map[string]string{"HARNESS_JUDGE_HOST": "darwin/arm64/64", "HARNESS_JUDGE_PORT": fmt.Sprint(srv.Port),
		"HARNESS_UV_BIN": uv}, srv
}

func TestJudgeLaunchLoadsTheClassifierWhenTheJudgeAnswers(t *testing.T) {
	f := newFixture(t)
	extension, env, _ := classifierFixture(t, f)
	env["HARNESS_JUDGE_GATE"] = "/stale/shell/paddock" // a shell's own never reaches omp
	out := f.launchEnv(env, "--omp", "--judge", "--model", "review", "hello")
	eq(t, out.Argv, []string{filepath.Join(f.tmp, "bin/omp"), "--model", "gw/rev", "-e", extension, "hello"}, "argv")
	eq(t, out.Sandbox, (*string)(nil), "no sandbox under --judge")
	gate := envVal(out, "HARNESS_JUDGE_GATE")
	eq(t, gate != "<nil>" && gate != "/stale/shell/paddock" && filepath.IsAbs(gate), true, "gate binary set by the launcher")
	doc := f.runEnv(env, "doctor")
	contains(t, doc, "on: jev-9b-ft-v3", "doctor classifier row")
	contains(t, doc, "judge audit log", "doctor audit row")
}

// Without --judge no judge is probed or loaded, and a shell's gate variable never reaches omp.
func TestJudgeIsOptIn(t *testing.T) {
	f := newFixture(t)
	_, env, srv := classifierFixture(t, f)
	env["HARNESS_JUDGE_GATE"] = "/stale/shell/paddock"
	out := f.launchEnv(env, "--omp", "--model", "review", "hello")
	eq(t, out.Argv, []string{filepath.Join(f.tmp, "bin/omp"), "--model", "gw/rev", "hello"}, "argv")
	eq(t, envVal(out, "HARNESS_JUDGE_GATE"), "<nil>", "gate env")
	eq(t, srv.Hits.Load(), int64(0), "judge requests")
}

func TestLaunchFlagsAreRejectedWhereTheyCannotHold(t *testing.T) {
	f := newFixture(t)
	for _, c := range []struct {
		args []string
		env  string
		want string
	}{
		{[]string{"--claude", "--judge", "hi"}, "", "claude cannot load the judge"},
		{[]string{"--omp", "--judge", "--sandbox", "hi"}, "", "drop --sandbox"},
		{[]string{"--sandbox", "--claude", "hi"}, "SBX_SESSION=abc", "devenv session without a sandbox"},
	} {
		cmd := exec.Command(harnessBin, c.args...)
		cmd.Dir = f.tmp
		for k, v := range f.env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		if c.env != "" {
			cmd.Env = append(cmd.Env, c.env)
		}
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), c.want) {
			t.Errorf("%v: err %v, output %q", c.args, err, out)
		}
	}
}

func TestJudgeLaunchIsPlainOmpWhenTheHostCannotRunTheJudge(t *testing.T) {
	for name, override := range map[string]map[string]string{
		"linux":      {"HARNESS_JUDGE_HOST": "linux/amd64/64"},
		"intel mac":  {"HARNESS_JUDGE_HOST": "darwin/amd64/64"},
		"small mac":  {"HARNESS_JUDGE_HOST": "darwin/arm64/16"},
		"opted out":  {"HARNESS_JUDGE": "off"},
		"no uv":      {"HARNESS_UV_BIN": "/nonexistent/uv"},
		"judge down": {"HARNESS_JUDGE_PORT": "1"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			_, env, _ := classifierFixture(t, f)
			for k, v := range override {
				env[k] = v
			}
			out := f.launchEnv(env, "--omp", "--judge", "--model", "review", "hello")
			eq(t, out.Argv, []string{filepath.Join(f.tmp, "bin/omp"), "--model", "gw/rev", "hello"}, "argv")
			eq(t, envVal(out, "HARNESS_JUDGE_GATE"), "<nil>", "gate env")
		})
	}
}

// ── sandbox ──────────────────────────────────────────────────────────────────

func onMac(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("the sandbox runs on macOS only")
	}
}

// Without a devenv.nix the agent gets the layers' default project, copied into the state dir, and
// asks for nothing: the sandbox is the boundary.
func TestSandboxedLaunchInTheDefaultProject(t *testing.T) {
	onMac(t)
	f := newFixture(t)
	f.sandbox = true
	for agent, flags := range map[string][]string{
		"--claude": {"--dangerously-skip-permissions"},
		"--omp":    {"--approval-mode=yolo"},
	} {
		out := f.launch(agent, "hi")
		if want := realpath(t, f.p("sandbox/default")); out.Sandbox == nil || *out.Sandbox != want {
			t.Errorf("%s sandbox = %v, want %s", agent, out.Sandbox, want)
		}
		eq(t, out.Argv[1:], append(flags, "hi"), agent+" argv")
	}
	eq(t, read(t, f.p("sandbox/default/devenv.nix")), read(t, f.root+"/config/devenv.nix"), "default devenv.nix copied")
	// the lock is devenv's from then on: a changed layer lock is not copied over it
	write(t, f.p("sandbox/default/devenv.lock"), "{\"pinned\": 1}\n")
	f.launch("hi")
	eq(t, read(t, f.p("sandbox/default/devenv.lock")), "{\"pinned\": 1}\n", "lock kept")
}

// A devenv.nix at or above the launch dir is the project; the layers' default is not used.
func TestSandboxUsesTheProjectsDevenv(t *testing.T) {
	onMac(t)
	f := newFixture(t)
	proj := filepath.Join(f.tmp, "proj")
	write(t, proj+"/devenv.nix", "{ ... }: { }\n")
	must(t, os.MkdirAll(proj+"/sub", 0o755))
	cmd := exec.Command(harnessBin, "--sandbox", "--claude", "hi")
	cmd.Dir = proj + "/sub"
	for k, v := range f.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	b, err := cmd.Output()
	must(t, err)
	var out launchOut
	must(t, json.Unmarshal(b, &out))
	if out.Sandbox == nil || *out.Sandbox != proj {
		t.Errorf("sandbox = %v, want %s", out.Sandbox, proj)
	}
	if exists(f.p("sandbox/default/devenv.nix")) {
		t.Error("default project written for a launch inside a project")
	}
}

// Inside a sandboxed shell, `paddock` starts the agent in place: no nested sandbox, no sync (the
// state dir is read-only there), and no prompts.
func TestInsideASandboxTheAgentStartsInPlace(t *testing.T) {
	f := newFixture(t)
	out := f.launchEnv(map[string]string{"SBX_SESSION": "abc", "SBX_SANDBOXED": "1"}, "--claude", "hi")
	eq(t, out.Argv[1:], []string{"--dangerously-skip-permissions", "hi"}, "argv")
	eq(t, out.Sandbox, (*string)(nil), "no nested sandbox")
	if exists(f.p("claude/settings.json")) {
		t.Error("synced inside a sandbox")
	}
	// a plain devenv shell is the host: the agent keeps its approvals
	out = f.launchEnv(map[string]string{"SBX_SESSION": "abc"}, "--claude", "hi")
	eq(t, out.Argv[1:], []string{"--permission-mode", "auto", "hi"}, "plain session argv")
}

// paddock cache reads the TTL of each agent's cache write from its own usage report and fails
// when an agent wrote 5-minute entries.
func TestCacheReportsEachAgentsTTL(t *testing.T) {
	f := newFixture(t)
	write(t, filepath.Join(f.tmp, "bin", "claude"), `#!/bin/sh
echo '{"usage":{"cache_creation":{"ephemeral_1h_input_tokens":51380,"ephemeral_5m_input_tokens":0}},"modelUsage":{"claude-opus-5-5":{}}}'
`)
	write(t, filepath.Join(f.tmp, "bin", "omp"), `#!/bin/sh
echo '{"type":"message_end","message":{"role":"user"}}'
echo '{"type":"message_end","message":{"role":"assistant","provider":"gw","model":"big","usage":{"cacheWrite":629,"cttl":{"ephemeral5m":629}}}}'
`)
	for _, b := range []string{"claude", "omp"} {
		must(t, os.Chmod(filepath.Join(f.tmp, "bin", b), 0o755))
	}
	cache := func(args ...string) (string, int) {
		cmd := exec.Command(harnessBin, args...)
		cmd.Dir = f.tmp
		for k, v := range f.env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		out, err := cmd.Output()
		code := 0
		if e, ok := err.(*exec.ExitError); ok {
			code = e.ExitCode()
		} else {
			must(t, err)
		}
		return string(out), code
	}
	out, code := cache("cache")
	contains(t, out, "claude  claude-opus-5-5", "claude model")
	contains(t, out, "1h   1h=51380 5m=0", "claude 1h write")
	contains(t, out, "omp     gw/big", "omp model")
	contains(t, out, "5m   1h=0 5m=629", "omp 5m write")
	eq(t, code, 1, "a 5m agent fails the check")
	out, code = cache("--claude", "cache")
	eq(t, code, 0, "claude alone passes")
	eq(t, strings.Count(out, "\n"), 1, "only the flagged agent runs")
}

func TestOmpCostProgramRendering(t *testing.T) {
	f := newFixture(t)
	write(t, f.root+"/config/models.gateway.yaml", read(t, filepath.Join(code, "config", "models.gateway.yaml")))
	write(t, f.root+"/rules/communication.md", read(t, filepath.Join(code, "rules", "communication.md")))
	write(t, f.omp("config.yml"), "tui:\n  renderSvg: true\n")
	f.run("sync")
	eq(t, strings.Count(read(t, f.omp("AGENTS.md")), "# Communication"), 0, "omp AGENTS.md style copies")
	eq(t, strings.Count(read(t, f.omp("APPEND_SYSTEM.md")), "# Communication"), 1, "omp APPEND_SYSTEM style copies")
	eq(t, strings.Count(read(t, f.claude("CLAUDE.md")), "# Communication"), 1, "claude CLAUDE.md style copies")
	if strings.Contains(read(t, f.omp("APPEND_SYSTEM.md")), "Glyph kit") {
		t.Error("diagram kit is a skill, not part of the style")
	}
	cfg := readYAML(t, f.omp("config.yml"))
	eq(t, get(cfg, "mcp", "evalNamespaces"), true, "mcp.evalNamespaces")
	eq(t, get(cfg, "tools", "artifactHeadBytes"), 4, "artifactHeadBytes")
	eq(t, get(cfg, "tools", "artifactTailBytes"), 4, "artifactTailBytes")
	eq(t, get(cfg, "tools", "artifactSpillThreshold"), 8, "artifactSpillThreshold")
	eq(t, get(cfg, "bashInterceptor", "enabled"), false, "bashInterceptor")
	eq(t, get(cfg, "find", "enabled"), "on", "find")
	eq(t, get(cfg, "tui", "renderSvg"), false, "a saved tui.renderSvg toggle loses to omp.yml")
	eq(t, get(cfg, "computer", "enabled"), true, "computer")
	eq(t, len(get(cfg, "skills", "manualSkills").([]any)), 8, "manualSkills")
	eq(t, len(get(cfg, "task", "agentCompactionThresholdOverrides").(map[string]any)), 11, "compaction overrides")
	roles := get(cfg, "modelRoles").(map[string]any)
	eq(t, roles["router"], "agentgateway/amazon-ergo-1.0", "router role")
	eq(t, roles["task"], "agentgateway/claude-sonnet-5-6:low", "task role")
	for _, rel := range []string{
		"extensions/paddock-guard.ts", "extensions/paddock-route.ts", "extensions/paddock-handoff.ts",
		"paddock/paddock-reload.ts", "paddock/guard.impl.ts", "paddock/route.impl.ts",
	} {
		src := read(t, f.omp(rel))
		if strings.Contains(src, "__GUARD__") || strings.Contains(src, "__ROUTING__") || strings.Contains(src, "__SUB_WARN_AT__") || strings.Contains(src, "__PADDOCK__") {
			t.Errorf("%s has an unreplaced placeholder", rel)
		}
	}
	for _, rel := range []string{"paddock/guard.json", "paddock/route.json"} {
		var v map[string]any
		if err := json.Unmarshal([]byte(read(t, f.omp(rel))), &v); err != nil {
			t.Errorf("%s is not JSON: %v", rel, err)
		}
	}
	var cost struct {
		Interventions []struct{ ID string }
	}
	if err := json.Unmarshal([]byte(read(t, f.p("cost/config.json"))), &cost); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, iv := range cost.Interventions {
		ids = append(ids, iv.ID)
	}
	eq(t, ids, []string{"guard.cap/1", "guard.block/1", "guard.brief/1", "route/1", "swarm/1",
		"compaction.subagent/1", "mcp.eval/1", "role.task/1", "context.dedupe/1"}, "cost interventions")
}

func TestPictureInstructionsNeverTeachSVG(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(code, "rules", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"diagrams", "infographic", "watup"} {
		files = append(files, filepath.Join(code, "skills", s, "SKILL.md"))
	}
	const ban = "Never write an ` ```svg ` fence in a reply."
	bans := 0
	for _, f := range files {
		text := strings.Join(strings.Fields(read(t, f)), " ")
		bans += strings.Count(text, ban)
		text = strings.ReplaceAll(text, ban, "")
		if i := strings.Index(strings.ToLower(text), "svg"); i >= 0 {
			t.Errorf("%s teaches svg, pictures are PNGs from skill infographic: …%s…", f, text[max(0, i-40):min(len(text), i+40)])
		}
	}
	eq(t, bans, 1, "svg bans in the picture instructions")
}
