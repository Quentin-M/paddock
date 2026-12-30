package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/Quentin-M/paddock/fsx"
	"github.com/Quentin-M/paddock/sys"
)

// ManagedSettings is Claude Code's managed settings drop-in dir. Only its gateway is read.
const ManagedSettings = "/Library/Application Support/ClaudeCode/managed-settings.d"

// Models is models.yaml plus the gateway it is served through.
type Models struct {
	Raw     map[string]any
	Gateway Gateway
}

// Gateway is an Anthropic-style API root every agent goes through; a zero URL means each agent
// uses its own subscription login.
type Gateway struct {
	URL    string // no /v1, no trailing slash
	KeyCmd string // prints the key; "" for a keyless gateway
	// Env is what KeyCmd reads to pick its gateway. Claude Code hands managed env to its key
	// helper; omp runs it with the launch env, so every launch sets these.
	Env    map[string]string
	Source string // models.yaml, or the managed settings files it came from
}

// GatewayVars are the variables a launch sets from Gateway.Env and unsets otherwise.
var GatewayVars = []string{"ANTHROPIC_BASE_URL", "LITELLM_URL"}

// Load reads the catalog at path. The gateway is its `gateway:` block, else the one in the managed
// settings dir, else none.
func Load(path, managed string) (*Models, error) {
	raw, err := fsx.ReadYAML(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	m := &Models{Raw: raw}
	routing := m.Map("routing")
	for _, key := range []string{"tiers", "fixed"} {
		set, _ := routing[key].(map[string]any)
		for _, name := range fsx.Keys(set) {
			if _, ok := set[name].([]any); ok {
				return nil, fmt.Errorf("%s: routing.%s.%s: want one model id, not a list", path, key, name)
			}
		}
	}
	for _, ms := range m.Models() {
		if p := str(ms.Attrs["provider"]); p != "" && m.LocalProvider(ms.ID) == "" {
			return nil, fmt.Errorf("%s: model %s: provider %q is not in providers", path, ms.ID, p)
		}
	}
	if g, ok := raw["gateway"].(map[string]any); ok {
		m.Gateway = Gateway{URL: str(g["url"]), KeyCmd: str(g["key_cmd"]), Env: map[string]string{}, Source: path}
		if env, ok := g["env"].(map[string]any); ok {
			for k, v := range env {
				m.Gateway.Env[k] = str(v)
			}
		}
	} else if m.Gateway, err = managedGateway(managed); err != nil {
		return nil, err
	}
	m.Gateway.URL = strings.TrimRight(m.Gateway.URL, "/")
	if m.Gateway.URL == "" {
		m.Gateway = Gateway{}
		return m, nil
	}
	if _, err := url.ParseRequestURI(m.Gateway.URL); err != nil {
		return nil, fmt.Errorf("%s: gateway url: %w", m.Gateway.Source, err)
	}
	m.Gateway.Env["ANTHROPIC_BASE_URL"] = m.Gateway.URL
	return m, nil
}

// managedGateway merges dir/*.json in filename order, later files winning: ANTHROPIC_BASE_URL and
// LITELLM_URL from `env`, and `apiKeyHelper`. Every other managed setting is Claude Code's own.
func managedGateway(dir string) (Gateway, error) {
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	g := Gateway{Env: map[string]string{}}
	var from []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return g, err
		}
		var s struct {
			Env          map[string]string `json:"env"`
			APIKeyHelper string            `json:"apiKeyHelper"`
		}
		if err := json.Unmarshal(b, &s); err != nil {
			return g, fmt.Errorf("%s: %w", f, err)
		}
		used := false
		if v := s.Env["ANTHROPIC_BASE_URL"]; v != "" {
			g.URL, used = v, true
		}
		if v := s.Env["LITELLM_URL"]; v != "" {
			g.Env["LITELLM_URL"], used = v, true
		}
		if s.APIKeyHelper != "" {
			g.KeyCmd, used = s.APIKeyHelper, true
		}
		if used {
			from = append(from, f)
		}
	}
	g.Source = strings.Join(from, ", ")
	return g, nil
}

// Hosts are the gateway's hosts: its own and any URL its key command reads.
func (g Gateway) Hosts() []string {
	var out []string
	for _, v := range g.Env {
		if u, err := url.Parse(v); err == nil && u.Hostname() != "" {
			out = append(out, u.Hostname())
		}
	}
	return out
}

