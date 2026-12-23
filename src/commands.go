package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/Quentin-M/paddock/agents"
	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/diagram"
	"github.com/Quentin-M/paddock/herdr"
	"github.com/Quentin-M/paddock/judge"
	"github.com/Quentin-M/paddock/judge/bench"
	"github.com/Quentin-M/paddock/memory"
	"github.com/Quentin-M/paddock/sandbox"
	"github.com/Quentin-M/paddock/sys"
)

// ── herdr ────────────────────────────────────────────────────────────────────

func herdrStore(env sys.Env) herdr.Store {
	return herdr.Store{Dir: filepath.Join(stateDir(env), "herdr")}
}

func herdrCore(s *sys.Sys) (herdr.CLI, error) {
	bin := s.FindBin("herdr-core")
	if bin == "" {
		return herdr.CLI{}, errors.New("herdr: herdr-core not found")
	}
	return herdr.CLI{Bin: bin, Env: s.Env.Environ()}, nil
}

// herdrHook runs claude's SessionStart and SessionEnd hooks, which outside herdr-core do nothing.
func herdrHook(env sys.Env, argv []string) error {
	if len(argv) != 1 || (argv[0] != "start" && argv[0] != "end") {
		return errors.New("usage: herdr start|end|resume|omp")
	}
	if env.Get("HC_TERMINAL_ID") == "" {
		return nil
	}
	if argv[0] == "end" {
		return herdr.End(env, os.Stdin, herdrStore(env))
	}
	core, err := herdrCore(sys.New(env))
	if err != nil {
		return err
	}
	return herdr.Start(env, os.Stdin, core, herdrStore(env))
}

// herdrResume launches `claude --resume` in the session's folder when this terminal's root shell
// is a recovery shell for a session a reboot killed; otherwise it returns at once.
func herdrResume(ctx *agents.Ctx) (int, error) {
	env := ctx.Sys.Env
	if env.Get("HC_TERMINAL_ID") == "" {
		return 0, nil
	}
	core, err := herdrCore(ctx.Sys)
	if err != nil {
		return 1, err
	}
	r, ok, err := herdr.Resume(env, core, herdrStore(env), os.Getppid())
	if err != nil || !ok {
		return 0, err
	}
	if err := os.Chdir(r.Cwd); err != nil {
		return 1, fmt.Errorf("herdr: resume %s: %w", r.Session, err)
	}
	ctx.Cwd = r.Cwd
	ctx.Env.Set("PWD", r.Cwd)
	claude, _ := agents.Named("claude")
	return launch(ctx, args{agent: claude, sandbox: true, rest: []string{"--resume", r.Session}})
}

// herdrOmp is what sandbox.OmpLauncher runs: omp in the environment of the project here, when there
// is one, under the launcher's name so the next crash brings it back the same way.
func herdrOmp(ctx *agents.Ctx, argv []string) (int, error) {
	sb, err := newSandbox(ctx.Sys.Env)
	if err != nil {
		return 1, err
	}
	argv = append([]string{sb.OmpLauncher()}, argv...)
	if ctx.Sys.Env.Get("SBX_SESSION") == "" {
		_, ok, err := sandbox.Locate(ctx.Cwd)
		if err != nil {
			return 1, err
		}
		if ok {
			return enter(ctx, argv)
		}
	}
	bin := ctx.Sys.FindBin("omp")
	if bin == "" {
		return 1, errors.New("herdr: omp not found")
	}
	return 1, syscall.Exec(bin, argv, ctx.Sys.Env.Environ())
}

// ── judge ────────────────────────────────────────────────────────────────────

// judgeCmd runs `judge fetch` (a --judge launch spawns it detached when the model is missing),
// `judge train`, `judge gate` (the omp extension spawns it for every bash and eval call) and
// `judge bench` (scores a decision model against the labeled corpus in judge/).
func judgeCmd(env sys.Env, argv []string) error {
	if len(argv) >= 1 && (argv[0] == "fetch" || argv[0] == "train") {
		force := len(argv) == 2 && argv[0] == "train" && argv[1] == "--force"
		if len(argv) != 1 && !force {
			return errors.New("usage: judge fetch | judge train [--force]")
		}
		root, err := harnessRoot(env)
		if err != nil {
			return err
		}
		if argv[0] == "fetch" {
			return judge.Fetch(sys.New(env), root, stateDir(env), os.Stdout)
		}
		return judge.Train(sys.New(env), root, stateDir(env), force, os.Stdout)
	}
	if len(argv) >= 1 && argv[0] == "gate" {
		root, err := harnessRoot(env)
		g := &judge.Gate{Root: root, State: stateDir(env), Port: judge.PortFrom(env), HTTP: &http.Client{}}
		if len(argv) == 3 && argv[1] == "--status" && (argv[2] == "on" || argv[2] == "off") {
			fmt.Println(g.Status(argv[2]))
			return nil
		}
		if len(argv) != 1 {
			return errors.New("usage: judge gate [--status on|off]")
		}
		if err != nil {
			// still one JSON reply: the extension refuses the call with this reason
			return json.NewEncoder(os.Stdout).Encode(judge.GateReply{Block: true,
				Reason: "Blocked by the local command gate: " + err.Error()})
		}
		return g.Serve(os.Stdin, os.Stdout)
	}
	if len(argv) >= 1 && argv[0] == "bench" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		cwd, _ := os.Getwd()
		root := ""
		if r := env.Get("HARNESS_ROOT"); r != "" {
			root = resolve(expand(r, env))
		}
		return bench.Main(ctx, argv[1:], bench.Env{State: stateDir(env), Root: root, Cwd: cwd,
			Key: env.Get(bench.KeyEnv), Now: time.Now, Stdout: os.Stdout, Stderr: os.Stderr})
	}
	return errors.New("usage: judge fetch | judge train [--force] | judge gate | judge bench run|compare ...")
}

