package main

// paddock memory: what the agents' hooks and MCP server call, and what a person runs by hand.
//
//	hooks    context (SessionStart) · recall (every prompt)
//	tools    mcp (stdio server: search, read, sql)
//	upkeep   sync [--prune] [--dry-run] · restore · status
//	people   search · read · sql · path

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Quentin-M/paddock/agents"
	"github.com/Quentin-M/paddock/cost"
	"github.com/Quentin-M/paddock/memory"
	"github.com/Quentin-M/paddock/sys"
)

const memoryUsage = `usage: paddock memory <command>
  path [dir]                       the project's memory directory
  context [--text] [--no-index]    SessionStart hook: memory index and latest sessions
  recall [--text] [--opening]      prompt hook: past turns and memory matching the prompt
  mcp                              MCP server on stdio: search, read, sql
  sync [--prune] [--dry-run]       archive transcripts, index them, prune idle sessions
  search [--all] [--limit N] [--session ID] QUERY...
  read SESSION [SEQ] [--before N] [--after N] [--full]
  sql QUERY
  restore HARNESS SESSION          put a pruned session back on disk
  check                            read every archived byte back, for damage before a backup
  status`

// hookDeadline bounds a prompt hook: past it the prompt goes on without recall.
const hookDeadline = 1500 * time.Millisecond

func memoryCmd(env sys.Env, argv []string) (int, error) {
	if len(argv) == 0 {
		return 2, errors.New(memoryUsage)
	}
	state := stateDir(env)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmd, rest := argv[0], argv[1:]
	switch cmd {
	case "path":
		cwd, err := os.Getwd()
		if err != nil {
			return 1, fmt.Errorf("memory path: %w", err)
		}
		return 0, memory.PathCmd(state, rest, cwd, os.Stdout)
	case "context", "recall":
		// A failing hook would hold up the session or the prompt: report and let it go on.
		if err := memoryHook(ctx, env, state, cmd, rest); err != nil {
			fmt.Fprintln(os.Stderr, "paddock memory "+cmd+":", err)
		}
		return 0, nil
	case "mcp":
		return 0, memoryMCP(ctx, env, state)
	case "sync":
		fs := flag.NewFlagSet("memory sync", flag.ContinueOnError)
		prune := fs.Bool("prune", false, "delete the disk copy of sessions idle "+memory.Idle.String()+", once verified")
		dry := fs.Bool("dry-run", false, "with --prune, list what would go")
		if err := fs.Parse(rest); err != nil {
			return 2, err
		}
		if err := memorySync(ctx, state, *prune, *dry, os.Stdout); err != nil {
			return 0, err
		}
		costIngest(ctx, state)
		return 0, nil
	case "search":
		return memorySearch(ctx, state, rest)
	case "read":
		return memoryRead(ctx, state, rest)
	case "sql":
		if len(rest) == 0 {
			return 2, errors.New("usage: paddock memory sql QUERY")
		}
		x, err := memory.OpenIndex(state)
		if err != nil {
			return 1, err
		}
		defer x.Close()
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		out, err := x.SQL(c, strings.Join(rest, " "), 1000, 2000)
		fmt.Print(out)
		return 0, err
	case "restore":
		if len(rest) != 2 {
			return 2, errors.New("usage: paddock memory restore HARNESS SESSION")
		}
		id, paths, err := memory.Revive(ctx, state, rest[0], rest[1])
		for _, p := range paths {
			fmt.Println(p)
		}
		if err == nil && id == "" {
			err = fmt.Errorf("no archived %s session %s", rest[0], rest[1])
		}
		return 0, err
	case "check":
		a, err := memory.OpenArchive(state, true)
		if err != nil {
			return 1, err
		}
		defer a.Close()
		start := time.Now()
		if err := a.Check(ctx); err != nil {
			return 1, err
		}
		fmt.Printf("archive ok: every chunk decodes to its recorded size (%s)\n", time.Since(start).Round(time.Second))
		return 0, nil
	case "status":
		return 0, memoryStatus(ctx, state, os.Stdout)
	}
	return 2, errors.New(memoryUsage)
}

