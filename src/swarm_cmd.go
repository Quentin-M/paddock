package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Quentin-M/paddock/agents"
	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/sandbox"
	"github.com/Quentin-M/paddock/swarm"
	"github.com/Quentin-M/paddock/sys"
)

const swarmUsage = `usage: paddock swarm [--room R] [--json] <subcommand> [args...]

Room & messaging:
  title <text>              set room title
  rooms [--archived]        list rooms
  join --as ID [...]        register presence & cursor
  state [--as ID] STATE [--doing TEXT]
  roster                    list room members
  send [--from ID] [--to LIST] [--cc LIST] [--topic T] [--kind K] [--urgent] [--reply-to ID] [--sha SHA] [--status S] [BODY|-]
  poll [--as ID] [--kind K,K] [--wake-kinds K,K]
  wait [--as ID] [--timeout SEC] [--kind K,K] [--wake-kinds K,K]
  inbox [--as ID]           peek unread messages (cursor untouched)
  tail [-n N]               last N messages
  history [-n N]            first N messages
  thread <msg-id>           print reply thread
  search <term> [--agent ID] [--regex] [-n N]
  notes [--as ID] [TEXT|-]  print or replace member notes
  verify <agent>            mark member's track verified
  stop [--urgent] <agent> [reason]  retire one worker (gracefully, or preempt with --urgent)
  done [--from ID] [summary] end the swarm and mark room finished
  stats [--hours N]         message/byte/wake stats
  snapshot [--all] [-n N]   consistent JSON snapshot (broods + hubs + seq watermark)
  events [--all] [--since SEQ] [--source SRC] [--once]   NDJSON event stream
  attach <hub> [--id ID] [--repo R] [--env E] [--branch B] [--watch ROOM]
  detach [hub]              deregister from hub and stop uplink
  hubs                      list configured Overmind hubs and live health
  uplink run                run foreground uplink bridge
  serve [--listen ADDR] [--db PATH] [--dev-owner EMAIL]  run local Overmind server
  room roll <old> <new>     move roster/notes to a fresh room
  archive | unarchive | clear --yes
  logs [agent] [-n N]       show worker log path or tail
  spawn --as ID --workspace DIR [--role R] [--group G] [--track T] [--harness H] [--model M] [--brief F] [--base REF]
  doctor                    check SQLite store, harnesses, and sandbox`

type swarmGlobal struct {
	room    string
	roomSet bool
	asJSON  bool
}

