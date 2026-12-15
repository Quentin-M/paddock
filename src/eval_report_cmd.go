package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/Quentin-M/paddock/cost"
	"github.com/Quentin-M/paddock/memory"
	"github.com/Quentin-M/paddock/sys"
)

func evalReportCmd(env sys.Env, argv []string) (int, error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return evalReport(ctx, stateDir(env), argv, os.Stdout)
}

func evalReport(ctx context.Context, state string, argv []string, out io.Writer) (int, error) {
	fs := flag.NewFlagSet("eval report", flag.ContinueOnError)
	run := fs.String("run", "", "restrict to one run id")
	suite := fs.String("suite", "", "restrict to one suite (regression|capability)")
	tasks := fs.String("tasks", "", "glob over task names")
	since := fs.String("since", "", "first day to count, YYYY-MM-DD (UTC)")
	allVersions := fs.Bool("all-versions", false, "include older task versions instead of only the latest per task")
	asJSON := fs.Bool("json", false, "print JSON")
	skip := fs.Bool("no-ingest", false, "report what the ledger holds without scanning eval runs")
	if err := fs.Parse(argv); err != nil {
		return 2, err
	}
	if fs.NArg() > 0 {
		return 2, errors.New("usage: paddock eval report [--run id] [--suite s] [--tasks glob] [--since YYYY-MM-DD] [--all-versions] [--json] [--no-ingest]")
	}
	from, err := parseSince(*since)
	if err != nil {
		return 2, err
	}
	evalRefresh(ctx, state, *skip)
	l, err := cost.OpenReadOnly(state)
	if err != nil {
		return 1, err
	}
	defer l.Close()
	r, err := l.EvalReport(ctx, cost.EvalFilter{
		Run:         *run,
		Suite:       *suite,
		Tasks:       *tasks,
		Since:       from,
		AllVersions: *allVersions,
	})
	if err != nil {
		return 1, err
	}
	if *asJSON {
		return 0, r.WriteJSON(out)
	}
	return 0, r.WriteText(out)
}

func evalPriorCmd(env sys.Env, argv []string) (int, error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return evalPrior(ctx, stateDir(env), argv, os.Stdout)
}

func evalPrior(ctx context.Context, state string, argv []string, out io.Writer) (int, error) {
	fs := flag.NewFlagSet("eval prior", flag.ContinueOnError)
	writeFile := fs.Bool("write", false, "write <state>/eval/prior.json")
	allVersions := fs.Bool("all-versions", false, "include older task versions instead of only the latest per task")
	asJSON := fs.Bool("json", false, "print JSON")
	skip := fs.Bool("no-ingest", false, "compute from what the ledger holds without scanning eval runs")
	if err := fs.Parse(argv); err != nil {
		return 2, err
	}
	if fs.NArg() > 0 {
		return 2, errors.New("usage: paddock eval prior [--write] [--all-versions] [--json] [--no-ingest]")
	}
	evalRefresh(ctx, state, *skip)
	l, err := cost.OpenReadOnly(state)
	if err != nil {
		return 1, err
	}
	defer l.Close()
	p, err := l.EvalPrior(ctx, *allVersions)
	if err != nil {
		return 1, err
	}
	if *writeFile {
		if err := cost.WriteEvalPrior(state, p); err != nil {
			return 1, err
		}
	}
	if *asJSON {
		return 0, p.WriteJSON(out)
	}
	return 0, p.WriteText(out)
}

func evalRefresh(ctx context.Context, state string, skip bool) {
	if skip || !memory.Writable(state) {
		return
	}
	l, err := cost.Open(state)
	if err != nil {
		fmt.Fprintln(os.Stderr, "paddock eval: ingest:", err)
		return
	}
	defer l.Close()
	_, failed, err := l.IngestEval(ctx, state)
	if err != nil {
		fmt.Fprintln(os.Stderr, "paddock eval: ingest:", err)
	}
	for _, f := range failed {
		fmt.Fprintln(os.Stderr, "paddock eval: ingest failed:", f)
	}
}
