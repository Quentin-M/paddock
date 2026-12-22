package agents

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/fsx"
	"github.com/Quentin-M/paddock/route"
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
	{"tui", "renderSvg"},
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

// extVersion hashes an intervention's config together with the SHA-256 of each source it depends
// on, so either a config change or a code/prompt fix produces a new version.
func extVersion(c any, sources ...string) string {
	code := make([]string, len(sources))
	for i, s := range sources {
		sum := sha256.Sum256([]byte(s))
		code[i] = hex.EncodeToString(sum[:])
	}
	return costVersion(struct {
		Config any      `json:"config"`
		Code   []string `json:"code"`
	}{Config: c, Code: code})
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
	Brief  guardBrief  `json:"brief"`
}

func ompGuardConfig() GuardConfig { return ompGuardConfigFor(ompGuardTS, ompReloadTS) }

func ompGuardConfigFor(guardSrc, reloadSrc string) GuardConfig {
	g := GuardConfig{
		Block:  guardSwitch{Intervention: "guard.block/1", Enabled: true},
		Reduce: guardSwitch{Intervention: "guard.reduce/1", Enabled: true},
		Brief:  guardBrief{Intervention: "guard.brief/1", Agents: []string{"sonic"}},
	}
	g.Block.Version = extVersion(g.Block, guardSrc, reloadSrc)
	g.Reduce.Version = extVersion(g.Reduce, guardSrc, reloadSrc)
	g.Brief.Version = extVersion(g.Brief, guardSrc, reloadSrc)
	return g
}

//go:embed omp/paddock-reload.ts
var ompReloadTS string

//go:embed omp/paddock-guard-loader.ts
var ompGuardLoaderTS string

//go:embed omp/paddock-guard.ts
var ompGuardTS string

//go:embed omp/paddock-route-loader.ts
var ompRouteLoaderTS string

//go:embed omp/paddock-route.ts
var ompRouteTS string

const (
	ompReloadFile = "paddock/paddock-reload.ts"
	ompGuardExt   = "extensions/paddock-guard.ts"
	ompGuardImpl  = "paddock/guard.impl.ts"
	ompGuardJSON  = "paddock/guard.json"
	ompRouteExt   = "extensions/paddock-route.ts"
	ompRouteImpl  = "paddock/route.impl.ts"
	ompRouteJSON  = "paddock/route.json"
)

func ompGuardConfigJSON(g GuardConfig) []byte {
	b, _ := json.Marshal(g)
	return append(b, '\n')
}

// routeConfig is what paddock-route.ts reads: the routing config, its version, the paddock binary
// path, and the classifier prompt.
type routeConfig struct {
	config.Routing
	Version string `json:"version"`
	Paddock string `json:"paddock"`
	Prompt  string `json:"prompt"`
}

// RouteVersion hashes a routing config with the route extension, reload helper, and classifier
// prompt for route/1 and swarm/1 decisions and config.json.
func RouteVersion(r config.Routing) string {
	return extVersion(r, ompRouteTS, ompReloadTS, route.Prompt)
}

func ompRouteConfigJSON(ctx *Ctx, r config.Routing) []byte {
	b, _ := json.Marshal(routeConfig{Routing: r, Version: RouteVersion(r), Prompt: route.Prompt, Paddock: ctx.Self()})
	return append(b, '\n')
}

type renderedFile struct {
	name string
	data []byte
}

// ompHotReloadFiles returns the stable extension loaders and their hot-reloaded impl + config files.
// Config and impl files come before loaders so a fresh install never sees a loader without targets.
func ompHotReloadFiles(ctx *Ctx, g GuardConfig, r config.Routing) []renderedFile {
	return []renderedFile{
		{ompReloadFile, []byte(ompReloadTS)},
		{ompGuardJSON, ompGuardConfigJSON(g)},
		{ompGuardImpl, []byte(ompGuardTS)},
		{ompGuardExt, []byte(ompGuardLoaderTS)},
		{ompRouteJSON, ompRouteConfigJSON(ctx, r)},
		{ompRouteImpl, []byte(ompRouteTS)},
		{ompRouteExt, []byte(ompRouteLoaderTS)},
	}
}

// writeIfChanged writes data atomically only when the file does not already hold the same bytes,
// so re-syncing unchanged hot-reloaded extensions does not bump mtime and trigger redundant imports.
func writeIfChanged(path string, data []byte) error {
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, data) {
		return nil
	}
	return fsx.Write(path, data)
}

var retiredInterventions = []string{"guard.digest/1"}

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
	add("guard.brief", g.Brief.Version, g.Brief)
	if routed {
		v := RouteVersion(r)
		add("route", v, r)
		out = append(out, costIntervention{ID: "swarm/1", Kind: "route", Version: v, Config: r})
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
	b, _ := json.MarshalIndent(map[string]any{"sha": strings.TrimSpace(string(sha)), "interventions": out, "retired": retiredInterventions}, "", "  ")
	return append(b, '\n')
}

func ompCostConfigPath(ctx *Ctx) string { return filepath.Join(ctx.State, "cost", "config.json") }

// mainModelConfig is the config of the main-model A/B: the arms a launch draws from.
func mainModelConfig(arms []string) map[string]any { return map[string]any{"arms": arms} }
