package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/Quentin-M/paddock/agents"
	"github.com/Quentin-M/paddock/herdr"
	"github.com/Quentin-M/paddock/judge"
	"github.com/Quentin-M/paddock/memory"
	"github.com/Quentin-M/paddock/sandbox"
	"github.com/Quentin-M/paddock/sys"
)

// launch starts one agent:
//
//	parse ─▶ mode ─▶ sync ─▶ agents.Prepare ─┬─ sandboxed ─▶ sandbox.Run in the project
//	                                          └─ otherwise ─▶ exec on the host
func launch(ctx *agents.Ctx, a args) (int, error) {
	l := agents.Launch{Model: a.model, Args: a.rest}
	env := ctx.Sys.Env
	inside := env.Get("SBX_SESSION") != ""
	ctx.Env.Unset(judge.GateEnv) // only a launch whose judge just answered carries it
	switch {
	case a.judge && a.sandbox:
		return 2, errors.New("--judge runs on the host; drop --sandbox")
	case a.judge && inside:
		return 2, errors.New("--judge runs on the host; this shell is a devenv session")
	case a.judge && a.agent.Spec().Judge == nil:
		return 2, fmt.Errorf("--judge: %s cannot load the judge (omp can)", a.agent.Spec().Name)
	case a.judge:
		l.Mode = agents.Judged
		j := judge.New(ctx.Sys, ctx.Root, ctx.State, dryRun(env), os.Stderr)
		if o := j.Prepare(); o.Ready {
			l.Judge = o.Extension
			for k, v := range o.Env {
				ctx.Env.Set(k, v)
			}
		} else {
			l.Mode = agents.Prompted
		}
	case inside && env.Get("SBX_SANDBOXED") == "1":
		// Already sandboxed: the session that started this shell synced every agent, and the
		// state dir is read-only here.
		return host(ctx, a.agent, l, false)
	case a.sandbox && inside:
		return 2, errors.New("--sandbox: this shell is a devenv session without a sandbox; launch from outside it")
	case a.sandbox && !sandbox.Supported:
		return 2, errors.New("--sandbox: this OS has no sandbox")
	case !a.sandbox:
		if !dryRun(env) && sandbox.Supported {
			p, ok, err := sandbox.Locate(ctx.Cwd)
			if err != nil {
				return 1, err
			}
			if ok {
				sb, err := newSandbox(env)
				if err != nil {
					return 1, err
				}
				e, err := sb.Prepare(p)
				if errors.Is(err, sandbox.ErrDeclined) {
					return 1, nil
				}
				if err != nil {
					return 1, err
				}
				if e.Enforced() {
					return runSandboxed(ctx, a, l, sb, p, e)
				}
			}
		}
		l.Mode = agents.Prompted
	}
	if l.Mode != agents.Sandboxed {
		return host(ctx, a.agent, l, true)
	}

	sb, err := newSandbox(env)
	if err != nil {
		return 1, err
	}
	p, err := project(ctx, sb)
	if err != nil {
		return 1, err
	}
	if dryRun(env) {
		plan, err := plan(ctx, a.agent, l, true)
		if err != nil {
			return 1, err
		}
		return 0, printDryRun(plan, p.Dir)
	}
	e, err := sb.Prepare(p)
	if errors.Is(err, sandbox.ErrDeclined) {
		return 1, nil
	}
	if err != nil {
		return 1, err
	}
	return runSandboxed(ctx, a, l, sb, p, e)
}

