package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/Quentin-M/paddock/cost"
	"github.com/Quentin-M/paddock/swarm"
	"github.com/Quentin-M/paddock/sys"
)

func loadOvermindConfig(env sys.Env) swarm.OvermindConfig {
	var paths []string
	if p := env.Get("PADDOCK_SWARM_CONFIG"); p != "" {
		paths = append(paths, p)
	}
	home := env.Get("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home != "" {
		paths = append(paths, filepath.Join(home, ".paddock", "config", "swarm.yaml"))
	}
	for _, p := range paths {
		cfg, err := swarm.LoadOvermindConfig(p)
		if err == nil && (len(cfg.Hubs) > 0 || cfg.Server.Listen != "" || cfg.Server.DevOwner != "") {
			return cfg
		}
	}
	return swarm.OvermindConfig{}
}

func hubClient(cfg swarm.OvermindConfig, hub string) (*swarm.OvermindClient, swarm.HubConfig, error) {
	hcfg, ok := cfg.Hubs[hub]
	if !ok {
		return nil, swarm.HubConfig{}, fmt.Errorf("swarm: hub %q not configured in ~/.paddock/config/swarm.yaml", hub)
	}
	c, err := swarm.NewOvermindClient(hub, hcfg)
	return c, hcfg, err
}

func gitRemoteAndBranch(dir string) (repo, branch string) {
	if out, err := exec.Command("git", "-C", dir, "remote", "get-url", "origin").Output(); err == nil {
		raw := strings.TrimSpace(string(out))
		raw = strings.TrimSuffix(raw, ".git")
		if _, after, ok := strings.Cut(raw, "github.com:"); ok {
			repo = after
		} else if _, after, ok := strings.Cut(raw, "github.com/"); ok {
			repo = after
		}
	}
	if out, err := exec.Command("git", "-C", dir, "branch", "--show-current").Output(); err == nil {
		branch = strings.TrimSpace(string(out))
	}
	return repo, branch
}

func autoAttachCoordinator(ctx context.Context, env sys.Env, store *swarm.Store, localRoom, agent string) {
	cfg := loadOvermindConfig(env)
	if len(cfg.Hubs) == 0 {
		return
	}
	cwd, err := os.Getwd()
	if err != nil {
		return
	}
	repo, branch := gitRemoteAndBranch(cwd)
	if repo == "" {
		return
	}
	matches := cfg.MatchAutoAttach(repo)
	if len(matches) == 0 {
		return
	}
	existing, _ := store.GetUplinks(ctx, localRoom)
	for _, m := range matches {
		already := false
		for _, u := range existing {
			if u.Hub == m.Hub && u.Active {
				already = true
				break
			}
		}
		if already {
			continue
		}
		qid := swarm.ExpandQueenID(m.Cfg.DefaultID, localRoom)
		if qid == "" {
			continue
		}
		u := swarm.Uplink{
			LocalRoom:  localRoom,
			Hub:        m.Hub,
			QueenID:    qid,
			Agent:      agent,
			Repos:      []string{repo},
			Env:        m.Rule.Env,
			Branch:     branch,
			WatchRooms: m.Rule.Rooms,
			WakeKinds:  m.Rule.WakeKinds,
			Status:     "working",
		}
		if client, err := swarm.NewOvermindClient(m.Hub, m.Cfg); err == nil {
			if _, err := client.PutQueen(ctx, qid, swarm.QueenPayload{
				Repos: u.Repos, Branch: u.Branch, Env: u.Env, Status: u.Status,
			}); err != nil {
				fmt.Fprintf(os.Stderr, "swarm auto-attach @%s: %v\n", m.Hub, err)
			}
		}
		_, _ = store.UpsertUplink(ctx, u)
	}
}

func swarmSnapshot(ctx context.Context, store *swarm.Store, g swarmGlobal, rest []string) (int, error) {
	all := !g.roomSet
	noUsage := false
	for _, a := range rest {
		switch a {
		case "--all":
			all = true
		case "--no-usage":
			noUsage = true
		}
	}
	var meter swarm.Meter
	if !noUsage {
		meter = cost.NewMeter().Session
	}
	snap, err := store.LoadSnapshot(ctx, swarm.SnapshotOpts{
		Room:     g.room,
		All:      all,
		MsgLimit: parseN(rest, 50),
	}, meter)
	if err != nil {
		return 1, err
	}
	return 0, writeJSON(os.Stdout, snap)
}