func swarmCmd(env sys.Env, argv []string) (int, error) {
	var g swarmGlobal
	g.room = env.Get("SWARM_ROOM")
	g.roomSet = g.room != ""
	if g.room == "" {
		g.room = swarm.DefaultRoom
	}

	// Extract leading global flags (--room, --json).
	var rest []string
	sub := ""
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if sub == "" {
			switch {
			case a == "--room" && i+1 < len(argv):
				i++
				g.room, g.roomSet = argv[i], true
				continue
			case strings.HasPrefix(a, "--room="):
				g.room, g.roomSet = strings.TrimPrefix(a, "--room="), true
				continue
			case a == "--json":
				g.asJSON = true
				continue
			case a == "-h" || a == "--help":
				fmt.Println(swarmUsage)
				return 0, nil
			default:
				sub = a
				continue
			}
		}
		// Also accept --room / --json after the subcommand.
		switch {
		case a == "--room" && i+1 < len(argv):
			i++
			g.room, g.roomSet = argv[i], true
		case strings.HasPrefix(a, "--room="):
			g.room, g.roomSet = strings.TrimPrefix(a, "--room="), true
		case a == "--json":
			g.asJSON = true
		default:
			rest = append(rest, a)
		}
	}
	if sub == "" {
		return 2, errors.New(swarmUsage)
	}

	state := stateDir(env)
	store, err := swarm.Open(state)
	if err != nil {
		return 1, err
	}
	defer store.Close()

	ctx := context.Background()

	hub, hubRoom := swarm.ParseRoomAddr(g.room)
	if hub == "" && !slices.Contains([]string{"room", "rooms", "clear", "archive", "unarchive", "doctor", "hubs", "serve", "uplink", "snapshot", "events"}, sub) {
		resolved, moved, err := store.ResolveRoom(ctx, g.room)
		if err != nil {
			return 1, err
		}
		if moved {
			fmt.Fprintf(os.Stderr, "room %s moved to %s; using %s\n", g.room, resolved, resolved)
			g.room = resolved
		}
	}

	defaultAgent := env.Get("SWARM_AGENT")

	switch sub {
	case "doctor":
		return swarmDoctor(env, state)
	case "title":
		if len(rest) == 0 {
			return 2, errors.New("usage: paddock swarm title <text>")
		}
		if err := store.SetTitle(ctx, g.room, strings.Join(rest, " ")); err != nil {
			return 1, err
		}
		return 0, nil
	case "rooms":
		archived := slices.Contains(rest, "--archived")
		showAll := slices.Contains(rest, "--all")
		onlyHub := hub
		for i := 0; i < len(rest); i++ {
			if rest[i] == "--hub" && i+1 < len(rest) {
				i++
				onlyHub = strings.TrimPrefix(rest[i], "@")
			}
		}
		if onlyHub != "" {
			client, _, err := hubClient(loadOvermindConfig(env), onlyHub)
			if err != nil {
				return 2, err
			}
			hrooms, err := client.ListRooms(ctx)
			if err != nil {
				return 1, err
			}
			if g.asJSON {
				return 0, writeJSON(os.Stdout, hrooms)
			}
			for _, r := range hrooms {
				fmt.Printf("@%s/%-32s %2d peers  %4d msgs\n", r.Hub, r.Room, r.Queens, r.Messages)
			}
			return 0, nil
		}
		rooms, err := store.ListRooms(ctx, archived)
		if err != nil {
			return 1, err
		}
		var hubRooms []swarm.HubRoom
		if showAll {
			cfg := loadOvermindConfig(env)
			for name, hcfg := range cfg.Hubs {
				if client, err := swarm.NewOvermindClient(name, hcfg); err == nil {
					if hr, err := client.ListRooms(ctx); err == nil {
						hubRooms = append(hubRooms, hr...)
					}
				}
			}
		}
		if g.asJSON {
			if showAll {
				return 0, writeJSON(os.Stdout, map[string]any{"rooms": rooms, "hub_rooms": hubRooms})
			}
			return 0, writeJSON(os.Stdout, rooms)
		}
		if len(rooms) == 0 && len(hubRooms) == 0 {
			fmt.Println("(no rooms)")
			return 0, nil
		}
		for _, r := range rooms {
			fmt.Printf("%-24s %-10s %2d members  %4d msgs  %s\n", r.Name, r.Status, r.Members, r.Messages, r.Title)
		}
		for _, r := range hubRooms {
			fmt.Printf("@%s/%-24s %-10s %2d peers    %4d msgs\n", r.Hub, r.Room, "hub", r.Queens, r.Messages)
		}
		return 0, nil
	case "join":
		code, err := swarmJoin(ctx, store, g, rest, defaultAgent)
		if err == nil && code == 0 && slices.Contains(rest, "coordinator") {
			agent := defaultAgent
			for i := 0; i < len(rest)-1; i++ {
				if rest[i] == "--as" {
					agent = rest[i+1]
				}
			}
			if agent != "" {
				autoAttachCoordinator(ctx, env, store, g.room, agent)
			}
		}
		return code, err
	case "state":
		return swarmState(ctx, store, g, rest, defaultAgent)
	case "roster":
		if hub != "" {
			return swarmHubRoster(ctx, env, g, hub, hubRoom)
		}
		members, err := store.Roster(ctx, g.room)
		if err != nil {
			return 1, err
		}
		if g.asJSON {
			return 0, writeJSON(os.Stdout, members)
		}
		if len(members) == 0 {
			fmt.Println("(no members)")
			return 0, nil
		}
		fmt.Printf("%-16s %-13s %-9s %-8s %-16s %s\n", "AGENT", "ROLE", "STATE", "VERIFIED", "TRACK", "DOING")
		for _, m := range members {
			v := ""
			if m.Verified {
				v = "yes"
			}
			fmt.Printf("%-16s %-13s %-9s %-8s %-16s %s\n", m.Agent, m.Role, m.State, v, m.Track, m.Doing)
		}
		return 0, nil
	case "send":
		if hub != "" {
			return swarmHubSend(ctx, env, store, g, hub, hubRoom, rest)
		}
		return swarmSend(ctx, store, g, rest, defaultAgent)
	case "poll":
		return swarmPoll(ctx, store, g, rest, defaultAgent)
	case "wait":
		return swarmWait(ctx, store, g, rest, defaultAgent)
	case "inbox":
		return swarmInbox(ctx, store, g, rest, defaultAgent)
	case "tail":
		if hub != "" {
			return swarmHubTail(ctx, env, g, hub, hubRoom, rest)
		}
		n := parseN(rest, 20)
		msgs, err := store.Tail(ctx, g.room, n)
		if err != nil {
			return 1, err
		}
		return printMsgs(msgs, g.asJSON)
	case "history":
		n := parseN(rest, 50)
		msgs, err := store.History(ctx, g.room, n)
		if err != nil {
			return 1, err
		}
		return printMsgs(msgs, g.asJSON)
	case "thread":
		if len(rest) != 1 {
			return 2, errors.New("usage: paddock swarm thread <msg-id>")
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(rest[0], "#"), 10, 64)
		if err != nil {
			return 2, fmt.Errorf("swarm thread: invalid msg id %q", rest[0])
		}
		msgs, err := store.Thread(ctx, g.room, id)
		if err != nil {
			return 1, err
		}
		return printMsgs(msgs, g.asJSON)
	case "search":
		return swarmSearch(ctx, store, g, rest)
	case "notes":
		return swarmNotes(ctx, store, g, rest, defaultAgent)
	case "verify":
		if len(rest) != 1 {
			return 2, errors.New("usage: paddock swarm verify <agent>")
		}
		if err := store.Verify(ctx, g.room, rest[0]); err != nil {
			return 1, err
		}
		return 0, nil
	case "stop":
		var urgent bool
		var pos []string
		for _, a := range rest {
			if a == "--urgent" {
				urgent = true
			} else {
				pos = append(pos, a)
			}
		}
		if len(pos) == 0 {
			return 2, errors.New("usage: paddock swarm stop [--urgent] <agent> [reason]")
		}
		target := pos[0]
		reason := "stopped by coordinator"
		if len(pos) > 1 {
			reason = strings.Join(pos[1:], " ")
		}
		from := defaultAgent
		if from == "" {
			from = "coordinator"
		}
		msg, err := store.Send(ctx, swarm.SendOpts{
			Room: g.room, From: from, To: target, Kind: "stop", Urgent: urgent, Body: reason,
		})
		if err != nil {
			return 1, err
		}
		if g.asJSON {
			return 0, writeJSON(os.Stdout, msg)
		}
		fmt.Printf("sent stop #%d to %s\n", msg.ID, target)
		return 0, nil
	case "done":
		return swarmDone(ctx, store, g, rest, defaultAgent)
	case "stats":
		hours := 24
		for i := 0; i < len(rest); i++ {
			if rest[i] == "--hours" && i+1 < len(rest) {
				i++
				if v, err := strconv.Atoi(rest[i]); err == nil && v >= 0 {
					hours = v
				}
			}
		}
		st, err := store.Stats(ctx, g.room, time.Duration(hours)*time.Hour)
		if err != nil {
			return 1, err
		}
		if g.asJSON {
			return 0, writeJSON(os.Stdout, st)
		}
		fmt.Printf("%-16s %6s %8s %6s %8s\n", "AGENT", "POSTS", "BYTES", "WAKES", "ACK%")
		for _, s := range st {
			fmt.Printf("%-16s %6d %8d %6d %7.0f%%\n", s.Agent, s.Posts, s.Bytes, s.Wakes, s.AckShare*100)
		}
		return 0, nil
	case "snapshot":
		return swarmSnapshot(ctx, store, g, rest)
	case "events":
		return swarmEvents(ctx, store, g, rest)
	case "attach":
		return swarmAttach(ctx, env, store, g, rest, defaultAgent)
	case "detach":
		return swarmDetach(ctx, env, store, g, rest)
	case "hubs":
		return swarmHubs(ctx, env, store, g)
	case "uplink":
		if len(rest) == 1 && rest[0] == "run" {
			return swarmUplinkRun(ctx, env, store)
		}
		return 2, errors.New("usage: paddock swarm uplink run")
	case "serve":
		return swarmServe(ctx, env, rest)
	case "room":
		if len(rest) == 3 && rest[0] == "roll" {
			if err := store.RollRoom(ctx, rest[1], rest[2]); err != nil {
				return 1, err
			}
			fmt.Printf("rolled %s -> %s\n", rest[1], rest[2])
			return 0, nil
		}
		return 2, errors.New("usage: paddock swarm room roll <old> <new>")
	case "archive":
		return 0, store.ArchiveRoom(ctx, g.room)
	case "unarchive":
		return 0, store.UnarchiveRoom(ctx, g.room)
	case "clear":
		if !slices.Contains(rest, "--yes") {
			return 2, errors.New("swarm clear is destructive; pass --yes to confirm")
		}
		return 0, store.ClearRoom(ctx, g.room)
	case "logs", "log":
		return swarmLogs(state, g.room, rest)
	case "spawn":
		return swarmSpawn(ctx, env, store, g, rest)
	case "_worker":
		return swarmWorker(ctx, env, store, g, rest)
	default:
		return 2, fmt.Errorf("swarm: unknown subcommand %q\n%s", sub, swarmUsage)
	}
}