func runSandboxed(ctx *agents.Ctx, a args, l agents.Launch, sb *sandbox.Sandbox, p sandbox.Project, e *sandbox.Env) (int, error) {
	if !e.HasPolicy() {
		return 1, fmt.Errorf("%s has no sandbox policy: import ./.devenv/sandbox.nix, or launch without --sandbox", p.Dir)
	}
	if err := agents.Sync(ctx, agents.All()...); err != nil {
		return 1, err
	}
	pl, err := plan(ctx, a.agent, l, false)
	if err != nil {
		return 1, err
	}
	grants := agents.Grants(ctx)
	pol := e.Policy()
	if !sandbox.Covers(p, pol, grants, ctx.Sys.Home, p.Start) {
		return 1, fmt.Errorf("%s is outside what %s lets the sandbox reach: widen its filesystem, or launch without --sandbox", p.Start, filepath.Join(p.Dir, "devenv.nix"))
	}
	if a.agent.Spec().Name == "claude" {
		var done func()
		if pl.Argv, done = trackClaude(ctx, p.Start, pl.Argv); done != nil {
			defer done()
		}
	}
	spawnSync(ctx.Env, ctx.State, true)
	return sb.Run(p, e, sandbox.Session{Argv: pl.Argv, Env: pl.Env.Environ(), Grants: grants, Sandbox: true})
}

// host runs the agent on the host: exec, so the agent owns the terminal and its signals.
func host(ctx *agents.Ctx, d agents.Driver, l agents.Launch, sync bool) (int, error) {
	pl, err := plan(ctx, d, l, sync)
	if err != nil {
		return 1, err
	}
	if dryRun(ctx.Sys.Env) {
		return 0, printDryRun(pl, "")
	}
	spawnSync(ctx.Env, ctx.State, true)
	bin := pl.Argv[0]
	if d.Spec().Name == "omp" && ctx.Sys.Env.Get("SBX_SESSION") != "" && ctx.Sys.Env.Get("SBX_SANDBOXED") == "" {
		sb, err := newSandbox(ctx.Sys.Env)
		if err != nil {
			return 1, err
		}
		pl.Argv[0] = sb.OmpLauncher()
	}
	return 1, syscall.Exec(bin, pl.Argv, pl.Env.Environ())
}

func plan(ctx *agents.Ctx, d agents.Driver, l agents.Launch, sync bool) (agents.Plan, error) {
	if sync {
		if err := agents.Sync(ctx, d); err != nil {
			return agents.Plan{}, err
		}
	}
	return agents.Prepare(ctx, d, l)
}

// project is the devenv project at or above the launch dir, else the layers' default one.
func project(ctx *agents.Ctx, sb *sandbox.Sandbox) (sandbox.Project, error) {
	p, ok, err := sandbox.Locate(ctx.Cwd)
	if err != nil || ok {
		return p, err
	}
	nix := ctx.Layers.File("devenv.nix")
	if nix == "" {
		return p, errors.New("no devenv.nix here or above, and no layer has config/devenv.nix")
	}
	nixData, err := os.ReadFile(nix)
	if err != nil {
		return p, err
	}
	lockData, err := os.ReadFile(strings.TrimSuffix(nix, ".nix") + ".lock")
	if err != nil {
		return p, fmt.Errorf("default project: %w", err)
	}
	var local []byte
	if f := ctx.Layers.File("devenv.local.nix"); f != "" {
		if local, err = os.ReadFile(f); err != nil {
			return p, err
		}
	}
	return sb.Default(nixData, lockData, local, ctx.Cwd)
}

func newSandbox(env sys.Env) (*sandbox.Sandbox, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	shim := ""
	if root, err := harnessRoot(env); err == nil {
		shim = filepath.Join(root, "src", "paddock.sh")
	}
	return sandbox.New(filepath.Join(stateDir(env), "sandbox"), self, shim)
}

// shouldPinSessionID reports whether argv is a fresh claude launch we may pin a session id on.
// Resume, continue, fork and explicit ids are left to claude's SessionStart hook to record.
func shouldPinSessionID(argv []string) bool {
	for _, a := range argv[min(1, len(argv)):] {
		if a == "--" {
			break
		}
		switch {
		case a == "-r" || a == "--resume" || strings.HasPrefix(a, "--resume="),
			a == "-c" || a == "--continue", a == "--fork-session",
			a == "--session-id" || strings.HasPrefix(a, "--session-id="):
			return false
		}
	}
	return true
}