func memoryHook(ctx context.Context, env sys.Env, state, cmd string, argv []string) error {
	fs := flag.NewFlagSet("memory "+cmd, flag.ContinueOnError)
	plain := fs.Bool("text", false, "print bare text, not hook JSON")
	noIndex := fs.Bool("no-index", false, "leave MEMORY.md out: the harness loads it itself")
	opening := fs.Bool("opening", false, "start with the session's opening context")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	in, err := memory.ReadHook(os.Stdin)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, hookDeadline)
	defer cancel()
	if cmd == "context" {
		text, err := memory.Opening(ctx, state, in, !*noIndex)
		if err != nil {
			return err
		}
		return memory.WriteHook(os.Stdout, "SessionStart", text, *plain)
	}
	text, x, err := memory.RecallFor(ctx, state, in)
	if x != nil {
		if x.Stale(ctx, memory.SyncTTL) {
			spawnSync(env, state, false)
		}
		x.Close()
	}
	if err != nil {
		return err
	}
	if *opening {
		head, err := memory.Opening(ctx, state, in, true)
		if err != nil {
			return err
		}
		text = strings.TrimSpace(head + "\n" + text)
	}
	event := in.Event
	if event == "" {
		event = "UserPromptSubmit"
	}
	return memory.WriteHook(os.Stdout, event, text, *plain)
}

// spawnSync starts a detached sync, at most every memory.SpawnGap; it never holds up a launch or a
// prompt. Prune only acts where the archive is writable: on the host.
func spawnSync(env sys.Env, state string, prune bool) {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	var args []string
	if prune {
		args = append(args, "--prune")
	}
	if err := memory.Spawn(state, exe, env.Environ(), time.Now(), args...); err != nil {
		fmt.Fprintln(os.Stderr, "paddock:", err)
	}
}

func memoryMCP(ctx context.Context, env sys.Env, state string) error {
	x, err := memory.OpenIndex(state)
	if err != nil {
		return err
	}
	defer x.Close()
	cwd, _ := os.Getwd()
	s := &memory.Server{Index: x, Project: memory.Project(cwd), Sync: func() { spawnSync(env, state, false) }}
	return s.Serve(ctx, os.Stdin, os.Stdout)
}

// costIngest reads the new transcript lines into the cost ledger. A failure is printed and never
// fails the sync.
func costIngest(ctx context.Context, state string) {
	st, err := cost.Ingest(ctx, state)
	if err != nil {
		fmt.Fprintln(os.Stderr, "paddock memory sync: cost ingest:", err)
		return
	}
	fmt.Fprintf(os.Stdout, "%s cost: %d requests, %d decisions, %d outcomes, %d interventions\n", time.Now().UTC().Format(time.RFC3339),
		st.Requests, st.Decisions, st.Outcomes, st.Interventions)
	for _, f := range st.Failed {
		fmt.Fprintln(os.Stderr, "paddock memory sync: cost ingest failed:", f)
	}
}

// memorySync archives what is new on disk (on the host), indexes it, and with prune deletes the
// disk copy of idle sessions. Prune waits for one complete archive sync.
func memorySync(ctx context.Context, state string, prune, dry bool, out io.Writer) error {
	logf := func(format string, a ...any) {
		fmt.Fprintf(out, "%s %s\n", time.Now().UTC().Format(time.RFC3339), fmt.Sprintf(format, a...))
	}
	unlock, ok, err := memory.RunLock(state)
	if err != nil {
		return err
	}
	if !ok {
		logf("another sync is running")
		return nil
	}
	defer unlock()
	var arc *memory.Archive
	writable := memory.Writable(state)
	if writable {
		if arc, err = memory.OpenArchive(state, false); err != nil {
			return err
		}
		defer arc.Close()
		start := time.Now()
		st, err := arc.Sync(ctx)
		if err != nil {
			return err
		}
		logf("archive: %d files of %d sessions, %d new bytes, %d rewritten, %d gone, %d failed in %s",
			st.Files, st.Sessions, st.Bytes, st.Rewrites, st.Gone, len(st.Failed), time.Since(start).Round(time.Millisecond))
		for _, f := range st.Failed {
			logf("archive failed: %s", f)
		}
		if len(st.Failed) == 0 && !memory.Archived(state) {
			if err := memory.MarkArchived(state); err != nil {
				return err
			}
		}
	} else if a, err := memory.OpenArchive(state, true); err == nil {
		arc = a
		defer arc.Close()
	}
	x, err := openIndexRebuilding(state, logf)
	if err != nil {
		return err
	}
	defer x.Close()
	start := time.Now()
	st, err := x.Sync(ctx, arc)
	if err != nil {
		return err
	}
	if st.Busy {
		logf("index: another process is indexing")
	} else {
		logf("index: %d sessions, %d turns, %d notes, %d reindexed, %d failed in %s",
			st.Sessions, st.Turns, st.Notes, st.Reindexed, len(st.Failed), time.Since(start).Round(time.Millisecond))
	}
	for _, f := range st.Failed {
		logf("index failed: %s", f)
	}
	if !prune || !writable {
		return nil
	}
	if !memory.Archived(state) {
		logf("prune: waits for one archive sync without failures")
		return nil
	}
	start = time.Now()
	pst, err := arc.Prune(ctx, memory.Idle, dry, out)
	if err != nil {
		return err
	}
	verb := "pruned"
	if dry {
		verb = "would prune"
	}
	logf("prune: %s %d files of %d sessions, %d bytes, %d failed in %s", verb, pst.Files, pst.Sessions, pst.Bytes,
		len(pst.Failed), time.Since(start).Round(time.Millisecond))
	for _, f := range pst.Failed {
		logf("prune failed: %s", f)
	}
	return nil
}