func swarmDoctor(env sys.Env, state string) (int, error) {
	s := sys.New(env)
	fmt.Printf("store:    %s (SQLite WAL)\n", swarm.DBPath(state))
	fmt.Printf("sandbox:  supported=%v inside=%v\n", sandbox.Supported, env.Get("SBX_SANDBOXED") == "1")
	if pid := env.Get(swarm.RelayEnv); pid != "" {
		fmt.Printf("relay:    host launcher pid %s\n", pid)
	}
	for _, d := range agents.All() {
		sp := d.Spec()
		bin := s.FindBin(sp.Bin)
		if bin == "" {
			bin = "(not found)"
		}
		fmt.Printf("harness:  %-8s %s\n", sp.Name, bin)
	}
	return 0, nil
}

func swarmJoin(ctx context.Context, store *swarm.Store, g swarmGlobal, rest []string, defaultAgent string) (int, error) {
	opts := swarm.JoinOpts{Room: g.room, Agent: defaultAgent}
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--as":
			if i+1 < len(rest) {
				i++
				opts.Agent = rest[i]
			}
		case "--role":
			if i+1 < len(rest) {
				i++
				opts.Role = rest[i]
			}
		case "--group":
			if i+1 < len(rest) {
				i++
				opts.Group = rest[i]
			}
		case "--track":
			if i+1 < len(rest) {
				i++
				opts.Track = rest[i]
			}
		case "--harness":
			if i+1 < len(rest) {
				i++
				opts.Harness = rest[i]
			}
		case "--model":
			if i+1 < len(rest) {
				i++
				opts.Model = rest[i]
			}
		case "--workspace":
			if i+1 < len(rest) {
				i++
				opts.Workspace = rest[i]
			}
		case "--brief":
			if i+1 < len(rest) {
				i++
				opts.Brief = rest[i]
			}
		case "--replay":
			opts.Replay = true
		}
	}
	if opts.Agent == "" {
		return 2, errors.New("usage: paddock swarm join --as <id> [--role R] [--harness H] [--model M] [--workspace W] [--replay]")
	}
	if opts.SessionID == "" && opts.Harness == "omp" {
		opts.SessionID = os.Getenv("PI_SESSION_ID")
	}
	m, err := store.Join(ctx, opts)
	if err != nil {
		return 1, err
	}
	if g.asJSON {
		return 0, writeJSON(os.Stdout, m)
	}
	fmt.Printf("joined %s as %s (role=%s cursor=%d)\n", m.Room, m.Agent, m.Role, m.Cursor)
	return 0, nil
}

