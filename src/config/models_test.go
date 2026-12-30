package config

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Quentin-M/paddock/sys"
)

const models = `provider: gw
models:
  big: {api: anthropic, context: 1000000}
  rev: {context: 500000}
  small:
roles: {default: big, review: rev, fast: small, empty: ""}
overrides:
  omp: {fast: "small:low", advisor: "big:medium", slow: "big:high"}
`

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixture: a models file and a managed-settings dir split the way the real one is.
func fixture(t *testing.T) fixtureDirs {
	t.Helper()
	d := t.TempDir()
	write(t, filepath.Join(d, "models.yaml"), models)
	ms := filepath.Join(d, "managed")
	write(t, filepath.Join(ms, "00-env.json"), `{"env": {"ANTHROPIC_BASE_URL": "https://old.example", "X": "1"}}`)
	write(t, filepath.Join(ms, "05-auth.json"), `{"apiKeyHelper": "/usr/bin/gw-key"}`)
	write(t, filepath.Join(ms, "10-env.json"), `{"env": {"ANTHROPIC_BASE_URL": "https://gw.example/"}, "permissions": {"allow": []}}`)
	write(t, filepath.Join(ms, "README"), "not json")
	return fixtureDirs{models: filepath.Join(d, "models.yaml"), managed: ms}
}

type fixtureDirs struct{ models, managed string }

func load(t *testing.T, f fixtureDirs) *Models {
	t.Helper()
	c, err := Load(f.models, f.managed)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestGatewayFromManagedSettings(t *testing.T) {
	f := fixture(t)
	c := load(t, f)
	g := c.Gateway
	if g.URL != "https://gw.example" || g.Env["ANTHROPIC_BASE_URL"] != "https://gw.example" {
		t.Errorf("gateway = %+v", g)
	}
	if g.KeyCmd != "/usr/bin/gw-key" {
		t.Errorf("key = %q", g.KeyCmd)
	}
	if want := filepath.Join(f.managed, "00-env.json") + ", " + filepath.Join(f.managed, "05-auth.json") + ", " +
		filepath.Join(f.managed, "10-env.json"); g.Source != want {
		t.Errorf("source = %q", g.Source)
	}
	if c.OpenAIURL() != "https://gw.example/v1" {
		t.Errorf("openai = %q", c.OpenAIURL())
	}
}

func TestGatewayBlockBeatsManagedSettings(t *testing.T) {
	f := fixture(t)
	write(t, f.models, "gateway:\n  url: https://block.example/\n  key_cmd: block-key\n  env: {LITELLM_URL: https://mint.example}\n"+models)
	c := load(t, f)
	g := c.Gateway
	if g.URL != "https://block.example" || g.KeyCmd != "block-key" || g.Source != f.models {
		t.Errorf("%+v", g)
	}
	want := map[string]string{"ANTHROPIC_BASE_URL": "https://block.example", "LITELLM_URL": "https://mint.example"}
	if !maps.Equal(g.Env, want) {
		t.Errorf("env = %v", g.Env)
	}
	if got := g.Hosts(); len(got) != 2 {
		t.Errorf("hosts = %v", got)
	}
}

func TestNoGateway(t *testing.T) {
	f := fixture(t)
	f.managed = t.TempDir()
	c := load(t, f)
	if c.Gateway.URL != "" || c.Gateway.KeyCmd != "" || c.OpenAIURL() != "" {
		t.Errorf("%+v", c)
	}
}

func TestBadManagedSettings(t *testing.T) {
	f := fixture(t)
	write(t, filepath.Join(f.managed, "20-bad.json"), "{")
	if _, err := Load(f.models, f.managed); err == nil {
		t.Fatal("bad json accepted")
	}
}

const (
	realCatalog        = "../../config/models.yaml"
	realGatewayCatalog = "../../config/models.gateway.yaml"
)

// The repo's catalog, whatever models it names today: every role of every agent lands on a model
// the catalog defines, omp's behind the gateway provider. TestResolution covers how roles resolve.
func TestRealCatalog(t *testing.T) {
	managed := t.TempDir()
	write(t, filepath.Join(managed, "a.json"), `{"env": {"ANTHROPIC_BASE_URL": "https://gw.example"}}`)
	c, err := Load(realGatewayCatalog, managed)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"default", "review", "fast", "smol", "advisor", "vision", "tiny", "slow"} {
		for _, agent := range []string{"claude"} {
			if id := c.RoleModel(agent, role); c.Attrs(id) == nil {
				t.Errorf("%s %s = %q, not in the catalog", agent, role, id)
			}
		}
		ref, ok := strings.CutPrefix(c.Resolve("omp", role), c.Provider()+"/")
		if id, _, _ := strings.Cut(ref, ":"); !ok || c.Attrs(id) == nil {
			t.Errorf("omp %s = %q, want %s/<a catalog model>", role, c.Resolve("omp", role), c.Provider())
		}
	}
}

