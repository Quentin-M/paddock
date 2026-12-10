package main

// paddock cost: the ledger of what the agents spent and what each optimization decided.
//
//	ingest    archive the transcripts, then read their new lines into the ledger
//	report    spend by day, model or agent; variants of each intervention by cost per pass
//	dataset   decisions and their outcomes as JSON lines, credentials redacted

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Quentin-M/paddock/cost"
	"github.com/Quentin-M/paddock/memory"
	"github.com/Quentin-M/paddock/sys"
)

const costUsage = `usage: paddock cost <command>
  ingest                                            archive transcripts, read new lines into the ledger
  report [--since YYYY-MM-DD] [--by day|model|intervention|agent] [--json] [--no-ingest]
  dataset [--kind KIND] [--since YYYY-MM-DD] [--no-ingest]   decisions and outcomes as JSON lines`

func costCmd(env sys.Env, argv []string) (int, error) {
	if len(argv) == 0 {
		return 2, errors.New(costUsage)
	}
	state := stateDir(env)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmd, rest := argv[0], argv[1:]
	switch cmd {
	case "ingest":
		if len(rest) > 0 {
			return 2, errors.New(costUsage)
		}
		st, err := cost.Ingest(ctx, state)
		printIngest(os.Stdout, st)
		if err != nil {
			return 1, err
		}
		if len(st.Failed) > 0 {
			return 1, fmt.Errorf("cost ingest: %d files failed", len(st.Failed))
		}
		return 0, nil
	case "report":
		return costReport(ctx, state, rest, os.Stdout)
	case "dataset":
		return costDataset(ctx, state, rest, os.Stdout)
	}
	return 2, errors.New(costUsage)
}

func printIngest(w io.Writer, st cost.Stats) {
	fmt.Fprintf(w, "ledger: %d files, %d bytes read; %d requests, %d decisions, %d outcomes, %d interventions added\n",
		st.Files, st.Bytes, st.Requests, st.Decisions, st.Outcomes, st.Interventions)
	for _, f := range st.Failed {
		fmt.Fprintln(w, "failed:", f)
	}
}

// costRefresh brings the ledger up to date before a report or an export. A sandbox cannot write the
// archive or the ledger, so it reads what the host last ingested. A failure is printed to stderr and
// the report goes on with what the ledger holds.
func costRefresh(ctx context.Context, state string, skip bool) {
	if skip || !memory.Writable(state) {
		return
	}
	st, err := cost.Ingest(ctx, state)
	if err != nil {
		fmt.Fprintln(os.Stderr, "paddock cost: ingest:", err)
	}
	for _, f := range st.Failed {
		fmt.Fprintln(os.Stderr, "paddock cost: ingest failed:", f)
	}
}

func parseSince(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return t, fmt.Errorf("--since %q: want YYYY-MM-DD", s)
	}
	return t, nil
}

func costReport(ctx context.Context, state string, argv []string, out io.Writer) (int, error) {
	fs := flag.NewFlagSet("cost report", flag.ContinueOnError)
	since := fs.String("since", "", "first day to count, YYYY-MM-DD (UTC)")
	by := fs.String("by", cost.ByDay, "day, model, intervention or agent")
	asJSON := fs.Bool("json", false, "print JSON")
	skip := fs.Bool("no-ingest", false, "report what the ledger holds, without reading new transcripts")
	if err := fs.Parse(argv); err != nil {
		return 2, err
	}
	from, err := parseSince(*since)
	if err != nil {
		return 2, err
	}
	costRefresh(ctx, state, *skip)
	l, err := cost.OpenReadOnly(state)
	if err != nil {
		return 1, err
	}
	defer l.Close()
	r, err := l.Report(ctx, *by, from)
	if err != nil {
		return 1, err
	}
	if *asJSON {
		return 0, r.WriteJSON(out)
	}
	return 0, r.WriteText(out)
}

func costDataset(ctx context.Context, state string, argv []string, out io.Writer) (int, error) {
	fs := flag.NewFlagSet("cost dataset", flag.ContinueOnError)
	kind := fs.String("kind", "", "decision kind, such as route; all kinds when empty")
	since := fs.String("since", "", "first day to include, YYYY-MM-DD (UTC)")
	skip := fs.Bool("no-ingest", false, "export what the ledger holds, without reading new transcripts")
	if err := fs.Parse(argv); err != nil {
		return 2, err
	}
	from, err := parseSince(*since)
	if err != nil {
		return 2, err
	}
	costRefresh(ctx, state, *skip)
	l, err := cost.OpenReadOnly(state)
	if err != nil {
		return 1, err
	}
	defer l.Close()
	return 0, l.Dataset(ctx, out, *kind, from)
}