func swarmEvents(ctx context.Context, store *swarm.Store, g swarmGlobal, rest []string) (int, error) {
	opts := swarm.EventsOpts{Follow: true}
	if g.roomSet {
		opts.Room = g.room
	}
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--all":
			opts.Room = ""
		case "--once":
			opts.Follow = false
		case "--since":
			if i+1 < len(rest) {
				i++
				v, err := strconv.ParseInt(rest[i], 10, 64)
				if err != nil || v < 0 {
					return 2, fmt.Errorf("swarm events: invalid --since %q", rest[i])
				}
				opts.Since = v
			}
		case "--source":
			if i+1 < len(rest) {
				i++
				opts.Source = rest[i]
			}
		}
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := store.StreamEvents(ctx, opts, func(ev swarm.Event) error {
		return writeJSON(os.Stdout, ev)
	}); err != nil {
		return 1, err
	}
	return 0, nil
}

func swarmAttach(ctx context.Context, env sys.Env, store *swarm.Store, g swarmGlobal, rest []string, defaultAgent string) (int, error) {
	if len(rest) == 0 {
		return 2, errors.New("usage: paddock swarm attach <hub> [--id QUEEN_ID] [--repo R]... [--env E] [--branch B] [--summary S] [--touching T]... [--watch ROOM]... [--wake-kinds K,K] [--as AGENT]")
	}
	hub := strings.TrimPrefix(rest[0], "@")
	cfg := loadOvermindConfig(env)
	client, hcfg, err := hubClient(cfg, hub)
	if err != nil {
		return 2, err
	}
	u := swarm.Uplink{
		LocalRoom: g.room,
		Hub:       hub,
		Agent:     defaultAgent,
		Status:    "working",
	}
	if u.Agent == "" {
		u.Agent = "coordinator"
	}
	for i := 1; i < len(rest); i++ {
		switch rest[i] {
		case "--id":
			if i+1 < len(rest) {
				i++
				u.QueenID = rest[i]
			}
		case "--as":
			if i+1 < len(rest) {
				i++
				u.Agent = rest[i]
			}
		case "--repo":
			if i+1 < len(rest) {
				i++
				u.Repos = append(u.Repos, rest[i])
			}
		case "--env":
			if i+1 < len(rest) {
				i++
				u.Env = rest[i]
			}
		case "--branch":
			if i+1 < len(rest) {
				i++
				u.Branch = rest[i]
			}
		case "--summary":
			if i+1 < len(rest) {
				i++
				u.Summary = rest[i]
			}
		case "--touching":
			if i+1 < len(rest) {
				i++
				u.Touching = append(u.Touching, rest[i])
			}
		case "--watch":
			if i+1 < len(rest) {
				i++
				u.WatchRooms = append(u.WatchRooms, rest[i])
			}
		case "--wake-kinds":
			if i+1 < len(rest) {
				i++
				u.WakeKinds = splitCSV(rest[i])
			}
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		repo, branch := gitRemoteAndBranch(cwd)
		if len(u.Repos) == 0 && repo != "" {
			u.Repos = []string{repo}
		}
		if u.Branch == "" && branch != "" {
			u.Branch = branch
		}
	}
	if u.QueenID == "" {
		u.QueenID = swarm.ExpandQueenID(hcfg.DefaultID, g.room)
	}
	if u.QueenID == "" {
		return 2, errors.New("swarm attach: --id is required (or set default_id in swarm.yaml)")
	}
	if len(u.WatchRooms) == 0 {
		for _, r := range u.Repos {
			u.WatchRooms = append(u.WatchRooms, "repo:"+r)
		}
	}
	if u.Summary == "" {
		if m, err := store.GetMember(ctx, g.room, u.Agent); err == nil && m.Doing != "" {
			u.Summary = m.Doing
		}
	}
	peer, err := client.PutQueen(ctx, u.QueenID, swarm.QueenPayload{
		Repos: u.Repos, Branch: u.Branch, Env: u.Env, Summary: u.Summary,
		Touching: u.Touching, Status: u.Status,
	})
	if err != nil {
		return 1, err
	}
	saved, err := store.UpsertUplink(ctx, u)
	if err != nil {
		return 1, err
	}
	if g.asJSON {
		return 0, writeJSON(os.Stdout, map[string]any{"uplink": saved, "peer": peer})
	}
	fmt.Printf("attached %s -> @%s as %s (watching: %s)\n", saved.LocalRoom, saved.Hub, saved.QueenID, strings.Join(saved.WatchRooms, ", "))
	return 0, nil
}

func swarmDetach(ctx context.Context, env sys.Env, store *swarm.Store, g swarmGlobal, rest []string) (int, error) {
	hub := ""
	if len(rest) > 0 {
		hub = strings.TrimPrefix(rest[0], "@")
	}
	cfg := loadOvermindConfig(env)
	uplinks, _ := store.GetUplinks(ctx, g.room)
	for _, u := range uplinks {
		if hub != "" && u.Hub != hub {
			continue
		}
		if client, _, err := hubClient(cfg, u.Hub); err == nil {
			_ = client.DeleteQueen(ctx, u.QueenID)
		}
	}
	if err := store.DetachUplink(ctx, g.room, hub); err != nil {
		return 1, err
	}
	if g.asJSON {
		return 0, writeJSON(os.Stdout, map[string]any{"room": g.room, "hub": hub, "detached": true})
	}
	fmt.Printf("detached %s\n", g.room)
	return 0, nil
}

func swarmHubs(ctx context.Context, env sys.Env, store *swarm.Store, g swarmGlobal) (int, error) {
	cfg := loadOvermindConfig(env)
	uplinks, _ := store.ActiveUplinks(ctx)
	names := make([]string, 0, len(cfg.Hubs))
	for name := range cfg.Hubs {
		names = append(names, name)
	}
	sort.Strings(names)
	type hubRow struct {
		Name    string           `json:"name"`
		URL     string           `json:"url"`
		Healthy bool             `json:"healthy"`
		Queens  int              `json:"queens"`
		Rooms   int              `json:"rooms"`
		Error   string           `json:"error,omitempty"`
		Uplinks []swarm.Uplink   `json:"uplinks,omitempty"`
	}
	rows := make([]hubRow, 0, len(names))
	for _, name := range names {
		hcfg := cfg.Hubs[name]
		row := hubRow{Name: name, URL: hcfg.URL}
		for _, u := range uplinks {
			if u.Hub == name {
				row.Uplinks = append(row.Uplinks, u)
			}
		}
		if client, err := swarm.NewOvermindClient(name, hcfg); err != nil {
			row.Error = err.Error()
		} else if h, err := client.Health(ctx); err != nil {
			row.Error = err.Error()
		} else {
			row.Healthy = true
			row.Queens = h.ActiveQueens
			row.Rooms = h.ActiveRooms
		}
		rows = append(rows, row)
	}
	if g.asJSON {
		return 0, writeJSON(os.Stdout, rows)
	}
	if len(rows) == 0 {
		fmt.Println("(no hubs configured in ~/.paddock/config/swarm.yaml)")
		return 0, nil
	}
	for _, r := range rows {
		st := "ok"
		if !r.Healthy {
			st = "down: " + r.Error
		}
		fmt.Printf("@%-12s %-42s %-6s queens=%d rooms=%d uplinks=%d\n", r.Name, r.URL, st, r.Queens, r.Rooms, len(r.Uplinks))
	}
	return 0, nil
}

func swarmUplinkRun(ctx context.Context, env sys.Env, store *swarm.Store) (int, error) {
	cfg := loadOvermindConfig(env)
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	swarm.RunUplinks(ctx, store, cfg)
	return 0, nil
}

func swarmServe(ctx context.Context, env sys.Env, rest []string) (int, error) {
	cfg := loadOvermindConfig(env).Server
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--listen":
			if i+1 < len(rest) {
				i++
				cfg.Listen = rest[i]
			}
		case "--db":
			if i+1 < len(rest) {
				i++
				cfg.DB = rest[i]
			}
		case "--dev-owner":
			if i+1 < len(rest) {
				i++
				cfg.DevOwner = rest[i]
			}
		case "--memory":
			cfg.DB = ""
		}
	}
	srv, err := swarm.NewOvermindServer(cfg)
	if err != nil {
		return 2, err
	}
	defer srv.Close()
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	listen := cfg.Listen
	if listen == "" {
		listen = "127.0.0.1:7420"
	}
	fmt.Fprintf(os.Stderr, "overmind listening on %s\n", listen)
	if err := srv.Serve(ctx); err != nil {
		return 1, err
	}
	return 0, nil
}