// Without a gateway every role runs on Sonnet through the Claude login, slow on Opus, and the
// catalog holds nothing a Claude login can't serve.
func TestRealCatalogOnClaudeSubscription(t *testing.T) {
	c, err := Load(realCatalog, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"default", "review", "fast", "smol", "advisor", "vision", "tiny", "router", "slow"} {
		want := "claude-sonnet-5-6"
		if role == "slow" {
			want = "claude-opus-5-6"
		}
		if got := c.Resolve("omp", role); got != "anthropic/"+want {
			t.Errorf("omp %s = %s, want anthropic/%s", role, got, want)
		}
		if got := c.RoleModel("claude", role); got != want {
			t.Errorf("claude %s = %s, want %s", role, got, want)
		}
	}
	for _, m := range c.Models() {
		if c.subscription(m.ID) != "anthropic" {
			t.Errorf("%s is out of a Claude login's reach", m.ID)
		}
	}
}

func TestResolution(t *testing.T) {
	c := load(t, fixture(t))
	cases := [][3]string{
		{"omp", "default", "gw/big"}, {"omp", "review", "gw/rev"}, {"claude", "default", "big"},
		{"omp", "fast", "gw/small:low"}, {"omp", "advisor", "gw/big:medium"}, {"claude", "advisor", "big"}, {"omp", "slow", "gw/big:high"}, {"claude", "slow", "big"},
		{"claude", "fast", "small"}, {"omp", "unknown-role", "gw/big"}, {"omp", "empty", "gw/big"},
	}
	for _, cs := range cases {
		if got := c.Resolve(cs[0], cs[1]); got != cs[2] {
			t.Errorf("%v: %s", cs, got)
		}
	}
	if c.ResolveFlag("omp", "review") != "gw/rev" || c.ResolveFlag("omp", "some/id") != "some/id" {
		t.Fatal("ResolveFlag")
	}
	var ids []string
	for _, m := range c.Models() {
		ids = append(ids, m.ID)
	}
	if !reflect.DeepEqual(ids, []string{"big", "rev", "small"}) || len(c.Models()[2].Attrs) != 0 {
		t.Fatal(c.Models())
	}
	if got := c.RoleNames(); !reflect.DeepEqual(got, []string{"default", "review", "fast", "empty"}) {
		t.Fatal(got)
	}
}

func TestKeyValue(t *testing.T) {
	s := sys.New(sys.Env{"PATH": "/usr/bin:/bin", "HOME": t.TempDir()})
	if got := (&Models{Gateway: Gateway{KeyCmd: "echo '  k1 '"}}).KeyValue(s); got != "k1" {
		t.Fatal(got)
	}
	if got := (&Models{}).KeyValue(s); got != "" {
		t.Fatal(got)
	}
}

func TestRoutingQualifiesModels(t *testing.T) {
	d := t.TempDir()
	write(t, filepath.Join(d, "models.yaml"), models+`routing:
  agents: [task]
  classifier: "@fast"
  floor: 0.7
  tiers:
    routine: small
    standard: big
  fixed:
    reviewer: rev
`)
	c, err := Load(filepath.Join(d, "models.yaml"), filepath.Join(d, "none"))
	if err != nil {
		t.Fatal(err)
	}
	c.Gateway = Gateway{URL: "https://gw.example"}
	got, ok := c.Routing("omp")
	want := Routing{Intervention: "route/1", Agents: []string{"task"}, Classifier: "gw/small:low", Floor: 0.7, TimeoutMS: 4000,
		Order: []string{"routine", "standard"}, Tiers: map[string]string{"routine": "gw/small", "standard": "gw/big"},
		Fixed: map[string]string{"reviewer": "gw/rev"}}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("routing = %+v, %v; want %+v", got, ok, want)
	}
	c.Gateway = Gateway{}
	if _, ok := c.Routing("omp"); ok {
		t.Fatal("no gateway and no subscription model: nothing to route")
	}
}

