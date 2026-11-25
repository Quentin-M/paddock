package config

import (
	"maps"
	"os"
	"path/filepath"
	"reflect"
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
  codex: {default: rev}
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

const realCatalog = "../../config/models.yaml"

func TestRealCatalog(t *testing.T) {
	managed := t.TempDir()
	write(t, filepath.Join(managed, "a.json"), `{"env": {"ANTHROPIC_BASE_URL": "https://gw.example"}}`)
	c, err := Load(realCatalog, managed)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"default": "claude-opus-5-5", "review": "gpt-6.1-sol", "fast": "claude-sonnet-5-5",
		"vision": "gpt-6.1-terra", "tiny": "gpt-6-luna"}
	for role, id := range want {
		if got := c.RoleModel("claude", role); got != id {
			t.Errorf("%s = %s, want %s", role, got, id)
		}
		if c.Attrs(id) == nil {
			t.Errorf("%s missing from the catalog", id)
		}
	}
	omp := map[string]string{"default": "claude-opus-5-5", "fast": "claude-sonnet-5-5",
		"smol": "deepseek-v4.1-flash-1017:low", "tiny": "deepseek-v4.1-flash-1017",
		"slow": "claude-opus-5-5:high", "advisor": "gpt-6.1-sol:high", "review": "gpt-6.1-sol"}
	for role, ref := range omp {
		if got := c.Resolve("omp", role); got != c.Provider()+"/"+ref {
			t.Errorf("omp %s = %s, want %s/%s", role, got, c.Provider(), ref)
		}
	}
	if c.RoleModel("codex", "default") != "gpt-6.1-sol" {
		t.Error("codex override")
	}
}

// On subscription logins every role must land on a provider that harness can sign in to.
func TestRealCatalogOnSubscriptions(t *testing.T) {
	c, err := Load(realCatalog, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"default", "review", "fast", "smol", "advisor", "vision", "tiny", "slow"} {
		if got := c.Resolve("omp", role); !strings.HasPrefix(got, "anthropic/") && !strings.HasPrefix(got, "openai-codex/") {
			t.Errorf("omp %s = %s, want an anthropic/ or openai-codex/ ref", role, got)
		}
		if got := c.RoleModel("claude", role); c.subscription(got) != "anthropic" {
			t.Errorf("claude %s = %s, which no claude login serves", role, got)
		}
		if got := c.RoleModel("codex", role); c.subscription(got) != "openai-codex" {
			t.Errorf("codex %s = %s, which no codex login serves", role, got)
		}
	}
}

func TestResolution(t *testing.T) {
	c := load(t, fixture(t))
	cases := [][3]string{
		{"omp", "default", "gw/big"}, {"omp", "review", "gw/rev"}, {"claude", "default", "big"},
		{"codex", "default", "rev"},
		{"omp", "fast", "gw/small:low"}, {"omp", "advisor", "gw/big:medium"}, {"claude", "advisor", "big"}, {"omp", "slow", "gw/big:high"}, {"claude", "slow", "big"},
		{"codex", "advisor", "rev"}, {"claude", "fast", "small"}, {"omp", "unknown-role", "gw/big"}, {"omp", "empty", "gw/big"},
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