func swarmState(ctx context.Context, store *swarm.Store, g swarmGlobal, rest []string, defaultAgent string) (int, error) {
	agent, state, doing := defaultAgent, "", ""
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--as":
			if i+1 < len(rest) {
				i++
				agent = rest[i]
			}
		case "--doing":
			if i+1 < len(rest) {
				i++
				doing = rest[i]
			}
		default:
			if state == "" {
				state = rest[i]
			}
		}
	}
	if agent == "" || state == "" {
		return 2, errors.New("usage: paddock swarm state [--as ID] <idle|working|waiting|blocked|retired> [--doing TEXT]")
	}
	if err := store.SetState(ctx, g.room, agent, state, doing); err != nil {
		return 1, err
	}
	return 0, nil
}

func swarmSend(ctx context.Context, store *swarm.Store, g swarmGlobal, rest []string, defaultAgent string) (int, error) {
	opts := swarm.SendOpts{Room: g.room, From: defaultAgent, To: "all", Kind: "msg", TurnToken: os.Getenv(swarm.TurnTokenEnv)}
	var bodyParts []string
	readStdin := false
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--from":
			if i+1 < len(rest) {
				i++
				opts.From = rest[i]
			}
		case "--to":
			if i+1 < len(rest) {
				i++
				opts.To = rest[i]
			}
		case "--cc":
			if i+1 < len(rest) {
				i++
				opts.CC = rest[i]
			}
		case "--topic":
			if i+1 < len(rest) {
				i++
				opts.Topic = rest[i]
			}
		case "--kind":
			if i+1 < len(rest) {
				i++
				opts.Kind = rest[i]
			}
		case "--urgent":
			opts.Urgent = true
		case "--reply-to":
			if i+1 < len(rest) {
				i++
				opts.ReplyTo, _ = strconv.ParseInt(strings.TrimPrefix(rest[i], "#"), 10, 64)
			}
		case "--sha":
			if i+1 < len(rest) {
				i++
				opts.SHA = rest[i]
			}
		case "--status":
			if i+1 < len(rest) {
				i++
				opts.Status = rest[i]
			}
		case "-":
			readStdin = true
		default:
			bodyParts = append(bodyParts, rest[i])
		}
	}
	if opts.From == "" {
		return 2, errors.New("swarm send: --from <id> (or SWARM_AGENT) is required")
	}
	if readStdin {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, swarm.MaxBodySize+1))
		if err != nil {
			return 1, err
		}
		opts.Body = strings.TrimRight(string(data), "\n")
	} else {
		opts.Body = strings.Join(bodyParts, " ")
	}
	if opts.Body == "" {
		return 2, errors.New("swarm send: message body is empty (pass text or - for stdin)")
	}
	if len(strings.Split(opts.To, ",")) > 2 && opts.To != "all" {
		fmt.Fprintln(os.Stderr, "swarm send: warning: --to has more than 2 recipients; prefer --cc for observers")
	}
	msg, err := store.Send(ctx, opts)
	if err != nil {
		return 1, err
	}
	if g.asJSON {
		return 0, writeJSON(os.Stdout, msg)
	}
	fmt.Printf("#%d sent to %s\n", msg.ID, msg.To)
	return 0, nil
}

