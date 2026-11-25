package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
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
		return errors.New("usage: herdr start|end|resume")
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
	return launch(ctx, args{agent: claude, rest: []string{"--resume", r.Session}})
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

// ── diagrams, memory, dream ──────────────────────────────────────────────────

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

func memoryCmd(env sys.Env, argv []string) error {
	usage := errors.New("usage: memory path [dir] | memory context")
	if len(argv) == 0 {
		return usage
	}
	switch argv[0] {
	case "path":
		cwd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("memory path: %w", err)
		}
		return memory.PathCmd(stateDir(env), argv[1:], cwd, os.Stdout)
	case "context":
		// a failing SessionStart hook would block the session; report and let it start
		if err := memory.ContextHook(stateDir(env), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "paddock:", err)
		}
		return nil
	}
	return usage
}

// dreamCmd runs claude the way an interactive launch does (config dir, gateway, auth) on the fast
// role. The launch that spawned it already synced the claude config.
func dreamCmd(env sys.Env, argv []string) (int, error) {
	if len(argv) == 2 && argv[0] == "guard" {
		if err := memory.Guard(argv[1], os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2, nil // claude's PreToolUse protocol: exit 2 blocks the call and shows stderr
		}
		return 0, nil
	}
	fs := flag.NewFlagSet("dream", flag.ContinueOnError)
	project := fs.String("project", "", "dream only the project holding `dir`, now, ignoring stamps")
	since := fs.Duration("since", 0, "dream sessions from this long ago instead of since the last dream")
	dry := fs.Bool("dry-run", false, "list projects and prompt sizes without calling claude")
	if err := fs.Parse(argv); err != nil {
		return 2, err
	}
	if fs.NArg() > 0 {
		return 2, fmt.Errorf("dream: unexpected argument %q", fs.Arg(0))
	}
	timeout := 10 * time.Minute
	if v := env.Get("HARNESS_DREAM_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return 2, fmt.Errorf("HARNESS_DREAM_TIMEOUT: %w", err)
		}
		timeout = d
	}
	ctx, err := newCtx(env)
	if err != nil {
		return 1, err
	}
	for k := range ctx.Env {
		if strings.HasPrefix(k, "HERDR_") || strings.HasPrefix(k, "HC_") {
			delete(ctx.Env, k) // herdr hooks would report the dream as the launching pane's agent
		}
	}
	claude, _ := agents.Named("claude")
	pl, err := agents.Prepare(ctx, claude, agents.Launch{})
	if err != nil && !*dry {
		return 1, fmt.Errorf("dream: %w", err)
	}
	bin := ""
	if len(pl.Argv) > 0 {
		bin = pl.Argv[0]
	}
	if *project != "" {
		if *project, err = filepath.Abs(*project); err != nil {
			return 2, fmt.Errorf("dream --project: %w", err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		return 1, fmt.Errorf("dream: %w", err)
	}
	logw, closeLog, err := dreamLog(ctx.State)
	if err != nil {
		return 1, err
	}
	defer closeLog()
	r := &memory.Runner{State: ctx.State, Claude: bin, Self: self, Model: ctx.Models.ResolveFlag("claude", "fast"), Env: ctx.Env,
		Timeout: timeout, Now: time.Now, Log: logw, Out: os.Stdout}
	return 0, r.Run(memory.Options{Project: *project, Since: *since, DryRun: *dry})
}

// dreamLog writes to stderr and the dream log; a spawned dream's stderr already is the log.
func dreamLog(state string) (io.Writer, func(), error) {
	path := memory.LogPath(state)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, nil, fmt.Errorf("dream log: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, nil, fmt.Errorf("dream log: %w", err)
	}
	fi, err1 := f.Stat()
	si, err2 := os.Stderr.Stat()
	if err1 == nil && err2 == nil && os.SameFile(fi, si) {
		return os.Stderr, func() { f.Close() }, nil
	}
	return io.MultiWriter(os.Stderr, f), func() { f.Close() }, nil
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
		[2]string{"role default", m.Resolve("omp", "default")},
		[2]string{"role review", m.Resolve("omp", "review")})
	rows = append(rows, sandboxRows(ctx)...)
	rows = append(rows, judge.New(ctx.Sys, ctx.Root, ctx.State, true, io.Discard).Describe()...)
	for _, r := range rows {
		fmt.Printf("%-14s %s\n", r[0], r[1])
	}
	fmt.Println("\nnotes")
	fmt.Println("  claude: managed settings in " + config.ManagedSettings + " still apply inside Claude Code; paddock reads only their gateway.")
	fmt.Println("  codex: also reads ~/.agents/skills (no CODEX_HOME-relative override).")
	fmt.Println("  memory: launches spawn `paddock dream` once the last is over 20h old, at most hourly; log in " + memory.LogPath(ctx.State) + ".")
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
