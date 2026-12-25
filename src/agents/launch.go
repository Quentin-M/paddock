package agents

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/fsx"
	"github.com/Quentin-M/paddock/memory"
	"github.com/Quentin-M/paddock/sandbox"
	"github.com/Quentin-M/paddock/swarm"
	"github.com/Quentin-M/paddock/sys"
)

// Launch is one agent start.
type Launch struct {
	Model string // role or model id; "" is the default role
	Mode  Mode
	Judge string   // the gate extension, when Mode is Judged
	Args  []string // passed through to the agent
}

// Plan is a launch ready to exec.
type Plan struct {
	Argv []string
	Env  sys.Env
}

// syncOutputs are the files a driver's Sync renders under its Home; a stamp is only trusted
// while they exist.
var syncOutputs = map[string][]string{
	"claude": {"settings.json", "CLAUDE.md"},
	"omp":    {"config.yml", "models.yml", "AGENTS.md"},
}

// Sync renders the given agents' config unless nothing it reads changed since the last render
// (see syncStamp). Sync rewrites shared state (settings.json read-modify-write, skill links), so
// launchers take turns. An agent without a Home renders nothing.
func Sync(ctx *Ctx, ds ...Driver) error { return runSync(ctx, false, ds) }

// SyncForce renders regardless of the stamp, then records it.
func SyncForce(ctx *Ctx, ds ...Driver) error { return runSync(ctx, true, ds) }

func runSync(ctx *Ctx, force bool, ds []Driver) error {
	ds = slices.DeleteFunc(slices.Clone(ds), func(d Driver) bool { return d.Home(ctx) == "" })
	if len(ds) == 0 {
		return nil
	}
	if err := os.MkdirAll(ctx.State, 0o700); err != nil {
		return err
	}
	unlock, err := fsx.Lock(filepath.Join(ctx.State, "sync.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	stampPath := filepath.Join(ctx.State, "sync.stamp")
	stamp := syncStamp(ctx, ds)
	if !force {
		if have, err := os.ReadFile(stampPath); err == nil && string(have) == stamp && outputsExist(ctx, ds) {
			return nil
		}
	}
	// The sandbox grants these, and skips a path that does not exist.
	if err := os.MkdirAll(memory.IndexDir(ctx.State), 0o700); err != nil {
		return err
	}
	for _, d := range ds {
		if err := d.Sync(ctx); err != nil {
			return fmt.Errorf("%s: %w", d.Spec().Name, err)
		}
	}
	return fsx.Write(stampPath, []byte(stamp))
}

func outputsExist(ctx *Ctx, ds []Driver) bool {
	for _, d := range ds {
		for _, f := range syncOutputs[d.Spec().Name] {
			if !exists(filepath.Join(d.Home(ctx), f)) {
				return false
			}
		}
	}
	return true
}

// syncStamp hashes everything a render reads: the paddock binary, every layer file, the managed
// settings, the env that picks the output paths and the gateway, and the agents synced.
func syncStamp(ctx *Ctx, ds []Driver) string {
	h := sha256.New()
	fileSig := func(label, path string, st os.FileInfo) {
		fmt.Fprintf(h, "%s\x00%s\x00%d\x00%d\n", label, path, st.Size(), st.ModTime().UnixNano())
	}
	if exe, err := os.Executable(); err == nil {
		if st, err := os.Stat(exe); err == nil {
			fileSig("exe", exe, st)
		}
	}
	walkSub := func(label, root string) {
		_ = filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if e.IsDir() && e.Name() == ".git" {
				return filepath.SkipDir
			}
			if st, err := e.Info(); err == nil {
				rel, _ := filepath.Rel(root, p)
				fileSig(label, rel, st)
			}
			return nil
		})
	}
	for _, dir := range ctx.Layers.Dirs {
		if st, err := os.Stat(filepath.Join(dir, "AGENTS.md")); err == nil {
			fileSig("layer:"+dir, "AGENTS.md", st)
		}
		for _, sub := range []string{"rules", "skills", "config"} {
			walkSub("layer:"+dir+"/"+sub, filepath.Join(dir, sub))
		}
	}
	managed := ctx.Sys.Env.Get("HARNESS_MANAGED_SETTINGS")
	if managed == "" {
		managed = config.ManagedSettings
	}
	if st, err := os.Stat(managed); err == nil {
		if st.IsDir() {
			matches, _ := filepath.Glob(filepath.Join(managed, "*.json"))
			slices.Sort(matches)
			for _, p := range matches {
				if fst, err := os.Stat(p); err == nil {
					fileSig("managed", p, fst)
				}
			}
		} else {
			fileSig("managed", managed, st)
		}
	}
	for _, k := range append([]string{"HOME", "XDG_DATA_HOME", "HARNESS_STATE", "HERDR_ENV"}, config.GatewayVars...) {
		fmt.Fprintf(h, "env\x00%s\x00%s\n", k, ctx.Sys.Env.Get(k))
	}
	names := make([]string, len(ds))
	for i, d := range ds {
		names[i] = d.Spec().Name
	}
	slices.Sort(names)
	fmt.Fprintf(h, "agents\x00%s\n", strings.Join(names, ","))
	return hex.EncodeToString(h.Sum(nil))
}