func swarmHubRoster(ctx context.Context, env sys.Env, g swarmGlobal, hub, room string) (int, error) {
	client, _, err := hubClient(loadOvermindConfig(env), hub)
	if err != nil {
		return 2, err
	}
	repo := strings.TrimPrefix(room, "repo:")
	if !strings.HasPrefix(room, "repo:") {
		repo = ""
	}
	peers, err := client.ListQueens(ctx, repo, "", "", "")
	if err != nil {
		return 1, err
	}
	if g.asJSON {
		return 0, writeJSON(os.Stdout, peers)
	}
	fmt.Println(swarm.UntrustedPeerNotice)
	for _, p := range peers {
		fmt.Printf("%s\t%s\t%s\t%s\t%s\n", p.QueenID, p.Status, p.Env, p.Branch, p.Summary)
	}
	return 0, nil
}

func swarmHubTail(ctx context.Context, env sys.Env, g swarmGlobal, hub, room string, rest []string) (int, error) {
	if room == "" {
		return 2, errors.New("swarm tail: hub room required, e.g. --room @team/repo:org/repo")
	}
	client, _, err := hubClient(loadOvermindConfig(env), hub)
	if err != nil {
		return 2, err
	}
	var after int64
	for i := 0; i < len(rest); i++ {
		if rest[i] == "--after" && i+1 < len(rest) {
			i++
			after, _ = strconv.ParseInt(rest[i], 10, 64)
		}
	}
	msgs, err := client.GetMessages(ctx, room, after, "", parseN(rest, 20))
	if err != nil {
		return 1, err
	}
	if g.asJSON {
		return 0, writeJSON(os.Stdout, msgs)
	}
	fmt.Println(swarm.UntrustedPeerNotice)
	for _, m := range msgs {
		fmt.Print(swarm.FormatHubMessage(m))
	}
	return 0, nil
}