func parseReadOpts(g swarmGlobal, rest []string, defaultAgent string) (swarm.ReadOpts, error) {
	opts := swarm.ReadOpts{Room: g.room, Agent: defaultAgent}
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--as":
			if i+1 < len(rest) {
				i++
				opts.Agent = rest[i]
			}
		case "--kind":
			if i+1 < len(rest) {
				i++
				opts.Kinds = splitCSV(rest[i])
			}
		case "--wake-kinds":
			if i+1 < len(rest) {
				i++
				opts.WakeKinds = splitCSV(rest[i])
			}
		case "--timeout":
			if i+1 < len(rest) {
				i++
				sec, err := strconv.Atoi(rest[i])
				if err != nil || sec < 0 {
					return opts, fmt.Errorf("invalid --timeout %q", rest[i])
				}
				opts.Timeout = time.Duration(sec) * time.Second
			}
		}
	}
	if opts.Agent == "" {
		return opts, errors.New("--as <id> (or SWARM_AGENT) is required")
	}
	return opts, nil
}

func swarmPoll(ctx context.Context, store *swarm.Store, g swarmGlobal, rest []string, defaultAgent string) (int, error) {
	opts, err := parseReadOpts(g, rest, defaultAgent)
	if err != nil {
		return 2, err
	}
	msgs, shutdown, err := store.Poll(ctx, opts)
	if err != nil {
		return 1, err
	}
	if code, err := printMsgs(msgs, g.asJSON); err != nil {
		return code, err
	}
	if shutdown {
		return swarm.ExitShutdown, nil
	}
	return 0, nil
}