// Prepare builds d's command line: the gateway env, the agent's own env, its model and mode
// flags, then the user's args.
func Prepare(ctx *Ctx, d Driver, l Launch) (Plan, error) {
	sp := d.Spec()
	for _, k := range config.GatewayVars {
		ctx.Env.Unset(k) // an inherited half pair must not reach the key helper
	}
	for k, v := range ctx.Models.Gateway.Env {
		ctx.Env.Set(k, v)
	}
	if err := d.Env(ctx); err != nil {
		return Plan{}, fmt.Errorf("%s: %w", sp.Name, err)
	}
	bin := ctx.Sys.FindBin(sp.Bin)
	if bin == "" {
		return Plan{}, fmt.Errorf("%s not found on PATH", sp.Bin)
	}
	argv := []string{bin}
	ctx.Env.Unset(MainDecisionEnv)
	if sp.Name == "omp" && l.Model == "" && !gives(l.Args, ompKeepsModel) {
		if arms := ctx.Models.MainAB(sp.Name); arms != nil {
			l.Model = arms[pickArm(len(arms))]
			ctx.Env.Set(MainDecisionEnv, mainDecision(arms, l.Model))
		}
	}
	if l.Model != "" && sp.ModelFlag != "" {
		resolved := ctx.Models.ResolveFlag(sp.Name, l.Model)
		argv = append(argv, sp.ModelFlag, resolved)
		ctx.Env.Set("REVIEW_AUTHOR_MODEL", resolved)
	}
	mode := sp.Modes[l.Mode]
	if l.Mode == Judged {
		if sp.Judge == nil {
			return Plan{}, fmt.Errorf("--judge: %s cannot load the judge (omp can)", sp.Name)
		}
		mode = sp.Judge(l.Judge)
	}
	args, err := d.Args(ctx, l.Args)
	if err != nil {
		return Plan{}, err
	}
	if !gives(args, mode) && !(l.Mode == Prompted && gives(args, []string{"--dangerously-skip-permissions"})) {
		argv = append(argv, mode...)
	}
	return Plan{Argv: append(argv, args...), Env: ctx.Env}, nil
}

// MainDecisionEnv carries the main-model A/B pick, a paddock.decision entry, to the session.
const MainDecisionEnv = "PADDOCK_MAIN_DECISION"

// ompKeepsModel are the omp flags that already fix the session's model: a resume keeps its own.
var ompKeepsModel = []string{"--model", "-m", "--resume", "-r", "--continue", "-c", "--restore"}

