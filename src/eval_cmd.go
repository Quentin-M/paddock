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
	"github.com/Quentin-M/paddock/sys"
)

const evalUsage = `usage: paddock eval <command>
  run [--models a,b] [--tasks glob] [--suite capability|regression] [--trials k] [--parallel n] [--judge-model m] [--max-usd total]
  validate [--tasks glob]
  report [--since YYYY-MM-DD] [--suite S] [--json] [--no-ingest]
  prior [--suite S] [--json] [--no-ingest]`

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
