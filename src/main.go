// paddock starts a coding agent inside the sandbox of the project it runs in: it renders the
// agent's config from the layers into one state dir, then runs the agent in the project's devenv
// sandbox (config/devenv.nix where the project has no devenv.nix).
//
//	paddock [--claude|--omp] [--model ROLE_OR_ID] [--sandbox|--judge] [agent args...]
//	paddock sync | doctor
//	paddock serve [ROLE_OR_ID]       (serve a model on its local provider, default the `local` role)
//	paddock [--claude|--omp] [--model M] cache   (probe each agent: exit 1 if a cache write is 5m)
//	paddock hook zsh                 (print the zsh hook: cd into a devenv project enters it)
//	paddock enter [--hook] [cmd...]  (the project's environment: sandboxed when it says so)
//	paddock approve                  (evaluate the project and trust that state, without a terminal)
//	paddock audit|transcript|replay ...   (nono's records of past sandbox sessions)
//	paddock tunnel HOST PORT         (ssh's ProxyCommand inside a sandbox: through the session proxy)
//	paddock bridge READY PAIR...     (inside a Linux sandbox: loopback ports to the launcher's sockets)
//	paddock diagrams <file.md>...    (lint box-drawing diagrams; exit 1 on any issue)
//	paddock memory path|context|recall|mcp|sync|search|read|sql|restore|status ...
//	paddock swarm join|send|wait|snapshot|events|attach|serve|spawn ... (agent swarms + Overmind; `paddock swarm -h`)
//	paddock handoff tool|restore     (agent hooks: ask for the handoff near compaction, restore it after)
//	paddock warm stop|prompt|end     (claude hooks: keep an idle session's prompt cache warm, then compact it)
//	paddock resume [QUERY]           (pick a past session of any agent, restore it, resume it)
//	paddock herdr start|end|resume|omp
//	paddock judge fetch | train [--force] | gate [--status on|off] | bench run|compare ...
//	paddock eval run|validate|report ...
//
// An agent runs on the host with its own approvals (claude: auto mode). --sandbox runs it in the
// project's sandbox, where it asks for nothing: the sandbox is the boundary. --judge runs omp on
// the host with the local judge gating every command. The sandbox is nono on macOS, bubblewrap on
// Linux.
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Quentin-M/paddock/agents"
	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/sandbox"
	"github.com/Quentin-M/paddock/sys"
)

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		msg := err.Error()
		if !strings.HasPrefix(msg, "paddock:") {
			msg = "paddock: " + msg
		}
		fmt.Fprintln(os.Stderr, msg)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// commands are paddock's own; any other first word goes to the agent.
var commands = []string{"sync", "doctor", "serve", "cache", "hook", "enter", "approve", "audit", "transcript", "replay",
	"diagrams", "memory", "handoff", "warm", "resume", "herdr", "judge", "tunnel", "bridge", "cost", "route", "swarm", "eval"}

type args struct {
	agent          agents.Driver
	picked         bool // a launcher flag named the agent
	model          string
	sandbox, judge bool
	cmd            string // one of commands, "" for a launch
	rest           []string
}

func parse(argv []string, env sys.Env) (args, error) {
	name := env.Get("HARNESS_DEFAULT")
	if name == "" {
		name = agents.DefaultName
	}
	d, ok := agents.Named(name)
	if !ok {
		return args{}, fmt.Errorf("HARNESS_DEFAULT: unknown agent %q", name)
	}
	a := args{agent: d}
	i, dashdash := 0, false
	for ; i < len(argv); i++ {
		arg := argv[i]
		if d, ok := agents.Flagged(arg); ok {
			a.agent, a.picked = d, true
		} else if arg == "--sandbox" {
			a.sandbox = true
		} else if arg == "--judge" {
			a.judge = true
		} else if arg == "--model" && i+1 < len(argv) {
			i++
			a.model = argv[i]
		} else if arg == "--" {
			i++
			dashdash = true
			break
		} else {
			break
		}
	}
	a.rest = argv[i:]
	if len(a.rest) > 0 && !dashdash && slices.Contains(commands, a.rest[0]) {
		a.cmd, a.rest = a.rest[0], a.rest[1:]
	}
	return a, nil
}