func swarmHubSend(ctx context.Context, env sys.Env, store *swarm.Store, g swarmGlobal, hub, room string, rest []string) (int, error) {
	if room == "" {
		return 2, errors.New("swarm send: hub room required, e.g. --room @team/repo:org/repo")
	}
	cfg := loadOvermindConfig(env)
	client, hcfg, err := hubClient(cfg, hub)
	if err != nil {
		return 2, err
	}
	payload := swarm.HubSendPayload{Kind: "fyi", Refs: map[string]string{}}
	var bodyParts []string
	readStdin := false
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "--from", "--id":
			if i+1 < len(rest) {
				i++
				payload.From = rest[i]
			}
		case "--to":
			if i+1 < len(rest) {
				i++
				payload.To = append(payload.To, splitCSV(rest[i])...)
			}
		case "--cc":
			if i+1 < len(rest) {
				i++
				payload.CC = append(payload.CC, splitCSV(rest[i])...)
			}
		case "--kind":
			if i+1 < len(rest) {
				i++
				payload.Kind = rest[i]
			}
		case "--topic":
			if i+1 < len(rest) {
				i++
				payload.Topic = rest[i]
			}
		case "--sha":
			if i+1 < len(rest) {
				i++
				payload.Refs["sha"] = rest[i]
			}
		case "--ref":
			if i+1 < len(rest) {
				i++
				if k, v, ok := strings.Cut(rest[i], "="); ok && k != "" {
					payload.Refs[k] = v
				}
			}
		case "-":
			readStdin = true
		default:
			bodyParts = append(bodyParts, rest[i])
		}
	}
	if payload.From == "" {
		if uplinks, err := store.ActiveUplinks(ctx); err == nil {
			for _, u := range uplinks {
				if u.Hub == hub {
					payload.From = u.QueenID
					break
				}
			}
		}
	}
	if payload.From == "" {
		payload.From = swarm.ExpandQueenID(hcfg.DefaultID, env.Get("SWARM_ROOM"))
	}
	if payload.From == "" {
		return 2, errors.New("swarm send: --from <queen_id> required (or attach first)")
	}
	if readStdin {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, 64*1024))
		if err != nil {
			return 1, err
		}
		payload.Body = strings.TrimRight(string(data), "\n")
	} else {
		payload.Body = strings.Join(bodyParts, " ")
	}
	if payload.Body == "" {
		return 2, errors.New("swarm send: body is empty")
	}
	msg, err := client.PostMessage(ctx, room, payload)
	if err != nil {
		return 1, err
	}
	_, _ = store.InsertHubMessage(ctx, msg)
	if g.asJSON {
		return 0, writeJSON(os.Stdout, msg)
	}
	fmt.Printf("@%s/%s #%d sent\n", hub, room, msg.ID)
	return 0, nil
}