func TestLocalProviderBesideTheGateway(t *testing.T) {
	d := t.TempDir()
	write(t, filepath.Join(d, "models.yaml"), `provider: gw
gateway: {url: https://gw.example}
providers:
  sushi: {url: http://127.0.0.1:12345/v1, api: openai-completions}
models:
  big: {}
  nano: {provider: sushi}
roles: {default: big, local: "nano:high"}
routing: {tiers: {routine: nano}}
`)
	c, err := Load(filepath.Join(d, "models.yaml"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ agent, role, want string }{
		{"omp", "default", "gw/big"},
		{"omp", "local", "sushi/nano:high"},
		{"claude", "local", "big"},
		{"codex", "local", "big"},
	} {
		if got := c.Resolve(tc.agent, tc.role); got != tc.want {
			t.Errorf("%s %s = %q, want %q", tc.agent, tc.role, got, tc.want)
		}
	}
	if r, _ := c.Routing("omp"); r.Tiers["routine"] != "sushi/nano" {
		t.Errorf("routine tier = %v", r.Tiers["routine"])
	}
}

func TestModelOnAnUnknownProviderFailsToLoad(t *testing.T) {
	d := t.TempDir()
	write(t, filepath.Join(d, "models.yaml"), "providers: {sushi: {url: http://127.0.0.1:12345/v1}}\nmodels:\n  nano: {provider: suhsi}\n")
	if _, err := Load(filepath.Join(d, "models.yaml"), ""); err == nil || !strings.Contains(err.Error(), `"suhsi"`) {
		t.Fatalf("err = %v, want the unknown provider named", err)
	}
}

func TestServeCommandFillsTheModelID(t *testing.T) {
	c := &Models{Raw: map[string]any{
		"providers": map[string]any{"sushi": map[string]any{"serve": "sushi serve --model ~/m/{id} --alias {id}"}, "bare": map[string]any{}},
		"models":    map[string]any{"nano": map[string]any{"provider": "sushi"}, "big": map[string]any{}, "odd": map[string]any{"provider": "bare"}},
		"roles":     map[string]any{"default": "big", "local": "nano:high"},
	}}
	for ref, want := range map[string]string{"local": "sushi serve --model ~/m/'nano' --alias 'nano'", "nano": "sushi serve --model ~/m/'nano' --alias 'nano'"} {
		if got, err := c.ServeCommand(ref); err != nil || got != want {
			t.Errorf("ServeCommand(%s) = %q, %v; want %q", ref, got, err, want)
		}
	}
	for ref, msg := range map[string]string{"default": "not a model on a local provider", "odd": "no serve command"} {
		if _, err := c.ServeCommand(ref); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("ServeCommand(%s) err = %v, want %q", ref, err, msg)
		}
	}
}

// The gateway catalog applies only where Claude Code's managed settings name a gateway, and a
// machine's own models.yaml beats the checkout's catalogs either way.
func TestCatalogFollowsTheManagedGateway(t *testing.T) {
	d := t.TempDir()
	root, home := filepath.Join(d, "root"), filepath.Join(d, "home")
	none, managed := filepath.Join(d, "none"), filepath.Join(d, "managed")
	write(t, filepath.Join(managed, "10-env.json"), `{"env": {"ANTHROPIC_BASE_URL": "https://gw.example"}}`)
	l := &Layers{Dirs: []string{root, home}}
	check := func(when, managed, want string) {
		t.Helper()
		if got := l.Catalog(managed); got != want {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}
	check("no catalog", managed, "")
	sub, gw := filepath.Join(root, "config/models.yaml"), filepath.Join(root, "config/models.gateway.yaml")
	write(t, sub, models)
	check("gateway without its catalog", managed, sub)
	write(t, gw, models)
	check("no gateway", none, sub)
	check("gateway", managed, gw)
	own := filepath.Join(home, "config/models.yaml")
	write(t, own, models)
	check("home models.yaml, no gateway", none, own)
	check("home models.yaml, gateway", managed, own)
}

func TestEveryGatewayRoleAndTierHasARetryFallback(t *testing.T) {
	c, err := Load(realGatewayCatalog, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	picks := map[string]string{}
	for role, id := range c.roles("omp") {
		picks["role "+role] = str(id)
	}
	routing := c.Map("routing")
	for _, block := range []string{"tiers", "fixed"} {
		m, _ := routing[block].(map[string]any)
		for name, id := range m {
			picks[block+" "+name] = str(id)
		}
	}
	if len(picks) < 10 {
		t.Fatalf("read only %d roles and tiers: %v", len(picks), picks)
	}
	for name, id := range picks {
		if c.LocalProvider(id) != "" {
			continue
		}
		base, _, _ := strings.Cut(id, ":")
		fb, _, _ := strings.Cut(str(c.Attrs(base)["retry_fallback"]), ":")
		if fb == "" || fb == base || c.Attrs(fb) == nil {
			t.Errorf("%s: %s has retry_fallback %q, want another catalog model", name, id, fb)
			continue
		}
		have := strList(c.Attrs(fb)["input"])
		for _, in := range strList(c.Attrs(base)["input"]) {
			if !slices.Contains(have, in) {
				t.Errorf("%s: %s takes %s input, its fallback %s does not", name, id, in, fb)
			}
		}
	}
}