// ── diagrams ─────────────────────────────────────────────────────────────────

// diagrams lints every diagram in the named markdown files and fails when any has an issue.
func diagrams(files []string) error {
	if len(files) == 0 {
		return errors.New("usage: diagrams <file.md>...")
	}
	n := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return fmt.Errorf("diagrams: %w", err)
		}
		for _, i := range diagram.Lint(string(b)) {
			fmt.Printf("%s:%s\n", f, i)
			n++
		}
	}
	if n > 0 {
		return fmt.Errorf("diagrams: %d issues", n)
	}
	return nil
}

// ── serve ────────────────────────────────────────────────────────────────────

// serve replaces paddock with the local provider's serve command for a role or model id.
func serve(ctx *agents.Ctx, rest []string) error {
	ref := "local"
	switch len(rest) {
	case 0:
	case 1:
		ref = rest[0]
	default:
		return errors.New("usage: paddock serve [ROLE_OR_ID]")
	}
	cmd, err := ctx.Models.ServeCommand(ref)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "paddock serve:", cmd)
	return syscall.Exec("/bin/sh", []string{"sh", "-c", cmd}, os.Environ())
}

// ── doctor ───────────────────────────────────────────────────────────────────

func doctor(ctx *agents.Ctx) {
	s, m := ctx.Sys, ctx.Models
	gateway, key := "none: subscription logins", "none"
	if g := m.Gateway; g.URL != "" {
		gateway = g.URL + " (" + g.Source + ")"
		if g.KeyCmd != "" {
			key = g.KeyCmd
		}
	}
	rows := [][2]string{{"root", ctx.Root}, {"state", ctx.State}, {"gateway", gateway}, {"key cmd", key}}
	for i, d := range ctx.Layers.Dirs {
		rows = append(rows, [2]string{fmt.Sprintf("layer %d", i+1), d})
	}
	for _, d := range agents.All() {
		sp := d.Spec()
		rows = append(rows, [2]string{"bin " + sp.Bin, or(s.FindBin(sp.Bin), "MISSING")})
	}
	rows = append(rows,
		[2]string{"bin herdr-core", or(s.FindBin("herdr-core"), "-")},
		[2]string{"claude memory", claudeMemoryOverride(s.FindBin("claude"))},
		[2]string{"role default", m.Resolve("omp", "default")},
		[2]string{"role review", m.Resolve("omp", "review")})
	rows = append(rows, sandboxRows(ctx)...)
	rows = append(rows, judge.New(ctx.Sys, ctx.Root, ctx.State, true, io.Discard).Describe()...)
	for _, r := range rows {
		fmt.Printf("%-14s %s\n", r[0], r[1])
	}
	fmt.Println("\nnotes")
	fmt.Println("  claude: managed settings in " + config.ManagedSettings + " still apply inside Claude Code; paddock reads only their gateway.")
	fmt.Println("  memory: launches spawn `paddock memory sync --prune` at most every " + memory.SpawnGap.String() + "; log in " + memory.SyncLog(ctx.State) + ".")
}

// claudeMemoryOverride says whether this claude still reads the variable paddock replaces its
// memory instructions with. It is undocumented: a release may drop it, and claude then falls back
// to its stock instructions, without the memory tools in them.
func claudeMemoryOverride(bin string) string {
	if bin == "" {
		return "-"
	}
	b, err := os.ReadFile(bin)
	if err != nil {
		return "unreadable: " + err.Error()
	}
	if bytes.Contains(b, []byte("CLAUDE_COWORK_MEMORY_GUIDELINES")) {
		return "instructions point at the memory tools"
	}
	return "MISSING: this claude ignores CLAUDE_COWORK_MEMORY_GUIDELINES and keeps its stock memory instructions"
}

func sandboxRows(ctx *agents.Ctx) [][2]string {
	if !sandbox.Supported {
		return [][2]string{{"sandbox", "unsupported here: every launch runs on the host"}}
	}
	sb, err := newSandbox(ctx.Sys.Env)
	if err != nil {
		return [][2]string{{"sandbox", "error: " + err.Error()}}
	}
	rows := [][2]string{}
	if p, ok, err := sandbox.Locate(ctx.Cwd); err == nil && ok {
		rows = append(rows, [2]string{"sandbox", p.Dir + "/devenv.nix"})
	} else {
		rows = append(rows, [2]string{"sandbox", "default: " + or(ctx.Layers.File("devenv.nix"), "MISSING config/devenv.nix")})
	}
	tools := sb.Tools()
	for _, name := range slices.Sorted(maps.Keys(tools)) {
		rows = append(rows, [2]string{"tool " + name, or(tools[name], "fetched on first use")})
	}
	if err := sandbox.Namespaces(); err != nil {
		rows = append(rows, [2]string{"namespaces", "error: " + err.Error()})
	}
	return rows
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
