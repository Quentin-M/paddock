// claude generates harness config into one state dir, then execs claude, omp, codex or opencode.
//
//	claude [--claude|--omp|--codex|--opencode|--oc] [--model ROLE_OR_ID] [--yolo] [harness args...]
//	claude sync | claude doctor
//	claude diagrams <file.md>...   (lint box-drawing diagrams; exit 1 on any issue)
//	claude memory path [dir]       (the project's shared memory dir) | memory context (SessionStart hook)
//	claude dream [--project DIR] [--since DURATION] [--dry-run]   (distil recent sessions into memory)
//	claude dream guard <dir>       (the dream's PreToolUse hook: exit 2 on a tool call outside dir)
//	claude herdr start|end         (SessionStart/SessionEnd hooks: keep the herdr-core terminal's session)
//	claude herdr resume            (the terminal's recovered root shell resumes the session a reboot killed)
//	claude judge fetch             (download the judge's base model and published adapter, in the foreground)
//	claude judge train [--force]   (rebuild the v3 adapter locally, about 75 min on the GPU; refuses to replace one without --force)
//	claude judge gate [--status on|off]   (the omp extension's command gate: one JSON request on stdin, one {block, reason} on stdout; --status prints the /classifier text)
//	claude judge bench run --endpoint URL --model ID --battery FILE [--corpus PATH]...   (score a judge on bench/judge)
//	claude judge bench compare <report.json>...   (side-by-side markdown of bench reports)
//
// --yolo launches without the classifier and without approval prompts: with --omp it adds omp's
// --approval-mode=yolo and never probes or starts the local judge; claude already runs with
// --dangerously-skip-permissions, so there it changes nothing; codex and opencode reject it.
// Use it when the classifier misbehaves (blocks routine commands, hangs a session). Narrower
// escapes: HARNESS_JUDGE=off launches omp without the classifier but keeps omp's approval
// prompts, and `/classifier off` inside a session switches it off for that session.
//
// Every launch but opencode starts a detached `dream` once the last one is over 20h old.
// Default harness: $HARNESS_DEFAULT, else claude. opencode runs vanilla, no generated config.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Quentin-M/harness/internal/diagram"
	"github.com/Quentin-M/harness/internal/dream"
	"github.com/Quentin-M/harness/internal/fsx"
	"github.com/Quentin-M/harness/internal/harness"
	"github.com/Quentin-M/harness/internal/harness/claude"
	_ "github.com/Quentin-M/harness/internal/harness/codex"
	_ "github.com/Quentin-M/harness/internal/harness/omp"
	_ "github.com/Quentin-M/harness/internal/harness/opencode"
	"github.com/Quentin-M/harness/internal/herdr"
	"github.com/Quentin-M/harness/internal/judge"
	"github.com/Quentin-M/harness/internal/judge/bench"
	"github.com/Quentin-M/harness/internal/layer"
	"github.com/Quentin-M/harness/internal/memory"
	"github.com/Quentin-M/harness/internal/model"
	"github.com/Quentin-M/harness/internal/sys"
)

// dryRunKeys are the launch env vars a dry run reports, in order.
var dryRunKeys = []string{"HOME", "PI_CODING_AGENT_DIR", "PI_CONFIG_DIR", "PI_FORCE_IMAGE_PROTOCOL", "CLAUDE_CONFIG_DIR",
	"CODEX_HOME", "ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "LITELLM_URL", model.KeyEnvTag,
	judge.GateEnv}

var harnessFlags = map[string]string{"--claude": "claude", "--omp": "omp", "--codex": "codex",
	"--opencode": "opencode", "--oc": "opencode"}

func main() {
	if err := run(os.Args[1:]); err != nil {
		msg := err.Error()
		if !strings.HasPrefix(msg, "harness:") {
			msg = "harness: " + msg
		}
		fmt.Fprintln(os.Stderr, msg)
		os.Exit(1)
	}
}