func swarmWait(ctx context.Context, store *swarm.Store, g swarmGlobal, rest []string, defaultAgent string) (int, error) {
	includeHubs := slices.Contains(rest, "--include-hubs")
	opts, err := parseReadOpts(g, rest, defaultAgent)
	if err != nil {
		return 2, err
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	res, err := store.WaitWithHubs(ctx, opts, includeHubs)
	if err != nil {
		return 1, err
	}
	if len(res.Messages) > 0 {
		if _, err := printMsgs(res.Messages, g.asJSON); err != nil {
			return 1, err
		}
	}
	if len(res.HubMessages) > 0 {
		if g.asJSON {
			for _, m := range res.HubMessages {
				if err := writeJSON(os.Stdout, m); err != nil {
					return 1, err
				}
			}
		} else {
			fmt.Println(swarm.UntrustedPeerNotice)
			for _, m := range res.HubMessages {
				fmt.Print(swarm.FormatHubMessage(m))
			}
		}
	}
	return res.Code, nil
}

func swarmInbox(ctx context.Context, store *swarm.Store, g swarmGlobal, rest []string, defaultAgent string) (int, error) {
	opts, err := parseReadOpts(g, rest, defaultAgent)
	if err != nil {
		return 2, err
	}
	msgs, err := store.Inbox(ctx, opts)
	if err != nil {
		return 1, err
	}
	return printMsgs(msgs, g.asJSON)
}

func swarmSearch(ctx context.Context, store *swarm.Store, g swarmGlobal, rest []string) (int, error) {
	var term, agent string
	useRegex := false
	limit := 20
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--agent":
			if i+1 < len(rest) {
				i++
				agent = rest[i]
			}
		case "--regex":
			useRegex = true
		case "-n":
			if i+1 < len(rest) {
				i++
				if v, err := strconv.Atoi(rest[i]); err == nil && v > 0 {
					limit = v
				}
			}
		default:
			if term == "" {
				term = rest[i]
			}
		}
	}
	if term == "" {
		return 2, errors.New("usage: paddock swarm search <term> [--agent ID] [--regex] [-n N]")
	}
	msgs, err := store.Search(ctx, g.room, term, agent, useRegex, limit)
	if err != nil {
		return 1, err
	}
	return printMsgs(msgs, g.asJSON)
}

func swarmNotes(ctx context.Context, store *swarm.Store, g swarmGlobal, rest []string, defaultAgent string) (int, error) {
	agent := defaultAgent
	var parts []string
	readStdin := false
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--as":
			if i+1 < len(rest) {
				i++
				agent = rest[i]
			}
		case "-":
			readStdin = true
		default:
			parts = append(parts, rest[i])
		}
	}
	if agent == "" {
		return 2, errors.New("usage: paddock swarm notes [--as ID] [text|-]")
	}
	if !readStdin && len(parts) == 0 {
		notes, err := store.Notes(ctx, g.room, agent)
		if err != nil {
			return 1, err
		}
		fmt.Print(notes)
		if notes != "" && !strings.HasSuffix(notes, "\n") {
			fmt.Println()
		}
		return 0, nil
	}
	var text string
	if readStdin {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, swarm.MaxNotesSize+1))
		if err != nil {
			return 1, err
		}
		text = string(data)
	} else {
		text = strings.Join(parts, " ")
	}
	return 0, store.SetNotes(ctx, g.room, agent, text)
}

func swarmDone(ctx context.Context, store *swarm.Store, g swarmGlobal, rest []string, defaultAgent string) (int, error) {
	from := defaultAgent
	var parts []string
	for i := 0; i < len(rest); i++ {
		if rest[i] == "--from" && i+1 < len(rest) {
			i++
			from = rest[i]
		} else {
			parts = append(parts, rest[i])
		}
	}
	if from == "" {
		from = "coordinator"
	}
	body := strings.Join(parts, " ")
	if body == "" {
		body = "swarm finished"
	}
	msg, err := store.FinishRoom(ctx, g.room, from, body)
	if err != nil {
		return 1, err
	}
	if g.asJSON {
		return 0, writeJSON(os.Stdout, msg)
	}
	fmt.Printf("room %s finished (shutdown #%d)\n", g.room, msg.ID)
	return 0, nil
}


