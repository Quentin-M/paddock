package agents

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/fsx"
	"github.com/Quentin-M/paddock/memory"
	"github.com/Quentin-M/paddock/sandbox"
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

// Sync renders the given agents' config. Sync rewrites shared state (settings.json
// read-modify-write, skill links), so launchers take turns. An agent without a Home renders
// nothing and leaves the state dir alone.
func Sync(ctx *Ctx, ds ...Driver) error {
	ds = slices.DeleteFunc(slices.Clone(ds), func(d Driver) bool { return d.Spec().Home == "" })
	if len(ds) == 0 {
		return nil
	}
	unlock, err := fsx.Lock(filepath.Join(ctx.State, "sync.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	// The sandbox grants these, and skips a path that does not exist.
	if err := os.MkdirAll(memory.IndexDir(ctx.State), 0o700); err != nil {
		return err
	}
	for _, d := range ds {
		if err := d.Sync(ctx); err != nil {
			return fmt.Errorf("%s: %w", d.Spec().Name, err)
		}
	}
	return nil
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
	if !gives(args, mode) {
		argv = append(argv, mode...)
	}
	return Plan{Argv: append(argv, args...), Env: ctx.Env}, nil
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
	// Inside, the archive is read-only: a session there restores from it and indexes into its own
	// dir, and only the host archives and prunes.
	g := sandbox.Grants{
		Read:  append(slices.Clone(ctx.Layers.Dirs), ctx.Self(), filepath.Join(ctx.State, "memory")),
		Write: []string{memory.IndexDir(ctx.State)},
		Hosts: ctx.Models.Gateway.Hosts(),
		Env:   append([]string{"HARNESS_ROOT", "HARNESS_STATE", "HARNESS_LAYERS", "HARNESS_DEFAULT", "REVIEW_AUTHOR_MODEL"}, config.GatewayVars...),
	}
	for _, d := range drivers {
		sp := d.Spec()
		if bin := ctx.Sys.FindBin(sp.Bin); bin != "" {
			g.Read = append(g.Read, bin)
			if real, err := filepath.EvalSymlinks(bin); err == nil {
				g.Read = append(g.Read, filepath.Dir(real))
			}
		}
		if sp.Home != "" {
			home := filepath.Join(ctx.State, sp.Home)
			g.Write = append(g.Write, home)
			for _, p := range sp.Protected {
				g.Protect = append(g.Protect, filepath.Join(home, p))
			}
			for _, s := range sp.Shared {
				if real, err := filepath.EvalSymlinks(filepath.Join(home, s)); err == nil {
					g.Write = append(g.Write, real)
				}
			}
		}
		for _, w := range sp.Write {
			if rest, ok := strings.CutPrefix(w, "~/"); ok {
				w = filepath.Join(ctx.Sys.Home, rest)
			}
			g.Write = append(g.Write, w)
		}
		g.Hosts = append(g.Hosts, sp.Hosts...)
		g.Env = append(g.Env, sp.Env...)
		g.Sockets = append(g.Sockets, sp.Sockets...)
	}
	// Claude's MCP servers and their OAuth logins, whose callback lands on a random loopback port,
	// and the local marketplaces its plugins run from.
	g.Read = append(g.Read, claudeLocalMarketplaces(filepath.Join(ctx.State, "claude"))...)
	hosts, origins := claudeMCP(ctx)
	g.Hosts, g.Origins, g.Loopback = append(g.Hosts, hosts...), origins, len(hosts) > 0
	slices.Sort(g.Hosts)
	g.Hosts = slices.Compact(g.Hosts)
	return g
}