type args struct {
	harness, model string
	yolo           bool
	rest           []string
	cmd            string // sync, doctor, diagrams, memory, dream, judge, herdr or "" for a launch
}

func parse(argv []string, env sys.Env) args {
	a := args{harness: env.Get("HARNESS_DEFAULT")}
	if a.harness == "" {
		a.harness = "claude"
	}
	i, dashdash := 0, false
	for ; i < len(argv); i++ {
		arg := argv[i]
		if h, ok := harnessFlags[arg]; ok {
			a.harness = h
		} else if arg == "--yolo" {
			a.yolo = true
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
	if len(a.rest) > 0 && !dashdash && slices.Contains([]string{"sync", "doctor", "diagrams", "memory", "dream", "judge", "herdr"}, a.rest[0]) {
		a.cmd = a.rest[0]
	}
	return a
}

func run(argv []string) error {
	env := sys.OSEnv()
	a := parse(argv, env)
	switch a.cmd {
	case "diagrams":
		return diagrams(a.rest[1:])
	case "memory":
		return memoryCmd(env, a.rest[1:])
	case "dream":
		return dreamCmd(env, a.rest[1:])
	case "judge":
		return judgeCmd(env, a.rest[1:])
	case "herdr":
		if len(a.rest) != 2 || a.rest[1] != "resume" {
			return herdrHook(env, a.rest[1:])
		}
	}
	root, err := harnessRoot(env)
	if err != nil {
		return err
	}
	ctx := &harness.Ctx{Root: root, State: stateDir(env), Env: env.Clone(), Sys: sys.New(env),
		DryRun: env.Get("HARNESS_DRY_RUN") == "1"}
	ctx.Cwd, _ = os.Getwd()
	ctx.Layers = layer.Discover(root, env)
	ctx.Yolo = a.yolo
	if (a.harness == "omp" || a.cmd == "doctor") && !a.yolo {
		ctx.Judge = judge.New(ctx.Sys, ctx.Root, ctx.State, ctx.DryRun, os.Stderr)
	}
	if ctx.Models, err = model.Load(env); err != nil {
		return err
	}
	switch a.cmd {
	case "sync":
		for _, h := range harness.Synced() {
			hh, _ := harness.Get(h)
			if err := syncLocked(ctx, hh); err != nil {
				return err
			}
		}
		fmt.Println(ctx.State)
		return nil
	case "doctor":
		doctor(ctx)
		return nil
	case "herdr":
		return herdrResume(ctx)
	}
	return launch(ctx, a)
}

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
func herdrResume(ctx *harness.Ctx) error {
	env := ctx.Sys.Env
	if env.Get("HC_TERMINAL_ID") == "" {
		return nil
	}
	core, err := herdrCore(ctx.Sys)
	if err != nil {
		return err
	}
	r, ok, err := herdr.Resume(env, core, herdrStore(env), os.Getppid())
	if err != nil || !ok {
		return err
	}
	if err := os.Chdir(r.Cwd); err != nil {
		return fmt.Errorf("herdr: resume %s: %w", r.Session, err)
	}
	ctx.Cwd = r.Cwd
	ctx.Env.Set("PWD", r.Cwd)
	return launch(ctx, args{harness: "claude", rest: []string{"--resume", r.Session}})
}

// Sync rewrites shared state (settings.json read-modify-write, skill links), so launchers take turns.
func syncLocked(ctx *harness.Ctx, h harness.Harness) error {
	unlock, err := fsx.Lock(filepath.Join(ctx.State, "sync.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	return h.Sync(ctx)
}

func launch(ctx *harness.Ctx, a args) error {
	h, ok := harness.Get(a.harness)
	if !ok {
		return fmt.Errorf("unknown harness %q", a.harness)
	}
	if a.yolo && (a.harness == "codex" || a.harness == "opencode") {
		return fmt.Errorf("--yolo is not supported for %s: it has no no-prompt flag here (only omp and claude do)", a.harness)
	}
	// KeyEnv already prefers the shell's pair; an inherited half pair must not reach the helper.
	for _, k := range model.KeyEnvVars {
		if v, ok := ctx.Models.KeyEnv[k]; ok {
			ctx.Env.Set(k, v)
		} else {
			ctx.Env.Unset(k)
		}
	}
	if err := h.Env(ctx); err != nil {
		return err
	}
	if slices.Contains(harness.Synced(), a.harness) {
		if err := syncLocked(ctx, h); err != nil {
			return err
		}
	}
	argv, err := h.Argv(ctx, a.model, a.rest)
	if err != nil {
		return err
	}
	if ctx.DryRun {
		fmt.Println(string(dryRun(argv, ctx.Env)))
		return nil
	}
	if a.harness != "opencode" && ctx.Sys.Env.Get("HARNESS_DREAM") != "1" {
		if exe, err := os.Executable(); err == nil {
			_ = dream.Spawn(ctx.State, exe, ctx.Sys.Env.Environ(), time.Now()) // a dream never holds up a launch
		}
	}
	return syscall.Exec(argv[0], argv, ctx.Env.Environ())
}

// judgeCmd runs `judge fetch`, which a launch spawns detached when the judge model is missing,
// `judge gate`, which the omp extension spawns for every bash and eval call, and `judge bench`, which scores a decision model against the labeled corpus in bench/judge.
func judgeCmd(env sys.Env, argv []string) error {
	if len(argv) >= 1 && (argv[0] == "fetch" || argv[0] == "train") {
		force := len(argv) == 2 && argv[0] == "train" && argv[1] == "--force"
		if len(argv) != 1 && !force {
			return fmt.Errorf("usage: judge fetch | judge train [--force]")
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
			fmt.Fprintln(os.Stderr, "harness:", err)
		}
		return nil
	}
	return usage
}

// dreamCmd runs claude the way an interactive launch does (config dir, gateway, auth) on the fast
// role. It needs no HARNESS_ROOT: the launch that spawned it already synced the claude config.
func dreamCmd(env sys.Env, argv []string) error {
	if len(argv) == 2 && argv[0] == "guard" {
		if err := dream.Guard(argv[1], os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2) // claude's PreToolUse protocol: exit 2 blocks the call and shows stderr
		}
		return nil
	}
	fs := flag.NewFlagSet("dream", flag.ContinueOnError)
	project := fs.String("project", "", "dream only the project holding `dir`, now, ignoring stamps")
	since := fs.Duration("since", 0, "dream sessions from this long ago instead of since the last dream")
	dryRun := fs.Bool("dry-run", false, "list projects and prompt sizes without calling claude")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("dream: unexpected argument %q", fs.Arg(0))
	}
	timeout := 10 * time.Minute
	if v := env.Get("HARNESS_DREAM_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("HARNESS_DREAM_TIMEOUT: %w", err)
		}
		timeout = d
	}
	ctx := &harness.Ctx{State: stateDir(env), Env: env.Clone(), Sys: sys.New(env)}
	for k := range ctx.Env {
		if strings.HasPrefix(k, "HERDR_") || strings.HasPrefix(k, "HC_") {
			delete(ctx.Env, k) // herdr hooks would report the dream as the launching pane's agent
		}
	}
	var err error
	if ctx.Models, err = model.Load(env); err != nil {
		return err
	}
	if err := (claude.H{}).Env(ctx); err != nil {
		return err
	}
	bin := ctx.Sys.FindBin("claude")
	if bin == "" && !*dryRun {
		return errors.New("dream: claude not found on PATH")
	}
	if *project != "" {
		if *project, err = filepath.Abs(*project); err != nil {
			return fmt.Errorf("dream --project: %w", err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("dream: %w", err)
	}
	logw, closeLog, err := dreamLog(ctx.State)
	if err != nil {
		return err
	}
	defer closeLog()
	r := &dream.Runner{State: ctx.State, Claude: bin, Self: self, Model: ctx.Models.ResolveFlag("claude", "fast"), Env: ctx.Env,
		Timeout: timeout, Now: time.Now, Log: logw, Out: os.Stdout}
	return r.Run(dream.Options{Project: *project, Since: *since, DryRun: *dryRun})
}

// dreamLog writes to stderr and the dream log; a spawned dream's stderr already is the log.
func dreamLog(state string) (io.Writer, func(), error) {
	path := dream.LogPath(state)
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

// dryRun is {"argv": [...], "env": {key: value or null}}.
func dryRun(argv []string, env sys.Env) []byte {
	var b bytes.Buffer
	av, _ := json.Marshal(argv)
	b.WriteString(`{"argv": `)
	b.Write(av)
	b.WriteString(`, "env": {`)
	for i, k := range dryRunKeys {
		if i > 0 {
			b.WriteString(", ")
		}
		kj, _ := json.Marshal(k)
		b.Write(kj)
		b.WriteString(": ")
		if v, ok := env.Lookup(k); ok {
			vj, _ := json.Marshal(v)
			b.Write(vj)
		} else {
			b.WriteString("null")
		}
	}
	b.WriteString("}}")
	return b.Bytes()
}

// ── paths ────────────────────────────────────────────────────────────────────

// harnessRoot is HARNESS_ROOT, which go/cmd/claude/main.sh sets.
func harnessRoot(env sys.Env) (string, error) {
	if r := env.Get("HARNESS_ROOT"); r != "" {
		return resolve(expand(r, env)), nil
	}
	return "", errors.New("HARNESS_ROOT unset; run go/cmd/claude/main.sh")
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

// resolve is Python's Path.resolve(strict=False): absolute, symlinks resolved on the existing prefix.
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

// ── doctor ───────────────────────────────────────────────────────────────────

func doctor(ctx *harness.Ctx) {
	s, m := ctx.Sys, ctx.Models
	gateway, key := "none: subscription login", "none"
	if m.BaseURL != "" {
		gateway = m.BaseURL + " (" + m.BaseSrc + ")"
	}
	if m.KeyCmd != "" {
		key = m.KeyCmd + " (" + m.KeySrc + ")"
	}
	rows := [][2]string{{"root", ctx.Root}, {"state", ctx.State}, {"gateway", gateway}, {"key cmd", key}}
	for i, d := range ctx.Layers.Dirs {
		rows = append(rows, [2]string{fmt.Sprintf("layer %d", i+1), d})
	}
	for _, b := range []string{"omp", "claude", "codex"} {
		rows = append(rows, [2]string{"bin " + b, or(s.FindBin(b), "MISSING")})
	}
	rows = append(rows, [2]string{"bin opencode", or(s.FindBin("opencode"), "-")})
	rows = append(rows,
		[2]string{"bin herdr", or(s.Which("herdr"), "-")},
		[2]string{"bin herdr-core", or(s.FindBin("herdr-core"), "-")},
		[2]string{"role default", m.Resolve("omp", "default")},
		[2]string{"role review", m.Resolve("omp", "review")})
	if ctx.Yolo {
		rows = append(rows, [2]string{"classifier", "off: --yolo"})
	} else if ctx.Judge != nil {
		rows = append(rows, ctx.Judge.Describe()...)
	}
	for _, r := range rows {
		fmt.Printf("%-14s %s\n", r[0], r[1])
	}
	fmt.Println("\nnotes")
	fmt.Println("  claude: managed settings in /Library/Application Support/ClaudeCode win over generated settings.json.")
	fmt.Println("  codex: also reads ~/.agents/skills (no CODEX_HOME-relative override).")
	fmt.Println("  memory: launches spawn `harness dream` once the last is over 20h old, at most hourly; log in " + dream.LogPath(ctx.State) + ".")
}

func or(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