func str(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// Str is a top-level field as a string, "" when unset.
func (c *Models) Str(key string) string { return str(c.Raw[key]) }

func (c *Models) Map(key string) map[string]any {
	m, _ := c.Raw[key].(map[string]any)
	return m
}

func (c *Models) Provider() string { return c.Str("provider") }

// OpenAIURL is the gateway's OpenAI-style base, "" without a gateway.
func (c *Models) OpenAIURL() string {
	if c.Gateway.URL == "" {
		return ""
	}
	return c.Gateway.URL + "/v1"
}

// roles is `roles` with `overrides[agent]` on top.
func (c *Models) roles(agent string) map[string]any {
	over, _ := c.Map("overrides")[agent].(map[string]any)
	roles := c.Map("roles")
	if roles == nil {
		roles = map[string]any{}
	}
	if over == nil {
		return roles
	}
	return fsx.Merge(roles, over)
}

// RoleNames lists `roles` keys in yaml order.
func (c *Models) RoleNames() []string { return fsx.Keys(c.Map("roles")) }

// RoleModel is the model id for role. A model out of the agent's reach yields to its catalog
// `fallback` (thinking suffix kept), else to the default role, as does an unset or empty role.
func (c *Models) RoleModel(agent, role string) string {
	roles := c.roles(agent)
	v := str(roles[role])
	if v != "" && c.serves(agent, v) {
		return v
	}
	base, think, _ := strings.Cut(v, ":")
	if fb := str(c.Attrs(base)["fallback"]); fb != "" && c.serves(agent, fb) {
		if think != "" {
			return fb + ":" + think
		}
		return fb
	}
	return str(roles["default"])
}

// OmpFallbackChains is omp's retry.fallbackChains: each model with a `retry_fallback`, to the
// model that takes over while its requests fail.
func (c *Models) OmpFallbackChains() map[string]any {
	chains := fsx.OMap()
	for _, m := range c.Models() {
		if fb := str(m.Attrs["retry_fallback"]); fb != "" && c.serves("omp", m.ID) && c.serves("omp", fb) {
			fsx.Put(chains, c.Ref("omp", m.ID), []any{c.Ref("omp", fb)})
		}
	}
	return chains
}

// serves reports whether agent reaches id: a model on a local provider only through omp; otherwise
// any model through the gateway; without one, only a model whose `subscription` login the agent speaks.
func (c *Models) serves(agent, id string) bool {
	if c.LocalProvider(id) != "" {
		return agent == "omp"
	}
	if c.Gateway.URL != "" {
		return true
	}
	switch sub := c.subscription(id); agent {
	case "omp":
		return sub != ""
	case "claude":
		return sub == "anthropic"
	}
	return true
}

// LocalProvider is the `providers` entry serving id on this machine, "" when the gateway or a
// subscription does.
func (c *Models) LocalProvider(id string) string {
	base, _, _ := strings.Cut(id, ":")
	p := str(c.Attrs(base)["provider"])
	if _, ok := c.Map("providers")[p]; !ok {
		return ""
	}
	return p
}

// ServeCommand is the shell command that serves ref, a role or a model id, on its local provider:
// the provider's `serve` with each {id} replaced by the quoted model id.
func (c *Models) ServeCommand(ref string) (string, error) {
	id := ref
	if _, ok := c.roles("omp")[ref]; ok {
		id, _, _ = strings.Cut(c.RoleModel("omp", ref), ":")
	}
	p := c.LocalProvider(id)
	if p == "" {
		return "", fmt.Errorf("%s is not a model on a local provider", ref)
	}
	prov, _ := c.Map("providers")[p].(map[string]any)
	tmpl := str(prov["serve"])
	if tmpl == "" {
		return "", fmt.Errorf("provider %s has no serve command", p)
	}
	return strings.ReplaceAll(tmpl, "{id}", fsx.ShellQuote(id)), nil
}

// subscription is the subscription provider serving id, "" when only the gateway does.
func (c *Models) subscription(id string) string {
	base, _, _ := strings.Cut(id, ":")
	return str(c.Attrs(base)["subscription"])
}

// Ref names id the way agent expects: omp `provider/id`, with the model's local provider, else the
// gateway provider or, without a gateway, the subscription one; everything else the bare id.
func (c *Models) Ref(agent, id string) string {
	if agent != "omp" {
		return id
	}
	if p := c.LocalProvider(id); p != "" {
		return p + "/" + id
	}
	if c.Gateway.URL != "" {
		return c.Provider() + "/" + id
	}
	if sub := c.subscription(id); sub != "" {
		return sub + "/" + id
	}
	return id
}

// Resolve is the agent's reference for role.
func (c *Models) Resolve(agent, role string) string {
	return c.Ref(agent, c.RoleModel(agent, role))
}

// ResolveFlag maps a --model value: a known role resolves, anything else passes through as an id.
func (c *Models) ResolveFlag(agent, v string) string {
	if _, ok := c.roles(agent)[v]; ok {
		return c.Resolve(agent, v)
	}
	return v
}

// ModelSpec is one entry of `models`.
type ModelSpec struct {
	ID    string
	Attrs map[string]any
}

// Models lists `models` in yaml order; a null entry has empty Attrs.
func (c *Models) Models() []ModelSpec {
	models := c.Map("models")
	out := make([]ModelSpec, 0, len(models))
	for _, id := range fsx.Keys(models) {
		attrs, _ := models[id].(map[string]any)
		if attrs == nil {
			attrs = map[string]any{}
		}
		out = append(out, ModelSpec{ID: id, Attrs: attrs})
	}
	return out
}

// Attrs is the catalog entry for id, nil when unknown.
func (c *Models) Attrs(id string) map[string]any {
	m, _ := c.Map("models")[id].(map[string]any)
	return m
}

// KeyValue is the gateway key: KeyCmd's trimmed stdout, "" without one.
func (c *Models) KeyValue(s *sys.Sys) string {
	if c.Gateway.KeyCmd == "" {
		return ""
	}
	return s.Shell(c.Gateway.KeyCmd)
}

// Routing is the `routing:` block with every model qualified for one agent.
type Routing struct {
	Intervention string            `json:"intervention"`
	Agents       []string          `json:"agents"`
	Classifier   string            `json:"classifier"`
	Floor        float64           `json:"floor"`
	TimeoutMS    int               `json:"timeout_ms"`
	Order        []string          `json:"order"`
	Tiers        map[string]string `json:"tiers"`
	// Fixed maps an agent kind outside Agents to the model its spawns run on, no classifier.
	Fixed map[string]string `json:"fixed,omitempty"`
}

const (
	routeIntervention = "route/1"
	routeTimeoutMS    = 4000
)

// Routing is the routing block for agent, ok false when unset or when the agent reaches no tier or fixed model.
func (c *Models) Routing(agent string) (Routing, bool) {
	raw := c.Map("routing")
	if raw == nil {
		return Routing{}, false
	}
	r := Routing{Intervention: routeIntervention, Agents: strList(raw["agents"]), Classifier: c.classifierRef(agent, str(raw["classifier"])),
		TimeoutMS: routeTimeoutMS, Tiers: map[string]string{}}
	switch f := raw["floor"].(type) {
	case float64:
		r.Floor = f
	case int:
		r.Floor = float64(f)
	}
	tiers, _ := raw["tiers"].(map[string]any)
	for _, tier := range fsx.Keys(tiers) {
		if id, _ := tiers[tier].(string); id != "" && c.serves(agent, id) {
			r.Order = append(r.Order, tier)
			r.Tiers[tier] = c.Ref(agent, id)
		}
	}
	fixed, _ := raw["fixed"].(map[string]any)
	for _, kind := range fsx.Keys(fixed) {
		if id, _ := fixed[kind].(string); id != "" && c.serves(agent, id) {
			if r.Fixed == nil {
				r.Fixed = map[string]string{}
			}
			r.Fixed[kind] = c.Ref(agent, id)
		}
	}
	return r, len(r.Order) > 0 || len(r.Fixed) > 0
}

// classifierRef qualifies routing.classifier, a model id or "@role", so a role switch reaches running
// sessions through the hot-reloaded route.json rather than omp's role table read at launch.
func (c *Models) classifierRef(agent, ref string) string {
	if role, ok := strings.CutPrefix(ref, "@"); ok {
		ref = c.RoleModel(agent, role)
	}
	if ref == "" {
		return ""
	}
	return c.Ref(agent, ref)
}

func strList(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, str(e))
	}
	return out
}