// pickArm draws an index in [0, n) uniformly; tests replace it.
var pickArm = func(n int) int {
	i, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(i.Int64())
}

func mainDecision(arms []string, model string) string {
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	b, _ := json.Marshal(map[string]any{
		"v": 1, "id": hex.EncodeToString(id), "kind": "main.model", "intervention": "main.model/1", "version": costVersion(mainModelConfig(arms)), "variant": model,
		"agent":  map[string]any{"kind": "main", "id": "", "name": "main"},
		"input":  map[string]any{"arms": arms},
		"action": map[string]any{"model": model},
	})
	return string(b)
}

// gives reports whether the user's args already set one of flags, which then defer to them.
func gives(args, flags []string) bool {
	for _, f := range flags {
		if !strings.HasPrefix(f, "-") {
			continue
		}
		name, _, _ := strings.Cut(f, "=")
		for _, a := range args {
			if a == "--" {
				break
			}
			if a == name || strings.HasPrefix(a, name+"=") {
				return true
			}
		}
	}
	return false
}

// Grants is what every agent needs inside a sandbox, so any of them can start in any session:
// its binary, its state dir with the startup config protected, the layers its skills link into,
// the hosts of the gateway and of its own logins, and where its sessions message each other.
func Grants(ctx *Ctx) sandbox.Grants {
	// Inside, the archive and the cost ledger are read-only: a session there restores from the
	// archive, reads arm stats from the ledger and indexes into its own dir, and only the host
	// archives, ingests and prunes. The swarm store is shared read-write: rooms span sandboxes.
	g := sandbox.Grants{
		Read:  append(slices.Clone(ctx.Layers.Dirs), ctx.Self(), filepath.Join(ctx.State, "memory"), filepath.Join(ctx.State, "cost")),
		Write: []string{memory.IndexDir(ctx.State), swarm.Dir(ctx.State)},
		Hosts: ctx.Models.Gateway.Hosts(),
		Env: append([]string{"HARNESS_ROOT", "HARNESS_STATE", "HARNESS_DEFAULT", "REVIEW_AUTHOR_MODEL",
			"SWARM_ROOM", "SWARM_AGENT", swarm.TurnTokenEnv}, config.GatewayVars...),
	}
	for _, d := range drivers {
		sp := d.Spec()
		if bin := ctx.Sys.FindBin(sp.Bin); bin != "" {
			g.Read = append(g.Read, bin)
			if real, err := filepath.EvalSymlinks(bin); err == nil {
				g.Read = append(g.Read, filepath.Dir(real))
			}
		}
		if home := d.Home(ctx); home != "" {
			g.Write = append(g.Write, home)
			for _, p := range sp.Protected {
				if rest, ok := strings.CutPrefix(p, "~/"); ok {
					g.Protect = append(g.Protect, filepath.Join(ctx.Sys.Home, rest))
				} else {
					g.Protect = append(g.Protect, filepath.Join(home, p))
				}
			}
		}
		if sp.Name == "omp" {
			// Natives unpacked outside stay read-only: a planted addon never runs in a host omp.
			g.Read = append(g.Read, ompNatives(ctx.State))
			g.Protect = append(g.Protect, ompNatives(ctx.State))
		}
		g.Hosts = append(g.Hosts, sp.Hosts...)
		g.Env = append(g.Env, sp.Env...)
		g.Sockets = append(g.Sockets, sp.Sockets...)
	}
	// Claude's MCP servers and their OAuth logins, whose callback lands on a random loopback port,
	// and the local marketplaces its plugins run from.
	g.Read = append(g.Read, claudeLocalMarketplaces(filepath.Join(ctx.Sys.Home, ".claude"))...)
	hosts, origins := claudeMCP(ctx)
	g.Hosts, g.Origins, g.Loopback = append(g.Hosts, hosts...), origins, len(hosts) > 0
	slices.Sort(g.Hosts)
	g.Hosts = slices.Compact(g.Hosts)
	return g
}
