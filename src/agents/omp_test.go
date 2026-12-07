package agents

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/Quentin-M/paddock/config"
)

func readYAML(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := yaml.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestOmpSyncGateway(t *testing.T) {
	ctx := fixture(t, gateway())
	d := (omp{}).Home(ctx)
	if err := (omp{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := readYAML(t, filepath.Join(d, "config.yml"))
	roles := cfg["modelRoles"].(map[string]any)
	for k, want := range map[string]string{"default": "gw/big", "slow": "gw/big:high", "review": "gw/rev", "commit": "gw/small:low", "vision": "gw/rev",
		"advisor": "gw/rev:high", "plan": "gw/big", "task": "gw/small",
		"smol": "gw/small:low", "fast": "gw/small", "memory": "gw/small", "judge": "gw/small", "extra": "gw/rev"} {
		if roles[k] != want {
			t.Errorf("modelRoles.%s = %v, want %s", k, roles[k], want)
		}
	}
	if _, ok := roles["image"]; ok {
		t.Errorf("image role points at a chat model: %v", roles["image"])
	}
	if b, _ := os.ReadFile(filepath.Join(d, "WATCHDOG.yml")); string(b) != WatchdogSeed {
		t.Errorf("WATCHDOG.yml = %q", b)
	}
	if s := cfg["startup"].(map[string]any); s["checkUpdate"] != false {
		t.Errorf("startup = %v: `omp update` would replace the fork build", s)
	}
	if a := cfg["advisor"].(map[string]any); a["enabled"] != true || roles["advisor"] != "gw/rev:high" {
		t.Errorf("advisor %v, role %v", a, roles["advisor"])
	}
	// Each prompt would otherwise pay an auto-thinking judge call, and a Reviewer concern would reopen a finished run.
	if cfg["defaultThinkingLevel"] != "medium" || cfg["advisor"].(map[string]any)["continueSeverity"] != "blocker" {
		t.Errorf("thinking %v, advisor %v", cfg["defaultThinkingLevel"], cfg["advisor"])
	}
	// An elided read costs a second read request for the ranges the edit needs.
	if sum := cfg["read"].(map[string]any)["summarize"].(map[string]any); sum["enabled"] != false || sum["prose"] != false {
		t.Errorf("read.summarize = %v", sum)
	}
	skills := cfg["skills"].(map[string]any)
	if skills["enableAgentsUser"] != false || cfg["personality"] != "pragmatic" {
		t.Errorf("base not merged: %v", cfg)
	}
	if c := cfg["compaction"].(map[string]any); c["idleTimeoutSeconds"] != 3000 || c["thresholdTokens"] != 420000 {
		t.Errorf("compaction = %v, want idleTimeoutSeconds 3000, thresholdTokens 420000", c)
	}
	if cfg["memory"].(map[string]any)["backend"] != "off" || cfg["mnemopi"] != nil {
		t.Errorf("memory = %v %v", cfg["memory"], cfg["mnemopi"])
	}
	p := readYAML(t, filepath.Join(d, "models.yml"))["providers"].(map[string]any)["gw"].(map[string]any)
	if p["api"] != "openai-responses" || p["disableStrictTools"] != true || p["baseUrl"] != "https://gw.example/v1" {
		t.Errorf("provider = %v", p)
	}
	ids := []string{}
	for _, m := range p["models"].([]any) {
		mm := m.(map[string]any)
		ids = append(ids, mm["id"].(string))
		if mm["id"] == "big" && (mm["api"] != "anthropic-messages" || mm["contextWindow"] != 1000000 ||
			mm["cost"].(map[string]any)["cacheWrite"] != 5 || mm["promptCache"].(map[string]any)["short"] != 300 ||
			mm["compat"].(map[string]any)["supportsLongCacheRetention"] != true) {
			t.Errorf("big = %v", mm)
		}
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"big", "rev", "small"}) {
		t.Errorf("model ids = %v", ids)
	}
	if b, _ := os.ReadFile(filepath.Join(d, "APPEND_SYSTEM.md")); string(b) != "STYLE-BODY\n" {
		t.Errorf("APPEND_SYSTEM.md = %q", b)
	}
	if _, err := os.Stat(filepath.Join(d, "AGENTS.md")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(d, "agents")); !os.IsNotExist(err) {
		t.Error("agents dir generated")
	}
}

// omp runs the apiKey command in a shell with its own env; the helper must still see the pair baseUrl came from.
func TestKeyCmdRunsWithTheProviderPair(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "helper")
	write(t, helper, "#!/bin/sh\necho \"$ANTHROPIC_BASE_URL|${LITELLM_URL-unset}\"\n", 0o755)
	stale := []string{"PATH=/usr/bin:/bin", "ANTHROPIC_BASE_URL=https://stale.example", "LITELLM_URL=https://stale-mint.example"}
	for _, tc := range []struct {
		keyEnv map[string]string
		want   string
	}{
		{map[string]string{"ANTHROPIC_BASE_URL": "https://gw.example", "LITELLM_URL": "https://mint.example"},
			"https://gw.example|https://mint.example"},
		{map[string]string{"ANTHROPIC_BASE_URL": "https://gw.example"}, "https://gw.example|unset"},
	} {
		m := gateway()
		m.Gateway.KeyCmd, m.Gateway.Env = helper, tc.keyEnv
		m.Gateway.URL = tc.keyEnv["ANTHROPIC_BASE_URL"]
		key := Providers(m)["gw"].(map[string]any)["apiKey"].(string)
		cmd := exec.Command("/bin/sh", "-c", strings.TrimPrefix(key, "!"))
		cmd.Env = stale
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if got := strings.TrimSpace(string(out)); got != tc.want {
			t.Errorf("%s printed %q, want %q", key, got, tc.want)
		}
	}
}

// /advisor configure owns WATCHDOG.yml once it exists.
func TestOmpSyncKeepsAnEditedWatchdog(t *testing.T) {
	ctx := fixture(t, gateway())
	path := filepath.Join((omp{}).Home(ctx), "WATCHDOG.yml")
	write(t, path, "advisors:\n  - name: Mine\n", 0o644)
	if err := (omp{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "advisors:\n  - name: Mine\n" {
		t.Errorf("WATCHDOG.yml = %q", b)
	}
}

func TestSyncWithoutGatewayHasNoProviders(t *testing.T) {
	ctx := fixture(t, &config.Models{Raw: map[string]any{"provider": "gw", "roles": map[string]any{"default": "big"},
		"models": map[string]any{"big": map[string]any{"subscription": "anthropic"}}}})
	if err := (omp{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	m := readYAML(t, filepath.Join((omp{}).Home(ctx), "models.yml"))
	if p, ok := m["providers"].(map[string]any); !ok || len(p) != 0 {
		t.Errorf("providers = %v", m["providers"])
	}
	if r := readYAML(t, filepath.Join((omp{}).Home(ctx), "config.yml"))["modelRoles"].(map[string]any); r["default"] != "anthropic/big" {
		t.Errorf("default = %v", r["default"])
	}
}

func TestSyncSeedsReviewerRoutingAndRoleTags(t *testing.T) {
	ctx := fixture(t, gateway())
	cfgPath := filepath.Join((omp{}).Home(ctx), "config.yml")
	write(t, cfgPath, "task:\n  agentModelOverrides:\n    custom: '@fast'\nmodelTags:\n  fast:\n    name: Mine\n", 0o644)
	if err := (omp{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := readYAML(t, cfgPath)
	over := cfg["task"].(map[string]any)["agentModelOverrides"].(map[string]any)
	for _, agent := range []string{"reviewer", "security-reviewer"} {
		if over[agent] != "@review" {
			t.Errorf("agentModelOverrides.%s = %v, want @review", agent, over[agent])
		}
	}
	if over["custom"] != "@fast" {
		t.Errorf("user override lost: %v", over)
	}
	tags := cfg["modelTags"].(map[string]any)
	if tags["review"].(map[string]any)["name"] != "REVIEW" {
		t.Errorf("review tag = %v", tags["review"])
	}
	for _, role := range []string{"image", "web", "speech", "dictation", "widget", "judge", "memory"} {
		if tags[role].(map[string]any)["hidden"] != true {
			t.Errorf("%s not hidden: %v", role, tags[role])
		}
	}
	if tags["fast"].(map[string]any)["name"] != "Mine" || tags["fast"].(map[string]any)["hidden"] != true {
		t.Errorf("fast tag = %v", tags["fast"])
	}
}

func TestRealCatalogReviewIsTheOnlySolRole(t *testing.T) {
	ctx := fixture(t, nil)
	m, err := config.Load("../../config/models.yaml", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx.Models = m
	if err := (omp{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	roles := readYAML(t, filepath.Join((omp{}).Home(ctx), "config.yml"))["modelRoles"].(map[string]any)
	review := m.Resolve("omp", "review")
	for role, ref := range roles {
		if (ref == review) != (role == "review") {
			t.Errorf("modelRoles.%s = %v, review model is %s", role, ref, review)
		}
	}
}

func TestOmpSyncKeepsUserSettings(t *testing.T) {
	ctx := fixture(t, gateway())
	cfgPath := filepath.Join((omp{}).Home(ctx), "config.yml")
	write(t, cfgPath, "prewalk:\n  enabled: true\ncomposer:\n  tokenRate: true\nmemory:\n  backend: local\n"+
		"modelRoles:\n  stale: gw/gone\n", 0o644)
	if err := (omp{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := readYAML(t, cfgPath)
	if get := func(k, sub string) any { return cfg[k].(map[string]any)[sub] }; get("prewalk", "enabled") != true ||
		get("composer", "tokenRate") != true || get("composer", "shape") != "field" {
		t.Errorf("user edits or base defaults lost: %v", cfg)
	}
	if cfg["memory"].(map[string]any)["backend"] != "off" {
		t.Errorf("harness-owned memory.backend overridden: %v", cfg["memory"])
	}
	if r := cfg["modelRoles"].(map[string]any); r["stale"] != nil || r["default"] != "gw/big" {
		t.Errorf("modelRoles = %v", r)
	}
}

func TestOmpEnv(t *testing.T) {
	ctx := fixture(t, gateway())
	ctx.Env["OMP_PROFILE"], ctx.Env["PI_PROFILE"], ctx.Env["HERDR_ENV"] = "x", "y", "1"
	ctx.Env["PI_CODING_AGENT_DIR"], ctx.Env["PI_CONFIG_DIR"] = "/a", "b"
	if err := (omp{}).Env(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := ctx.Env["OMP_PROFILE"]; ok {
		t.Error("OMP_PROFILE kept")
	}
	if _, ok := ctx.Env["PI_PROFILE"]; ok {
		t.Error("PI_PROFILE kept")
	}
	for _, k := range []string{"PI_CODING_AGENT_DIR", "PI_CONFIG_DIR"} {
		if v, ok := ctx.Env[k]; ok {
			t.Errorf("%s = %s, want unset", k, v)
		}
	}
	if got, want := ctx.Env["REVIEW_AUTHOR_MODEL"], ctx.Models.RoleModel("omp", "default"); got != want {
		t.Errorf("REVIEW_AUTHOR_MODEL = %q, want %q", got, want)
	}
	if ctx.Env["PI_FORCE_IMAGE_PROTOCOL"] != "kitty" {
		t.Error("kitty not defaulted under herdr")
	}
	ctx = fixture(t, gateway())
	ctx.Env["TERM_PROGRAM"], ctx.Env["PI_FORCE_IMAGE_PROTOCOL"] = "herdr", "sixel"
	_ = (omp{}).Env(ctx)
	if ctx.Env["PI_FORCE_IMAGE_PROTOCOL"] != "sixel" {
		t.Error("explicit image protocol overridden")
	}
	ctx = fixture(t, gateway())
	_ = (omp{}).Env(ctx)
	if _, ok := ctx.Env["PI_FORCE_IMAGE_PROTOCOL"]; ok {
		t.Error("kitty set outside herdr")
	}
}

func prepare(t *testing.T, ctx *Ctx, l Launch) []string {
	t.Helper()
	p, err := Prepare(ctx, omp{}, l)
	if err != nil {
		t.Fatal(err)
	}
	return p.Argv
}

func TestOmpArgv(t *testing.T) {
	ctx := fixture(t, gateway())
	bin := filepath.Join(ctx.Cwd, "bin", "omp")
	got := prepare(t, ctx, Launch{Model: "review", Args: []string{"hello"}})
	if strings.Join(got, " ") != bin+" --model gw/rev --approval-mode=yolo hello" {
		t.Errorf("argv = %v", got)
	}
	if got := prepare(t, ctx, Launch{Mode: Prompted}); !slices.Equal(got, []string{bin}) {
		t.Errorf("argv = %v", got)
	}
	if got := prepare(t, ctx, Launch{Args: []string{"--approval-mode=ask"}}); !slices.Equal(got, []string{bin, "--approval-mode=ask"}) {
		t.Errorf("user approval mode overridden: %v", got)
	}
	got = prepare(t, ctx, Launch{Mode: Judged, Judge: "/ext.ts", Args: []string{"hi"}})
	if !slices.Equal(got, []string{bin, "-e", "/ext.ts", "hi"}) {
		t.Errorf("judged argv = %v", got)
	}
}

// omp 19 loads its native addon lazily: --help and --version exit before unpacking it, so the
// host unpack must start a real subcommand. Otherwise a sandboxed omp cannot load the addon.
func TestOmpSyncUnpacksNativesOnTheHost(t *testing.T) {
	ctx := fixture(t, gateway())
	bin := filepath.Join(strings.SplitN(ctx.Env.Get("PATH"), ":", 2)[0], "omp")
	write(t, bin, `#!/bin/sh
case $1 in --help|--version|help) exit 0 ;; esac
mkdir -p "$PI_NATIVES_DIR/19.4.1" && : >"$PI_NATIVES_DIR/19.4.1/pi_natives.node"
`, 0o755)
	must(t, (omp{}).Sync(ctx))
	if _, err := os.Stat(filepath.Join(ompNatives(ctx.State), "19.4.1", "pi_natives.node")); err != nil {
		t.Fatalf("addon not unpacked on the host: %v", err)
	}
}

func TestOmpAgentDir(t *testing.T) {
	home, xdg := t.TempDir(), t.TempDir()
	if got := OmpAgentDir(home, xdg); got != filepath.Join(home, ".omp", "agent") {
		t.Errorf("no xdg omp dir: %s", got)
	}
	must(t, os.MkdirAll(filepath.Join(xdg, "omp"), 0o755))
	if got := OmpAgentDir(home, xdg); got != filepath.Join(xdg, "omp", "agent") {
		t.Errorf("xdg omp dir: %s", got)
	}
	if got := OmpAgentDir(home, ""); got != filepath.Join(home, ".omp", "agent") {
		t.Errorf("empty xdg: %s", got)
	}
}

func TestGrantsProtectNativeHomes(t *testing.T) {
	ctx := fixture(t, gateway())
	g := Grants(ctx)
	for _, p := range []string{
		filepath.Join(ctx.Sys.Home, ".claude.json"), filepath.Join(ctx.Sys.Home, ".claude", "settings.json"),
		filepath.Join(ctx.Sys.Home, ".omp", "agent", "config.yml"), ompNatives(ctx.State)} {
		if !slices.Contains(g.Protect, p) {
			t.Errorf("%s not protected: %v", p, g.Protect)
		}
	}
	for _, p := range []string{filepath.Join(ctx.Sys.Home, ".claude"), filepath.Join(ctx.Sys.Home, ".omp", "agent")} {
		if !slices.Contains(g.Write, p) {
			t.Errorf("%s not writable: %v", p, g.Write)
		}
	}
	if slices.Contains(g.Env, "HARNESS_LAYERS") {
		t.Error("HARNESS_LAYERS still let in")
	}
}