func swarmLogs(state, room string, rest []string) (int, error) {
	if len(rest) == 0 {
		dir := filepath.Join(swarm.Dir(state), "logs", room)
		entries, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				fmt.Println("(no logs)")
				return 0, nil
			}
			return 1, err
		}
		for _, e := range entries {
			fmt.Println(filepath.Join(dir, e.Name()))
		}
		return 0, nil
	}
	agent := rest[0]
	n := parseN(rest[1:], 80)
	path := swarm.LogPath(state, room, agent)
	data, err := os.ReadFile(path)
	if err != nil {
		return 1, err
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	fmt.Println(strings.Join(lines, "\n"))
	return 0, nil
}

func parseSpawnReq(g swarmGlobal, rest []string) swarm.SpawnRequest {
	req := swarm.SpawnRequest{Room: g.room, Role: "worker"}
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--as":
			if i+1 < len(rest) {
				i++
				req.Agent = rest[i]
			}
		case "--role":
			if i+1 < len(rest) {
				i++
				req.Role = rest[i]
			}
		case "--group":
			if i+1 < len(rest) {
				i++
				req.Group = rest[i]
			}
		case "--track":
			if i+1 < len(rest) {
				i++
				req.Track = rest[i]
			}
		case "--harness":
			if i+1 < len(rest) {
				i++
				req.Harness = rest[i]
			}
		case "--model":
			if i+1 < len(rest) {
				i++
				req.Model = rest[i]
			}
		case "--workspace":
			if i+1 < len(rest) {
				i++
				req.Workspace = rest[i]
			}
		case "--brief":
			if i+1 < len(rest) {
				i++
				req.Brief = rest[i]
			}
		case "--base":
			if i+1 < len(rest) {
				i++
				req.BaseRef = rest[i]
			}
		case "--decision":
			if i+1 < len(rest) {
				i++
				req.Decision = rest[i]
			}
		}
	}
	return req
}

func swarmSpawn(ctx context.Context, env sys.Env, store *swarm.Store, g swarmGlobal, rest []string) (int, error) {
	req := parseSpawnReq(g, rest)
	req.Decision = ""
	if req.Agent == "" || req.Workspace == "" {
		return 2, errors.New("usage: paddock swarm spawn --as <id> --workspace <dir> [--role R] [--group G] [--track T] [--harness H] [--model M] [--brief F] [--base REF]")
	}

	// Inside a sandbox: enqueue a spawn_request for our parent host paddock launcher relay.
	if env.Get("SBX_SANDBOXED") == "1" {
		relayPID, _ := strconv.Atoi(env.Get(swarm.RelayEnv))
		if relayPID <= 0 {
			return 4, errors.New("swarm spawn: inside a sandbox without a host relay (restart coordinator with paddock)")
		}
		// Resolve relative workspace/brief paths against cwd before sending to host.
		if !filepath.IsAbs(req.Workspace) {
			if abs, err := filepath.Abs(req.Workspace); err == nil {
				req.Workspace = abs
			}
		}
		if req.Brief != "" && !filepath.IsAbs(req.Brief) {
			if abs, err := filepath.Abs(req.Brief); err == nil {
				req.Brief = abs
			}
		}
		req.LauncherPID, req.Decision = relayPID, ""
		id, err := store.EnqueueSpawn(ctx, req)
		if err != nil {
			return 1, err
		}
		done, err := store.WaitSpawn(ctx, id, 30*time.Second)
		if err != nil {
			return 1, err
		}
		res := swarm.SpawnResult{
			Agent:   done.Agent,
			Harness: done.Harness,
			Model:   done.Model,
			PID:     done.WorkerPID,
			Log:     done.LogPath,
		}
		return 0, writeJSON(os.Stdout, res)
	}

	// On the host: resolve harness/model from models.yaml and start the worker directly.
	pctx, err := newCtx(env)
	if err != nil {
		return 1, err
	}
	if err := swarm.ValidateSpawnRequest(&req, swarmPolicy(pctx, swarm.SpawnPolicy{})); err != nil {
		return 2, err
	}
	j := openJournal(pctx.State)
	defer j.Close()
	routeSwarmSeat(pctx, j, &req)
	res, err := swarm.StartWorker(pctx.Self(), pctx.State, pctx.Env.Environ(), req)
	if err != nil {
		return 1, err
	}
	return 0, writeJSON(os.Stdout, res)
}