// openIndexRebuilding opens the index, moving a damaged one aside to rebuild from the
// transcripts and the archive.
func openIndexRebuilding(state string, logf func(string, ...any)) (*memory.Index, error) {
	x, err := memory.OpenIndex(state)
	if err == nil {
		return x, nil
	}
	aside := memory.IndexDir(state) + ".damaged-" + time.Now().UTC().Format("20060102T150405")
	logf("index unreadable (%v): moved to %s, rebuilding", err, aside)
	if rerr := os.Rename(memory.IndexDir(state), aside); rerr != nil {
		return nil, errors.Join(err, rerr)
	}
	return memory.OpenIndex(state)
}

func memorySearch(ctx context.Context, state string, argv []string) (int, error) {
	fs := flag.NewFlagSet("memory search", flag.ContinueOnError)
	all := fs.Bool("all", false, "every project, not only this one")
	limit := fs.Int("limit", 15, "hits")
	session := fs.String("session", "", "search inside one session")
	if err := fs.Parse(argv); err != nil {
		return 2, err
	}
	if fs.NArg() == 0 {
		return 2, errors.New("usage: paddock memory search [--all] [--limit N] [--session ID] QUERY...")
	}
	x, err := memory.OpenIndex(state)
	if err != nil {
		return 1, err
	}
	defer x.Close()
	cwd, _ := os.Getwd()
	scope := "project"
	if *all {
		scope = "all"
	}
	s := &memory.Server{Index: x, Project: memory.Project(cwd)}
	args := fmt.Sprintf(`{"query":%s,"scope":%q,"limit":%d,"session":%q}`, strconv.Quote(strings.Join(fs.Args(), " ")), scope, *limit, *session)
	out, err := s.Call(ctx, "search", []byte(args))
	fmt.Print(out)
	return 0, err
}

func memoryRead(ctx context.Context, state string, argv []string) (int, error) {
	fs := flag.NewFlagSet("memory read", flag.ContinueOnError)
	before := fs.Int("before", 5, "turns before SEQ")
	after := fs.Int("after", 15, "turns after SEQ")
	full := fs.Bool("full", false, "do not cut long turns")
	var pos []string
	for len(argv) > 0 {
		if err := fs.Parse(argv); err != nil {
			return 2, err
		}
		if fs.NArg() == 0 {
			break
		}
		pos, argv = append(pos, fs.Arg(0)), fs.Args()[1:]
	}
	if len(pos) == 0 || len(pos) > 2 {
		return 2, errors.New("usage: paddock memory read SESSION[#SEQ] [SEQ] [--before N] [--after N] [--full]")
	}
	session, seq := pos[0], 0
	if s, n, ok := strings.Cut(session, "#"); ok {
		session, pos = s, append(pos[:1], n)
	}
	if len(pos) == 2 {
		n, err := strconv.Atoi(pos[1])
		if err != nil {
			return 2, fmt.Errorf("memory read: seq %q", pos[1])
		}
		seq = n
	}
	x, err := memory.OpenIndex(state)
	if err != nil {
		return 1, err
	}
	defer x.Close()
	out, err := x.Read(ctx, session, seq, *before, *after, nil, *full)
	fmt.Print(out)
	return 0, err
}

