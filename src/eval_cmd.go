package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/Quentin-M/paddock/agents"
	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/cost"
	"github.com/Quentin-M/paddock/eval"
	"github.com/Quentin-M/paddock/route"
	"github.com/Quentin-M/paddock/sandbox"
	"github.com/Quentin-M/paddock/sys"
)

const evalUsage = `usage: paddock eval <command>
  run [--models a,b] [--tasks glob] [--suite capability|regression] [--trials k] [--parallel n] [--judge-model m] [--max-usd total] [--no-sandbox]
  validate [--tasks glob]
  report [--since YYYY-MM-DD] [--suite S] [--json] [--no-ingest]
  prior [--suite S] [--json] [--no-ingest]
  approve                trust the sandbox trials run in, once and after it changes`

func evalCmd(env sys.Env, argv []string) (int, error) {
	if len(argv) == 0 {
		return 2, errors.New(evalUsage)
	}
	cmd, rest := argv[0], argv[1:]
	switch cmd {
	case "run":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return evalRunCmd(ctx, env, rest)
	case "validate":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return evalValidateCmd(ctx, env, rest)
	case "report":
		return evalReportCmd(env, rest)
	case "prior":
		return evalPriorCmd(env, rest)
	case "approve":
		return evalApproveCmd(env)
	case "_jail":
		return evalJailCmd(env, rest)
	}
	return 2, errors.New(evalUsage)
}

func evalContext(env sys.Env) (string, *agents.Ctx, error) {
	bank, err := eval.BankDir(env)
	if err != nil {
		return "", nil, err
	}
	cloned := env.Clone()
	if cloned.Get("HARNESS_ROOT") == "" {
		cloned.Set("HARNESS_ROOT", filepath.Dir(bank))
	}
	ac, err := newCtx(cloned)
	if err != nil {
		return bank, nil, err
	}
	return bank, ac, nil
}

func evalRunCmd(ctx context.Context, env sys.Env, argv []string) (int, error) {
	fs := flag.NewFlagSet("eval run", flag.ContinueOnError)
	modelsFlag := fs.String("models", "", "comma-separated model ids or roles (default: omp default role)")
	tasksFlag := fs.String("tasks", "", "task name glob or comma-separated globs")
	suiteFlag := fs.String("suite", "", "filter by suite: capability or regression")
	trialsFlag := fs.Int("trials", 1, "trials per (task, model)")
	parallelFlag := fs.Int("parallel", 4, "max concurrent trials")
	judgeModelFlag := fs.String("judge-model", "", "model or @role for judge graders (default: review role)")
	maxUSDFlag := fs.Float64("max-usd", 0, "stop scheduling new trials once total spend reaches this USD")
	noSandbox := fs.Bool("no-sandbox", false, "run trials and graders on the host")
	if err := fs.Parse(argv); err != nil {
		return 2, err
	}
	if fs.NArg() > 0 {
		return 2, fmt.Errorf("eval run: unexpected argument %q", fs.Arg(0))
	}
	if *trialsFlag <= 0 {
		return 2, errors.New("eval run: --trials must be >= 1")
	}
	if *parallelFlag <= 0 {
		return 2, errors.New("eval run: --parallel must be >= 1")
	}
	if *maxUSDFlag < 0 {
		return 2, errors.New("eval run: --max-usd must be >= 0")
	}

	bank, ac, err := evalContext(env)
	if err != nil {
		return 1, err
	}
	tasks, err := eval.Discover(bank, *tasksFlag, *suiteFlag)
	if err != nil {
		return 1, err
	}
	if len(tasks) == 0 {
		return 1, fmt.Errorf("eval run: no tasks matched in %s", bank)
	}

	var models []string
	for _, raw := range strings.Split(*modelsFlag, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if m := resolveEvalModel(ac.Models, raw); !slices.Contains(models, m) {
			models = append(models, m)
		}
	}
	if len(models) == 0 {
		def := ac.Models.Resolve("omp", "default")
		if def == "" {
			return 2, errors.New("eval run: --models is required")
		}
		models = []string{def}
	}

	ompBin := ac.Sys.FindBin("omp")
	if ompBin == "" {
		ompBin = ac.Sys.Which("omp")
	}
	if ompBin == "" {
		return 1, errors.New("eval run: omp binary not found in PATH")
	}

	var judgeCfg eval.JudgeConfig
	if url := ac.Models.OpenAIURL(); url != "" {
		judgeRef := resolveJudgeRef(ac.Models, *judgeModelFlag)
		judgeCfg = eval.JudgeConfig{
			Gateway: route.Gateway{
				URL:  url,
				Key:  ac.Models.KeyValue(ac.Sys),
				HTTP: &http.Client{Timeout: eval.GraderTimeout},
			},
			Model: classifierModel(judgeRef),
		}
	}

	var jail eval.Jail
	if !*noSandbox {
		if jail, err = evalJail(ac); err != nil {
			return 1, err
		}
	}
	cfg := eval.RunConfig{
		StateDir:   ac.State,
		RunID:      eval.NewRunID(),
		Tasks:      tasks,
		Models:     models,
		Trials:     *trialsFlag,
		Parallel:   *parallelFlag,
		MaxUSD:     *maxUSDFlag,
		OmpBin:     ompBin,
		Env:        ac.Env,
		GatewayEnv: ac.Models.Gateway.Env,
		Judge:      judgeCfg,
		Jail:       jail,
		Out:        os.Stdout,
	}
	_, runErr := eval.Run(ctx, cfg)
	l, err := cost.Open(ac.State)
	if err != nil {
		return 1, errors.Join(runErr, err)
	}
	defer l.Close()
	if err := l.IngestEvalRun(ctx, ac.State, cfg.RunID); err != nil {
		return 1, errors.Join(runErr, fmt.Errorf("eval run: ledger: %w", err))
	}
	fmt.Fprintf(os.Stdout, "run %s: paddock eval report --run %s\n", cfg.RunID, cfg.RunID)
	if runErr != nil {
		return 1, runErr
	}
	return 0, nil
}