func run(argv []string) (int, error) {
	env := sys.OSEnv()
	a, err := parse(argv, env)
	if err != nil {
		return 2, err
	}
	// Commands that run as hooks or helpers need no checkout.
	switch a.cmd {
	case "diagrams":
		return 0, diagrams(a.rest)
	case "tunnel":
		if len(a.rest) != 2 {
			return 2, errors.New("usage: paddock tunnel HOST PORT")
		}
		return 0, sandbox.Tunnel(env.Get("HTTPS_PROXY"), a.rest[0], a.rest[1], os.Stdin, os.Stdout)
	case "bridge":
		if len(a.rest) < 2 {
			return 2, errors.New("usage: paddock bridge READY LISTEN=TARGET...")
		}
		return 1, sandbox.Bridge(a.rest[1:], a.rest[0])
	case "memory":
		return memoryCmd(env, a.rest)
	case "handoff":
		return handoffCmd(env, a.rest)
	case "warm":
		return warmCmd(env, a.rest)
	case "judge":
		return 0, judgeCmd(env, a.rest)
	case "cost":
		return costCmd(env, a.rest)
	case "eval":
		return evalCmd(env, a.rest)
	case "route":
		return routeCmd(env, a.rest)
	case "swarm":
		return swarmCmd(env, a.rest)
	case "audit", "transcript", "replay":
		sb, err := newSandbox(env)
		if err != nil {
			return 1, err
		}
		return sb.Nono(append([]string{a.cmd}, a.rest...))
	case "herdr":
		if len(a.rest) == 0 || a.rest[0] != "omp" && (len(a.rest) != 1 || a.rest[0] != "resume") {
			return 0, herdrHook(env, a.rest)
		}
	}
	if err := rebuildIfStale(env, argv); err != nil {
		return 1, err
	}
	ctx, err := newCtx(env)
	if err != nil {
		return 1, err
	}
	switch a.cmd {
	case "sync":
		if err := agents.SyncForce(ctx, agents.All()...); err != nil {
			return 1, err
		}
		fmt.Println(ctx.State)
		return 0, nil
	case "doctor":
		doctor(ctx)
		return 0, nil
	case "serve":
		return 1, serve(ctx, a.rest)
	case "cache":
		return cacheCmd(ctx, a)
	case "hook":
		return 0, hookCmd(ctx, a.rest)
	case "enter":
		return enter(ctx, a.rest)
	case "approve":
		return 0, approve(ctx)
	case "herdr":
		if a.rest[0] == "omp" {
			return herdrOmp(ctx, a.rest[1:])
		}
		return herdrResume(ctx)
	case "resume":
		return resume(ctx, a)
	}
	return launch(ctx, a)
}

func newCtx(env sys.Env) (*agents.Ctx, error) {
	root, err := harnessRoot(env)
	if err != nil {
		return nil, err
	}
	ctx := &agents.Ctx{Root: root, State: stateDir(env), Env: env.Clone(), Sys: sys.New(env)}
	ctx.Cwd, _ = os.Getwd()
	ctx.Layers = config.Discover(root, env)
	managed := env.Get("HARNESS_MANAGED_SETTINGS")
	if managed == "" {
		managed = config.ManagedSettings
	}
	if ctx.Models, err = config.Load(ctx.Layers.Catalog(managed), managed); err != nil {
		return nil, err
	}
	// A nested paddock (inside a sandbox, or a hook) must find the same state dir whatever its XDG.
	ctx.Env.Set("HARNESS_STATE", ctx.State)
	return ctx, nil
}

// harnessRoot is HARNESS_ROOT, which src/paddock.sh sets.
func harnessRoot(env sys.Env) (string, error) {
	if r := env.Get("HARNESS_ROOT"); r != "" {
		return resolve(expand(r, env)), nil
	}
	return "", errors.New("HARNESS_ROOT unset; run src/paddock.sh")
}

func stateDir(env sys.Env) string {
	if s := env.Get("HARNESS_STATE"); s != "" {
		return resolve(expand(s, env))
	}
	base := env.Get("XDG_STATE_HOME")
	if base == "" {
		base = filepath.Join(home(env), ".local/state")
	}
	return filepath.Join(base, "harness")
}

func home(env sys.Env) string {
	if h := env.Get("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

func expand(p string, env sys.Env) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		return home(env) + p[1:]
	}
	return p
}

// resolve is the absolute path with symlinks resolved on its existing prefix.
func resolve(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r
	}
	parent := filepath.Dir(abs)
	if parent == abs {
		return abs
	}
	return filepath.Join(resolve(parent), filepath.Base(abs))
}