// trackClaude pins a session id on a sandboxed claude in a herdr terminal and records it, so a
// reboot resumes it (see herdr.Track). It returns argv unchanged when there is nothing to track.
func trackClaude(ctx *agents.Ctx, cwd string, argv []string) ([]string, func()) {
	env := ctx.Sys.Env
	if env.Get("HC_TERMINAL_ID") == "" || !shouldPinSessionID(argv) {
		return argv, nil
	}
	id := uuid()
	argv = slices.Insert(slices.Clone(argv), 1, "--session-id", id)
	core, err := herdrCore(ctx.Sys)
	if err != nil {
		return argv, nil
	}
	r := herdr.Record{Session: id, Cwd: cwd,
		Transcript: filepath.Join(ctx.Sys.Home, ".claude", "projects", memory.Key(cwd), id+".jsonl")}
	done, err := herdr.Track(env, core, herdrStore(env), r, os.Getpid())
	if err != nil {
		fmt.Fprintln(os.Stderr, "paddock:", err)
	}
	return argv, done
}

func uuid() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func dryRun(env sys.Env) bool { return env.Get("HARNESS_DRY_RUN") == "1" }

// dryRunKeys are the launch env vars a dry run reports, in order.
var dryRunKeys = []string{"HOME", "PI_FORCE_IMAGE_PROTOCOL", "ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "LITELLM_URL", judge.GateEnv}

// printDryRun is {"argv": [...], "env": {key: value or null}, "sandbox": project dir or null}.
func printDryRun(pl agents.Plan, project string) error {
	env := map[string]*string{}
	for _, k := range dryRunKeys {
		if v, ok := pl.Env.Lookup(k); ok {
			env[k] = &v
		} else {
			env[k] = nil
		}
	}
	var sb *string
	if project != "" {
		sb = &project
	}
	b, err := json.Marshal(map[string]any{"argv": pl.Argv, "env": env, "sandbox": sb})
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

// enter runs the project's environment: a sandboxed zsh, or a command, when it enables one; its
// devenv shell on the host otherwise. --hook is the zsh hook's call after a cd.
func enter(ctx *agents.Ctx, argv []string) (int, error) {
	hook := len(argv) > 0 && argv[0] == "--hook"
	if hook {
		argv = argv[1:]
	}
	if len(argv) > 0 && argv[0] == "--" {
		argv = argv[1:]
	}
	if ctx.Sys.Env.Get("SBX_SESSION") != "" {
		if hook {
			return 0, nil
		}
		return 1, errors.New("already inside a devenv session")
	}
	sb, err := newSandbox(ctx.Sys.Env)
	if err != nil {
		return 1, err
	}
	if hook {
		sb.ForgetFollow()
	}
	p, ok, err := sandbox.Locate(ctx.Cwd)
	if err != nil || !ok {
		if hook {
			return 0, nil
		}
		return 1, errors.Join(err, fmt.Errorf("no devenv.nix in %s or above", ctx.Cwd))
	}
	e, err := sb.Prepare(p)
	if errors.Is(err, sandbox.ErrDeclined) {
		return 1, nil
	}
	if err != nil {
		return 1, err
	}
	var grants sandbox.Grants
	if e.Sandboxed() {
		// Any agent may start from this shell, and the state dir is read-only inside.
		if err := agents.Sync(ctx, agents.All()...); err != nil {
			return 1, err
		}
		grants = agents.Grants(ctx)
	}
	return sb.Run(p, e, sandbox.Session{Argv: argv, Env: ctx.Env.Environ(), Grants: grants, Hook: hook})
}

func approve(ctx *agents.Ctx) error {
	sb, err := newSandbox(ctx.Sys.Env)
	if err != nil {
		return err
	}
	p, ok, err := sandbox.Locate(ctx.Cwd)
	if err != nil {
		return err
	}
	if !ok {
		if p, err = project(ctx, sb); err != nil {
			return err
		}
	}
	return sb.Approve(p, os.Stdout)
}

func hookCmd(ctx *agents.Ctx, argv []string) error {
	if len(argv) != 1 || argv[0] != "zsh" {
		return errors.New("usage: paddock hook zsh")
	}
	sb, err := newSandbox(ctx.Sys.Env)
	if err != nil {
		return err
	}
	fmt.Print(sb.Hook())
	return nil
}