// evalJail checks the trial sandbox is approved and returns the wrapper that runs a command in it
// through `paddock eval _jail`.
func evalJail(ac *agents.Ctx) (eval.Jail, error) {
	if !sandbox.Supported {
		return nil, errors.New("eval run: this OS has no sandbox; pass --no-sandbox to run trials on the host")
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	sb, err := newSandbox(ac.Sys.Env)
	if err != nil {
		return nil, err
	}
	if _, _, err := evalSandbox(ac, sb, ac.Cwd); err != nil {
		return nil, err
	}
	return func(argv, writable, pass []string) []string {
		out := []string{self, "eval", "_jail", "--start", writable[0]}
		for _, w := range writable {
			out = append(out, "--write", w)
		}
		for _, p := range pass {
			out = append(out, "--pass", p)
		}
		return append(append(out, "--"), argv...)
	}, nil
}

// evalSandbox is the approved trial project, started in start.
func evalSandbox(ac *agents.Ctx, sb *sandbox.Sandbox, start string) (sandbox.Project, *sandbox.Env, error) {
	p, err := evalProject(ac, sb, start)
	if err != nil {
		return p, nil, err
	}
	e, err := sb.Prepare(p)
	if err != nil {
		return p, nil, fmt.Errorf("eval sandbox: %w (paddock eval approve)", err)
	}
	if !e.Sandboxed() {
		return p, nil, errors.New("eval sandbox: the trial project enables no sandbox")
	}
	return p, e, nil
}

func evalProject(ac *agents.Ctx, sb *sandbox.Sandbox, start string) (sandbox.Project, error) {
	nix := ac.Layers.File("devenv.nix")
	if nix == "" {
		return sandbox.Project{}, errors.New("eval sandbox: no layer has config/devenv.nix, whose lock pins the trial project")
	}
	lock, err := os.ReadFile(strings.TrimSuffix(nix, ".nix") + ".lock")
	if err != nil {
		return sandbox.Project{}, fmt.Errorf("eval sandbox: %w", err)
	}
	return sb.Owned("eval", eval.SandboxNix, lock, nil, start)
}

func evalApproveCmd(env sys.Env) (int, error) {
	_, ac, err := evalContext(env)
	if err != nil {
		return 1, err
	}
	sb, err := newSandbox(env)
	if err != nil {
		return 1, err
	}
	p, err := evalProject(ac, sb, ac.Cwd)
	if err != nil {
		return 1, err
	}
	return 0, sb.Approve(p, os.Stdout)
}

// evalJailCmd runs one trial command in the eval sandbox: the worktree and scratch dirs writable,
// the bank, the run results and every agent transcript unreadable, so no answer leaks in.
func evalJailCmd(env sys.Env, argv []string) (int, error) {
	fs := flag.NewFlagSet("eval _jail", flag.ContinueOnError)
	start := fs.String("start", "", "directory the command starts in")
	var writes, pass stringList
	fs.Var(&writes, "write", "directory the command may write; repeatable")
	fs.Var(&pass, "pass", "host variable let in; repeatable")
	if err := fs.Parse(argv); err != nil {
		return 2, err
	}
	if *start == "" || fs.NArg() == 0 {
		return 2, errors.New("usage: paddock eval _jail --start DIR [--write DIR]... [--pass NAME]... -- CMD...")
	}
	bank, ac, err := evalContext(env)
	if err != nil {
		return 1, err
	}
	sb, err := newSandbox(env)
	if err != nil {
		return 1, err
	}
	p, e, err := evalSandbox(ac, sb, *start)
	if err != nil {
		return 1, err
	}
	g := agents.Grants(ac)
	g.Write = append(g.Write, append(writes, filepath.Join(ac.Sys.Home, ".omp", "run", "session-owners"))...)
	g.Env = append(g.Env, pass...)
	g.Deny = append(g.Deny, evalDenied(ac, bank)...)
	return sb.Run(p, e, sandbox.Session{Argv: fs.Args(), Env: os.Environ(), Grants: g})
}

// evalDenied is what holds an answer: the bank and the repo history that has it, earlier trials,
// and the transcripts of every agent, the ones that wrote the bank among them.
func evalDenied(ac *agents.Ctx, bank string) []string {
	home := ac.Sys.Home
	var out []string
	for _, p := range append([]string{
		bank, filepath.Join(filepath.Dir(bank), ".git"),
		filepath.Join(ac.State, "eval"), filepath.Join(ac.State, "memory"), filepath.Join(ac.State, "cost"),
		filepath.Join(home, ".claude", "projects"), filepath.Join(home, ".codex", "sessions"),
	}, agentPrivate(home)...) {
		if _, err := os.Stat(p); err == nil {
			out = append(out, p)
		}
	}
	return out
}

type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

func evalValidateCmd(ctx context.Context, env sys.Env, argv []string) (int, error) {
	fs := flag.NewFlagSet("eval validate", flag.ContinueOnError)
	tasksFlag := fs.String("tasks", "", "task name glob or comma-separated globs")
	if err := fs.Parse(argv); err != nil {
		return 2, err
	}
	if fs.NArg() > 0 {
		return 2, fmt.Errorf("eval validate: unexpected argument %q", fs.Arg(0))
	}
	bank, err := eval.BankDir(env)
	if err != nil {
		return 1, err
	}
	tasks, err := eval.Discover(bank, *tasksFlag, "")
	if err != nil {
		return 1, err
	}
	if len(tasks) == 0 {
		return 1, fmt.Errorf("eval validate: no tasks matched in %s", bank)
	}
	failed := 0
	for _, t := range tasks {
		if err := eval.ValidateContext(ctx, t, env); err != nil {
			fmt.Fprintf(os.Stdout, "FAIL  %s: %v\n", t.Name, err)
			failed++
			continue
		}
		fmt.Fprintf(os.Stdout, "PASS  %s (%s, %s)\n", t.Name, t.Lang, t.Version)
	}
	if failed > 0 {
		return 1, fmt.Errorf("eval validate: %d of %d tasks failed", failed, len(tasks))
	}
	return 0, nil
}

func resolveEvalModel(m *config.Models, spec string) string {
	if m == nil {
		return spec
	}
	if role, ok := strings.CutPrefix(spec, "@"); ok {
		return m.Resolve("omp", role)
	}
	if resolved := m.ResolveFlag("omp", spec); resolved != spec {
		return resolved
	}
	if !strings.Contains(spec, "/") {
		base, _, _ := strings.Cut(spec, ":")
		if m.Attrs(base) != nil {
			return m.Ref("omp", spec)
		}
	}
	return spec
}

func resolveJudgeRef(m *config.Models, spec string) string {
	if m == nil {
		return spec
	}
	if spec == "" {
		return m.Resolve("omp", "review")
	}
	if role, ok := strings.CutPrefix(spec, "@"); ok {
		return m.Resolve("omp", role)
	}
	return m.ResolveFlag("omp", spec)
}

func agentPrivate(home string) []string {
	out := make([]string, len(eval.AgentPrivate))
	for i, name := range eval.AgentPrivate {
		out[i] = filepath.Join(home, ".omp", "agent", name)
	}
	return out
}