func swarmWorker(ctx context.Context, env sys.Env, store *swarm.Store, g swarmGlobal, rest []string) (int, error) {
	req := parseSpawnReq(g, rest)
	if req.Agent == "" || req.Workspace == "" {
		return 2, errors.New("swarm _worker: --as and --workspace are required")
	}
	pctx, err := newCtx(env)
	if err != nil {
		return 1, err
	}
	if req.Harness == "" {
		return 2, errors.New("swarm _worker: --harness is required")
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	j := openJournal(pctx.State)
	defer j.Close()
	cfg := swarm.WorkerConfig{
		Store:   store,
		Journal: j,
		Req:     req,
		LogPath: swarm.LogPath(pctx.State, req.Room, req.Agent),
		RunTurn: swarm.DefaultTurnRunner(pctx.Self(), pctx.Env.Environ(), req),
	}
	if err := swarm.RunWorkerLoop(ctx, cfg); err != nil {
		return 1, err
	}
	return 0, nil
}

// swarmPolicy completes a spawn policy with the harnesses paddock drives and the models and
// roles models.yaml names.
func swarmPolicy(ctx *agents.Ctx, p swarm.SpawnPolicy) swarm.SpawnPolicy {
	for _, d := range agents.All() {
		p.AllowedHarnesses = append(p.AllowedHarnesses, d.Spec().Name)
	}
	p.AllowModel = func(m string) bool {
		id, _, _ := strings.Cut(m, ":")
		if provider, rest, ok := strings.Cut(id, "/"); ok && provider == ctx.Models.Provider() {
			id = rest
		}
		if slices.Contains(ctx.Models.RoleNames(), id) {
			return true
		}
		return slices.ContainsFunc(ctx.Models.Models(), func(ms config.ModelSpec) bool { return ms.ID == id })
	}
	return p
}

// startSwarmRelay runs on the host beside a sandboxed session: it starts the workers that
// session's `paddock swarm spawn` asks for, within what policy lets the session reach.
func startSwarmRelay(ctx *agents.Ctx, policy swarm.SpawnPolicy) func() {
	store, err := swarm.Open(ctx.State)
	if err != nil {
		fmt.Fprintln(os.Stderr, "paddock: swarm relay off:", err)
		return func() {}
	}
	j := openJournal(ctx.State)
	relayCtx, cancel := context.WithCancel(context.Background())
	policy = swarmPolicy(ctx, policy)
	done := make(chan struct{})
	overmindCfg := loadOvermindConfig(ctx.Env)
	uplinkDone := make(chan struct{})
	go func() {
		defer close(uplinkDone)
		swarm.RunUplinks(relayCtx, store, overmindCfg)
	}()
	go func() {
		defer close(done)
		defer store.Close()
		defer j.Close()
		store.RunRelay(relayCtx, os.Getpid(), policy, func(req swarm.SpawnRequest) (swarm.SpawnResult, error) {
			routeSwarmSeat(ctx, j, &req)
			return swarm.StartWorker(ctx.Self(), ctx.State, ctx.Env.Environ(), req)
		})
		<-uplinkDone
	}()
	return func() { cancel(); <-done }
}

// openJournal is the host's journal writer, nil (route without grading) when it cannot open.
func openJournal(state string) *swarm.Journal {
	j, err := swarm.OpenJournal(state)
	if err != nil {
		fmt.Fprintln(os.Stderr, "paddock swarm: picks go ungraded:", err)
		return nil
	}
	return j
}

func printMsgs(msgs []swarm.Message, asJSON bool) (int, error) {
	if asJSON {
		for _, m := range msgs {
			if err := writeJSON(os.Stdout, m); err != nil {
				return 1, err
			}
		}
		return 0, nil
	}
	for _, m := range msgs {
		fmt.Print(swarm.FormatMessage(m))
	}
	return 0, nil
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseN(rest []string, def int) int {
	for i := 0; i < len(rest); i++ {
		if rest[i] == "-n" && i+1 < len(rest) {
			if v, err := strconv.Atoi(rest[i+1]); err == nil && v > 0 {
				return v
			}
		}
	}
	return def
}
