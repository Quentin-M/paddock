package agents

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/route"
	"github.com/Quentin-M/paddock/sys"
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
	want, _ := os.ReadFile("../../config/watchdog.yml")
	if b, _ := os.ReadFile(filepath.Join(d, "WATCHDOG.yml")); len(want) == 0 || string(b) != string(want) {
		t.Errorf("WATCHDOG.yml = %q, want the config/watchdog.yml roster", b)
	}
	// The repo roster wins over an edit on the machine, like models.yml.
	write(t, filepath.Join(d, "WATCHDOG.yml"), "advisors: []\n", 0o644)
	if err := (omp{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(d, "WATCHDOG.yml")); string(b) != string(want) {
		t.Errorf("WATCHDOG.yml after a local edit = %q, want the repo roster restored", b)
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

func TestOmpSyncRendersLocalProvidersBesideTheGateway(t *testing.T) {
	for _, tc := range []struct {
		name      string
		m         *config.Models
		providers []string
	}{
		{"gateway", gateway(), []string{"gw", "sushi"}},
		{"no gateway", &config.Models{Raw: map[string]any{"provider": "gw", "roles": map[string]any{"default": "big"},
			"models": map[string]any{"big": map[string]any{"subscription": "anthropic"}}}}, []string{"sushi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.m.Raw["providers"] = map[string]any{"sushi": map[string]any{"url": "http://127.0.0.1:12345/v1"}}
			tc.m.Raw["models"].(map[string]any)["nano"] = map[string]any{"provider": "sushi", "context": 1048576, "reasoning": true}
			tc.m.Raw["roles"].(map[string]any)["local"] = "nano"
			ctx := fixture(t, tc.m)
			if err := (omp{}).Sync(ctx); err != nil {
				t.Fatal(err)
			}
			d := (omp{}).Home(ctx)
			providers := readYAML(t, filepath.Join(d, "models.yml"))["providers"].(map[string]any)
			if got := slices.Sorted(maps.Keys(providers)); !slices.Equal(got, tc.providers) {
				t.Fatalf("providers = %v, want %v", got, tc.providers)
			}
			want := map[string]any{"baseUrl": "http://127.0.0.1:12345/v1", "auth": "none", "api": "openai-completions",
				"models": []any{map[string]any{"id": "nano", "contextWindow": 1048576, "reasoning": true}}}
			if !reflect.DeepEqual(providers["sushi"], want) {
				t.Errorf("sushi = %v, want %v", providers["sushi"], want)
			}
			if gw, ok := providers["gw"].(map[string]any); ok {
				for _, m := range gw["models"].([]any) {
					if m.(map[string]any)["id"] == "nano" {
						t.Errorf("gateway lists the local model: %v", gw["models"])
					}
				}
			}
			roles := readYAML(t, filepath.Join(d, "config.yml"))["modelRoles"].(map[string]any)
			if roles["local"] != "sushi/nano" || roles["default"] == "sushi/nano" {
				t.Errorf("local = %v, default = %v", roles["local"], roles["default"])
			}
		})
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
	m, err := config.Load("../../config/models.gateway.yaml", t.TempDir())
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

func TestRealWatchdogNamesAdvisorModelsByRole(t *testing.T) {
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
	for _, a := range readYAML(t, "../../config/watchdog.yml")["advisors"].([]any) {
		model, _ := a.(map[string]any)["model"].(string)
		if model == "" {
			continue
		}
		role, _, _ := strings.Cut(strings.TrimPrefix(model, "@"), ":")
		if !strings.HasPrefix(model, "@") || roles[role] == nil {
			t.Errorf("advisor %v: model %q must be @role naming a modelRoles entry; model ids live in models.yaml", a, model)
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
	origTTY := stdinIsTerminal
	stdinIsTerminal = func() bool { return true }
	t.Cleanup(func() { stdinIsTerminal = origTTY })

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
	if got := prepare(t, ctx, Launch{Mode: Prompted, Args: []string{"-p", "hi"}}); !slices.Equal(got, []string{bin, "--approval-mode=yolo", "-p", "hi"}) {
		t.Errorf("non-interactive -p argv = %v", got)
	}
	if got := prepare(t, ctx, Launch{Mode: Prompted, Args: []string{"--mode", "rpc", "--no-ui"}}); !slices.Equal(got, []string{bin, "--approval-mode=yolo", "--mode", "rpc", "--no-ui"}) {
		t.Errorf("non-interactive rpc argv = %v", got)
	}
	if got := prepare(t, ctx, Launch{Mode: Prompted, Args: []string{"-p", "--approval-mode=ask", "hi"}}); !slices.Equal(got, []string{bin, "-p", "--approval-mode=ask", "hi"}) {
		t.Errorf("non-interactive explicit approval mode overridden: %v", got)
	}
	stdinIsTerminal = func() bool { return false }
	if got := prepare(t, ctx, Launch{Mode: Prompted, Args: []string{"hi"}}); !slices.Equal(got, []string{bin, "--approval-mode=yolo", "hi"}) {
		t.Errorf("piped-stdin argv = %v", got)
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
		filepath.Join(ctx.Sys.Home, ".omp", "agent", "config.yml"), filepath.Join(ctx.Sys.Home, ".omp", "agent", "paddock"),
		ompNatives(ctx.State)} {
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

func TestOmpSyncRendersCostProgram(t *testing.T) {
	m := gateway()
	m.Raw["routing"] = map[string]any{"agents": []any{"task"}, "classifier": "@router", "floor": 0.7,
		"tiers": map[string]any{"routine": []any{"small"}, "standard": []any{"big"}},
		"fixed": map[string]any{"reviewer": []any{"big", "small"}}}
	ctx := fixture(t, m)
	write(t, filepath.Join(ctx.Root, "rules", "engineering.md"), "RULE-A\n", 0o644)
	d := (omp{}).Home(ctx)
	write(t, filepath.Join(d, "config.yml"), "tools:\n  artifactSpillThreshold: 50\nbashInterceptor:\n  enabled: true\n", 0o644)
	if err := (omp{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := readYAML(t, filepath.Join(d, "config.yml"))
	tools := cfg["tools"].(map[string]any)
	if tools["artifactHeadBytes"] != 4 || tools["artifactTailBytes"] != 4 || tools["artifactSpillThreshold"] != 8 || tools["outputMaxColumns"] != 256 {
		t.Errorf("tools = %v", tools)
	}
	if cfg["bashInterceptor"].(map[string]any)["enabled"] != false || cfg["find"].(map[string]any)["enabled"] != "on" ||
		cfg["mcp"].(map[string]any)["evalNamespaces"] != true {
		t.Errorf("owned keys: %v %v %v", cfg["bashInterceptor"], cfg["find"], cfg["mcp"])
	}
	over := cfg["task"].(map[string]any)["agentCompactionThresholdOverrides"].(map[string]any)
	if len(over) != 11 || over["sonic"] != 200000 || over["poteto-agent"] != 200000 {
		t.Errorf("compaction overrides = %v", over)
	}
	if len(cfg["skills"].(map[string]any)["manualSkills"].([]any)) != 8 {
		t.Errorf("manualSkills = %v", cfg["skills"])
	}
	agents, _ := os.ReadFile(filepath.Join(d, "AGENTS.md"))
	if strings.Contains(string(agents), "STYLE-BODY") || !strings.Contains(string(agents), "RULE-A") {
		t.Errorf("AGENTS.md = %q", agents)
	}
	raw, err := os.ReadFile(filepath.Join(ctx.State, "cost", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cost struct {
		SHA           string
		Retired       []string
		Interventions []struct {
			ID      string
			Kind    string
			Version string
			Config  map[string]any
		}
	}
	if err := json.Unmarshal(raw, &cost); err != nil {
		t.Fatal(err)
	}
	var ids []string
	versions := map[string]string{}
	for _, iv := range cost.Interventions {
		ids = append(ids, iv.ID)
		versions[iv.ID] = iv.Version
		if iv.ID == "role.task/1" && iv.Config["model"] != "gw/small" {
			t.Errorf("role.task = %v", iv.Config)
		}
		if iv.ID == "guard.cap/1" && (iv.Config["tools.artifactSpillThreshold"] != 8.0 || iv.Config["tools.artifactHeadBytes"] != 4.0 || iv.Config["tools.outputMaxColumns"] != 256.0) {
			t.Errorf("guard.cap = %v", iv.Config)
		}
		if iv.ID == "swarm/1" && iv.Kind != "route" {
			t.Errorf("swarm/1 kind = %q, want route", iv.Kind)
		}
	}
	want := []string{"guard.cap/1", "guard.block/1", "guard.reduce/1", "guard.brief/1", "route/1", "swarm/1",
		"compaction.subagent/1", "mcp.eval/1", "role.task/1", "context.dedupe/1"}
	if !slices.Equal(ids, want) {
		t.Errorf("interventions = %v, want %v", ids, want)
	}
	if !slices.Equal(cost.Retired, []string{"guard.digest/1"}) {
		t.Errorf("retired = %v, want [guard.digest/1]", cost.Retired)
	}
	if versions["swarm/1"] != versions["route/1"] {
		t.Errorf("swarm/1 version = %q, want route/1 version %q", versions["swarm/1"], versions["route/1"])
	}
	sum := sha256.Sum256([]byte(`{"model":"gw/small"}`))
	if got, want := versions["role.task/1"], hex.EncodeToString(sum[:])[:12]; got != want {
		t.Errorf("role.task version = %q, want the first 12 hex of sha256 of its config, %q", got, want)
	}
	seen := map[string]string{}
	for id, v := range versions {
		if len(v) != 12 || strings.Trim(v, "0123456789abcdef") != "" {
			t.Errorf("%s version = %q, want 12 hex", id, v)
		}
		if other, dup := seen[v]; dup && !(id == "swarm/1" && other == "route/1" || id == "route/1" && other == "swarm/1") {
			t.Errorf("%s and %s share version %s", id, other, v)
		}
		seen[v] = id
	}

	routeCfg, err := os.ReadFile(filepath.Join(d, ompRouteJSON))
	if err != nil {
		t.Fatal(err)
	}
	wantRoute := `{"intervention":"route/1","agents":["task"],"classifier":"gw/big","floor":0.7,"timeout_ms":4000,` +
		`"order":["routine","standard"],"tiers":{"routine":["gw/small"],"standard":["gw/big"]},` +
		`"fixed":{"reviewer":["gw/big","gw/small"]},"version":"` + versions["route/1"] + `","paddock":`
	if !strings.Contains(string(routeCfg), wantRoute) {
		t.Errorf("route.json = %q, want prefix %s", routeCfg, wantRoute)
	}
	guardCfg, err := os.ReadFile(filepath.Join(d, ompGuardJSON))
	if err != nil {
		t.Fatal(err)
	}
	wantGuard := `{"block":{"intervention":"guard.block/1","version":"` + versions["guard.block/1"] + `","enabled":true},` +
		`"reduce":{"intervention":"guard.reduce/1","version":"` + versions["guard.reduce/1"] + `","enabled":true},` +
		`"brief":{"intervention":"guard.brief/1","version":"` + versions["guard.brief/1"] + `","agents":["sonic"]}}`
	if strings.TrimSpace(string(guardCfg)) != wantGuard {
		t.Errorf("guard.json = %q, want %s", guardCfg, wantGuard)
	}
	for _, rel := range []string{ompReloadFile, ompGuardExt, ompGuardImpl, ompRouteExt, ompRouteImpl} {
		b, err := os.ReadFile(filepath.Join(d, rel))
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		if strings.Contains(string(b), "__GUARD__") || strings.Contains(string(b), "__ROUTING__") || strings.Contains(string(b), "__PADDOCK__") {
			t.Errorf("%s has unreplaced placeholder", rel)
		}
	}
}

func TestExtVersionChangesWhenOnlyImplSourceChanges(t *testing.T) {
	r := config.Routing{Intervention: "route/1", Agents: []string{"task"}, Order: []string{"routine"}, Tiers: map[string][]string{"routine": {"gw/small"}}}
	base := RouteVersion(r)
	if want := extVersion(r, ompRouteTS, ompReloadTS, route.Prompt); base != want {
		t.Fatalf("RouteVersion = %q, want %q", base, want)
	}
	if base == extVersion(r, ompRouteTS+"\n// tweak\n", ompReloadTS, route.Prompt) {
		t.Fatal("route version stayed identical after paddock-route.ts changed")
	}
	if base == extVersion(r, ompRouteTS, ompReloadTS+"\n// tweak\n", route.Prompt) {
		t.Fatal("route version stayed identical after paddock-reload.ts changed")
	}
	if base == extVersion(r, ompRouteTS, ompReloadTS, route.Prompt+"\n") {
		t.Fatal("route version stayed identical after route.Prompt changed")
	}
	gBase := ompGuardConfigFor(ompGuardTS, ompReloadTS)
	gImpl := ompGuardConfigFor(ompGuardTS+"\n// tweak\n", ompReloadTS)
	if gBase.Block.Version == gImpl.Block.Version || gBase.Reduce.Version == gImpl.Reduce.Version || gBase.Brief.Version == gImpl.Brief.Version {
		t.Fatalf("guard versions did not change when paddock-guard.ts changed: %+v vs %+v", gBase, gImpl)
	}
	gReload := ompGuardConfigFor(ompGuardTS, ompReloadTS+"\n// tweak\n")
	if gBase.Block.Version == gReload.Block.Version || gBase.Reduce.Version == gReload.Reduce.Version || gBase.Brief.Version == gReload.Brief.Version {
		t.Fatalf("guard versions did not change when paddock-reload.ts changed: %+v vs %+v", gBase, gReload)
	}
}

func TestOmpHotReloadLoadersAreByteStableAcrossSyncs(t *testing.T) {
	m1 := gateway()
	m1.Raw["routing"] = map[string]any{"agents": []any{"task"}, "classifier": "@router", "floor": 0.7,
		"tiers": map[string]any{"routine": []any{"small"}}}
	ctx := fixture(t, m1)
	d := (omp{}).Home(ctx)
	if err := (omp{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	guardLoader1, err := os.ReadFile(filepath.Join(d, ompGuardExt))
	if err != nil {
		t.Fatal(err)
	}
	routeLoader1, err := os.ReadFile(filepath.Join(d, ompRouteExt))
	if err != nil {
		t.Fatal(err)
	}
	routeCfg1, err := os.ReadFile(filepath.Join(d, ompRouteJSON))
	if err != nil {
		t.Fatal(err)
	}

	// Sync again with a different routing config.
	m2 := gateway()
	m2.Raw["routing"] = map[string]any{"agents": []any{"task"}, "classifier": "@router", "floor": 0.85,
		"tiers": map[string]any{"routine": []any{"small"}, "standard": []any{"big"}}}
	ctx.Models = m2
	if err := (omp{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	guardLoader2, _ := os.ReadFile(filepath.Join(d, ompGuardExt))
	routeLoader2, _ := os.ReadFile(filepath.Join(d, ompRouteExt))
	routeCfg2, _ := os.ReadFile(filepath.Join(d, ompRouteJSON))

	if string(guardLoader1) != string(guardLoader2) {
		t.Error("guard loader bytes changed across syncs")
	}
	if string(routeLoader1) != string(routeLoader2) {
		t.Error("route loader bytes changed across syncs")
	}
	if string(routeCfg1) == string(routeCfg2) {
		t.Error("route.json did not update when routing config changed")
	}
}

func TestRouteVersionFollowsTheFixedArms(t *testing.T) {
	base := config.Routing{Intervention: "route/1", Agents: []string{"task"}}
	a := base
	a.Fixed = map[string][]string{"reviewer": {"gw/a", "gw/b"}}
	b := base
	b.Fixed = map[string][]string{"reviewer": {"gw/a", "gw/c"}}
	if costVersion(base) == costVersion(a) || costVersion(a) == costVersion(b) {
		t.Fatalf("versions %s %s %s: fixed arms must change the version", costVersion(base), costVersion(a), costVersion(b))
	}
}

func TestCostVersionNamesTheConfig(t *testing.T) {
	a := costVersion(map[string]any{"head": 4, "tail": 4})
	if b := costVersion(map[string]any{"tail": 4, "head": 4}); a != b {
		t.Errorf("key order changed the version: %s vs %s", a, b)
	}
	if b := costVersion(map[string]any{"head": 4, "tail": 8}); a == b {
		t.Errorf("a changed value kept version %s", a)
	}
}

func TestMainABPicksOneModelAndRecordsIt(t *testing.T) {
	m := gateway()
	m.Raw["main_ab"] = []any{"big", "rev"}
	ctx := fixture(t, m)
	old := pickArm
	defer func() { pickArm = old }()
	pickArm = func(n int) int { return 1 }
	p, err := Prepare(ctx, omp{}, Launch{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Argv[1] != "--model" || p.Argv[2] != "gw/rev" {
		t.Fatalf("argv = %v", p.Argv)
	}
	var d map[string]any
	if err := json.Unmarshal([]byte(p.Env[MainDecisionEnv]), &d); err != nil {
		t.Fatal(err)
	}
	if d["kind"] != "main.model" || d["intervention"] != "main.model/1" || d["variant"] != "gw/rev" || len(d["id"].(string)) != 16 ||
		d["version"] != costVersion(mainModelConfig([]string{"gw/big", "gw/rev"})) {
		t.Errorf("decision = %v", d)
	}
	if err := (omp{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	cfgRaw, err := os.ReadFile(filepath.Join(ctx.State, "cost", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var registered struct {
		Interventions []struct{ ID, Kind, Version string }
	}
	if err := json.Unmarshal(cfgRaw, &registered); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, iv := range registered.Interventions {
		if iv.ID == "main.model/1" {
			found = true
			if iv.Version != d["version"] || iv.Kind != "main.model" {
				t.Errorf("config.json main.model = %+v, decision version %v", iv, d["version"])
			}
		}
	}
	if !found {
		t.Errorf("main.model/1 not registered in config.json: %s", cfgRaw)
	}
	for _, args := range [][]string{{"--model", "gw/big"}, {"-m", "gw/big"}, {"--model=gw/big"}, {"--resume", "abc"}, {"--resume=abc"}, {"-r", "abc"}, {"--continue"}, {"-c"}, {"--restore", "abc"}, {"--restore=abc"}} {
		p, err = Prepare(ctx, omp{}, Launch{Args: args})
		if err != nil {
			t.Fatal(err)
		}
		if _, set := p.Env[MainDecisionEnv]; set || !slices.Equal(p.Argv[len(p.Argv)-len(args):], args) || slices.Contains(p.Argv, "gw/rev") {
			t.Errorf("%v: A/B must stay off, got argv %v, decision %q", args, p.Argv, p.Env[MainDecisionEnv])
		}
	}
}

func TestOmpJava(t *testing.T) {
	for _, c := range []struct {
		name, have, found, home, path string
	}{
		{name: "keeps JAVA_HOME", have: "/mine", found: "/jdk21", home: "/mine", path: "/usr/bin"},
		{name: "sets the probed JDK", found: "/jdk21", home: "/jdk21", path: "/jdk21/bin:/usr/bin"},
		{name: "no JDK", path: "/usr/bin"},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := sys.Env{"PATH": "/usr/bin"}
			if c.have != "" {
				env["JAVA_HOME"] = c.have
			}
			ompJava(env, func() string { return c.found })
			if env["JAVA_HOME"] != c.home || env["PATH"] != c.path {
				t.Fatalf("JAVA_HOME=%q PATH=%q", env["JAVA_HOME"], env["PATH"])
			}
		})
	}
}

func TestFindNixJDK21(t *testing.T) {
	store := t.TempDir()
	for _, name := range []string{"aaaa-temurin-bin-21.0.12", "bbbb-temurin-bin-21.0.13.1", "cccc-temurin-bin-21.0.13.1.drv"} {
		if strings.HasSuffix(name, ".drv") {
			if err := os.WriteFile(filepath.Join(store, name), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		bin := filepath.Join(store, name, "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "java"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got := findNixJDK21(store, sys.New(sys.Env{}))
	want := filepath.Join(store, "bbbb-temurin-bin-21.0.13.1")
	if got != want {
		t.Fatalf("findNixJDK21 = %q, want %q", got, want)
	}
}
