package agents

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/fsx"
)

// ompOwned are the config.yml keys the cost program owns: config/omp.yml sets them and omp's
// /settings edits to them do not survive a sync.
var ompOwned = [][]string{
	{"mcp", "evalNamespaces"},
	{"tools", "artifactHeadBytes"},
	{"tools", "artifactTailBytes"},
	{"tools", "artifactSpillThreshold"},
	{"bashInterceptor", "enabled"},
	{"find", "enabled"},
	{"skills", "manualSkills"},
	{"task", "agentCompactionThresholdOverrides"},
	{"tools", "outputMaxColumns"},
}

func dig(m map[string]any, path ...string) (any, bool) {
	var v any = m
	for _, k := range path {
		mm, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = mm[k]; !ok {
			return nil, false
		}
	}
	return v, true
}

func setPath(m map[string]any, path []string, v any) {
	for _, k := range path[:len(path)-1] {
		next, ok := m[k].(map[string]any)
		if !ok {
			next = fsx.OMap()
			fsx.Put(m, k, next)
		}
		m = next
	}
	fsx.Put(m, path[len(path)-1], v)
}

// forceOwned sets every ompOwned key the layer's omp.yml defines over whatever omp saved.
func forceOwned(cfg, base map[string]any) {
	for _, p := range ompOwned {
		if v, ok := dig(base, p...); ok {
			setPath(cfg, p, v)
		}
	}
}

// costVersion names a config: the first 12 hex digits of the SHA-256 of its canonical JSON, with
// the version field empty. Every decision an intervention writes carries it, so the ledger tells
// which config made it.
func costVersion(c any) string {
	b, err := json.Marshal(c)
	if err != nil {
		panic(err)
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		panic(err)
	}
	canon, _ := json.Marshal(v)
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])[:12]
}

type guardDigest struct {
	Intervention string   `json:"intervention"`
	Version      string   `json:"version"`
	Role         string   `json:"role"`
	Share        float64  `json:"share"`
	MinBytes     int      `json:"min_bytes"`
	MainOnly     bool     `json:"main_only"`
	TimeoutMS    int      `json:"timeout_ms"`
	Tools        []string `json:"tools"`
}

type guardSwitch struct {
	Intervention string `json:"intervention"`
	Version      string `json:"version"`
	Enabled      bool   `json:"enabled"`
}

type guardBrief struct {
	Intervention string   `json:"intervention"`
	Version      string   `json:"version"`
	Agents       []string `json:"agents"`
}

// GuardConfig is what paddock-guard.ts reads.
type GuardConfig struct {
	Block  guardSwitch `json:"block"`
	Reduce guardSwitch `json:"reduce"`
	Digest guardDigest `json:"digest"`
	Brief  guardBrief  `json:"brief"`
}

func ompGuardConfig(cfg map[string]any) GuardConfig {
	minBytes := 8192
	if v, ok := dig(cfg, "tools", "artifactSpillThreshold"); ok {
		if kb, ok := number(v); ok {
			minBytes = int(kb * 1024)
		}
	}
	g := GuardConfig{
		Block:  guardSwitch{Intervention: "guard.block/1", Enabled: true},
		Reduce: guardSwitch{Intervention: "guard.reduce/1", Enabled: true},
		Digest: guardDigest{Intervention: "guard.digest/1", Role: "@digest", Share: 0.5, MinBytes: minBytes, MainOnly: true, TimeoutMS: 8000, Tools: []string{"bash"}},
		Brief:  guardBrief{Intervention: "guard.brief/1", Agents: []string{"sonic"}},
	}
	g.Block.Version = costVersion(g.Block)
	g.Reduce.Version = costVersion(g.Reduce)
	g.Digest.Version = costVersion(g.Digest)
	g.Brief.Version = costVersion(g.Brief)
	return g
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

//go:embed omp/paddock-guard.ts
var ompGuardTS string

const ompGuardExt = "extensions/paddock-guard.ts"

func ompGuardExtension(ctx *Ctx, g GuardConfig) []byte {
	self, _ := json.Marshal(ctx.Self())
	cfg, _ := json.Marshal(g)
	return []byte(strings.NewReplacer("__PADDOCK__", string(self), "__GUARD__", string(cfg)).Replace(ompGuardTS))
}

//go:embed omp/paddock-route.ts
var ompRouteTS string

const ompRouteExt = "extensions/paddock-route.ts"

// routeConfig is what paddock-route.ts reads: the routing config and its version.
type routeConfig struct {
	config.Routing
	Version string `json:"version"`
}

func ompRouteExtension(ctx *Ctx, r config.Routing) []byte {
	self, _ := json.Marshal(ctx.Self())
	cfg, _ := json.Marshal(routeConfig{r, costVersion(r)})
	return []byte(strings.NewReplacer("__PADDOCK__", string(self), "__ROUTING__", string(cfg)).Replace(ompRouteTS))
}

type costIntervention struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Version string `json:"version"`
	Config  any    `json:"config"`
}

// ompCostConfig is state/cost/config.json: one intervention per config-level optimization the
// render applied, for the ledger to register.
func ompCostConfig(ctx *Ctx, cfg map[string]any, g GuardConfig, r config.Routing, routed bool, taskModel string) []byte {
	var out []costIntervention
	add := func(kind, version string, c any) {
		out = append(out, costIntervention{ID: kind + "/1", Kind: kind, Version: version, Config: c})
	}
	addMap := func(kind string, c any) { add(kind, costVersion(c), c) }
	pick := func(paths ...[]string) map[string]any {
		got := map[string]any{}
		for _, p := range paths {
			if v, ok := dig(cfg, p...); ok {
				got[strings.Join(p, ".")] = v
			}
		}
		return got
	}
	if c := pick(ompOwned[1], ompOwned[2], ompOwned[3], ompOwned[8]); len(c) > 0 {
		addMap("guard.cap", c)
	}
	add("guard.block", g.Block.Version, map[string]any{"enabled": g.Block.Enabled, "bashInterceptor.enabled": pick(ompOwned[4])["bashInterceptor.enabled"]})
	add("guard.reduce", g.Reduce.Version, g.Reduce)
	add("guard.digest", g.Digest.Version, g.Digest)
	add("guard.brief", g.Brief.Version, g.Brief)
	if routed {
		add("route", costVersion(r), r)
	}
	if c := pick(ompOwned[7]); len(c) > 0 {
		addMap("compaction.subagent", c)
	}
	if c := pick(ompOwned[0]); len(c) > 0 {
		addMap("mcp.eval", c)
	}
	if arms := ctx.Models.MainAB("omp"); arms != nil {
		addMap("main.model", mainModelConfig(arms))
	}
	addMap("role.task", map[string]any{"model": taskModel})
	addMap("context.dedupe", map[string]any{"communication_once": true, "diagrams_skill": true, "skills.manualSkills": pick(ompOwned[6])["skills.manualSkills"]})
	sha, _ := exec.Command("git", "-C", ctx.Root, "rev-parse", "HEAD").Output()
	b, _ := json.MarshalIndent(map[string]any{"sha": strings.TrimSpace(string(sha)), "interventions": out}, "", "  ")
	return append(b, '\n')
}

func ompCostConfigPath(ctx *Ctx) string { return filepath.Join(ctx.State, "cost", "config.json") }

// mainModelConfig is the config of the main-model A/B: the arms a launch draws from.
func mainModelConfig(arms []string) map[string]any { return map[string]any{"arms": arms} }