func memoryStatus(ctx context.Context, state string, out io.Writer) error {
	if a, err := memory.OpenArchive(state, true); err == nil {
		t, err := a.Totals(ctx)
		a.Close()
		if err != nil {
			return err
		}
		ratio := 0.0
		if t.Stored > 0 {
			ratio = float64(t.Raw) / float64(t.Stored)
		}
		fmt.Fprintf(out, "archive  %s: %d sessions, %d files (%d off disk), %.2f GB raw in %.2f GB (%.1fx)\n",
			memory.ArchivePath(state), t.Sessions, t.Files, t.Pruned, float64(t.Raw)/1e9, float64(t.Stored)/1e9, ratio)
	} else {
		fmt.Fprintf(out, "archive  none yet: %v\n", err)
	}
	fmt.Fprintf(out, "full     %v (prune waits for it)\nprune    sessions idle %s leave the disk once verified\n", memory.Archived(state), memory.Idle)
	me, _ := filepath.Abs(memory.ArchivePath(state))
	for _, h := range []string{"claude", "omp"} {
		if c := memory.Claimant(state, h); c != "" && c != me {
			fmt.Fprintf(out, "owner    %s sessions belong to %s: this archive never prunes them\n", h, c)
		}
	}
	x, err := memory.OpenIndex(state)
	if err != nil {
		return err
	}
	defer x.Close()
	counts, err := x.SQL(ctx, `SELECT (SELECT count(*) FROM session) AS sessions, (SELECT count(*) FROM turn) AS turns,
		(SELECT count(*) FROM note) AS notes`, 1, 100)
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimSpace(counts), "\n")
	fmt.Fprintf(out, "index    %s: %s\nsynced   %s\nlog      %s\n", memory.IndexPath(state),
		strings.ReplaceAll(lines[len(lines)-1], "\t", " · "), x.Synced(ctx).Local().Format(time.RFC3339), memory.SyncLog(state))
	return nil
}

// resume lists past sessions of every agent, newest first or matching the query, restores the one
// picked when its transcript was pruned, and resumes it in its own directory.
func resume(ctx *agents.Ctx, a args) (int, error) {
	c := context.Background()
	x, err := memory.OpenIndex(ctx.State)
	if err != nil {
		return 1, err
	}
	defer x.Close()
	if arc, err := memory.OpenArchive(ctx.State, true); err == nil {
		x.Sync(c, arc)
		arc.Close()
	} else {
		x.Sync(c, nil)
	}
	var list []memory.SessionInfo
	if q := strings.Join(a.rest, " "); q != "" {
		hits, err := x.Search(c, memory.Query{Text: q, Limit: 20})
		if err != nil {
			return 1, err
		}
		for _, h := range hits {
			if h.Note {
				continue
			}
			info, err := x.SessionByID(c, h.Session)
			if err != nil {
				return 1, err
			}
			list = append(list, info)
		}
	} else {
		if list, err = x.Sessions(c, memory.Project(ctx.Cwd), "", 20); err != nil {
			return 1, err
		}
		if len(list) == 0 {
			if list, err = x.Sessions(c, "", "", 20); err != nil {
				return 1, err
			}
		}
	}
	if len(list) == 0 {
		return 1, errors.New("resume: no past sessions")
	}
	for i, s := range list {
		fmt.Fprintf(os.Stderr, "%2d  %s  %-6s  %.8s  %-50.50s  %s\n", i+1, s.Ended.Local().Format("2006-01-02 15:04"), s.Harness,
			s.Session, oneLine(s.Title), s.Cwd)
	}
	fmt.Fprint(os.Stderr, "resume which? ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || n < 1 || n > len(list) {
		return 2, fmt.Errorf("resume: pick 1 to %d", len(list))
	}
	s := list[n-1]
	if _, err := os.Stat(memory.DiskPath(s.Rel)); errors.Is(err, os.ErrNotExist) {
		if _, _, err := memory.Revive(c, ctx.State, s.Harness, s.Session); err != nil {
			return 1, err
		}
	}
	d, ok := agents.Named(s.Harness)
	if !ok {
		return 1, fmt.Errorf("resume: unknown agent %s", s.Harness)
	}
	if st, err := os.Stat(s.Cwd); err == nil && st.IsDir() {
		if err := os.Chdir(s.Cwd); err != nil {
			return 1, err
		}
		ctx.Cwd = s.Cwd
	}
	a.agent, a.cmd = d, ""
	a.rest = []string{"--resume", s.Session}
	return launch(ctx, a)
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
