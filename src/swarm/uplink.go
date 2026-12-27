package swarm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	uplinkScanInterval = 2 * time.Second
	uplinkHBInterval   = 30 * time.Second
)

func mapLocalStateToHub(state string) string {
	switch state {
	case "working":
		return "working"
	case "blocked":
		return "blocked"
	case "retired":
		return "done"
	default:
		return "waiting"
	}
}

// LockUplinks takes the host's single uplink slot. It returns nil when another process holds it.
func LockUplinks(stateDir string) (*os.File, error) { return tryLock(stateDir, "uplink.lock") }

// LockPush takes a session's single push slot, so each peer message reaches it once. It returns nil
// when another process holds it.
func LockPush(stateDir, session string) (*os.File, error) {
	return tryLock(stateDir, "push-"+session+".lock")
}

func tryLock(stateDir, name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(Dir(stateDir), name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

// RunUplinks maintains live hub heartbeats, status sync, peer caching, and one SSE watcher per hub
// room for every active uplink in store until ctx is cancelled. The caller holds LockUplinks.
func RunUplinks(ctx context.Context, store *Store, cfg OvermindConfig) {
	type running struct {
		cancel context.CancelFunc
		done   chan struct{}
	}
	active := map[string]running{}
	clients := map[string]*OvermindClient{}
	defer func() {
		for _, r := range active {
			r.cancel()
		}
		for _, r := range active {
			<-r.done
		}
	}()

	reconcile := func() {
		uplinks, err := store.ActiveUplinks(ctx)
		if err != nil {
			return
		}
		want := map[string]func(context.Context){}
		for _, u := range uplinks {
			hcfg, ok := cfg.Hubs[u.Hub]
			if !ok {
				continue
			}
			client := clients[u.Hub]
			if client == nil {
				if client, err = NewOvermindClient(u.Hub, hcfg); err != nil {
					_ = store.MarkUplinkHeartbeat(ctx, u.LocalRoom, u.Hub, u.Status, u.Summary, err.Error())
					continue
				}
				clients[u.Hub] = client
			}
			want["uplink\x00"+u.LocalRoom+"\x00"+u.Hub] = func(ctx context.Context) { runOneUplink(ctx, store, client, u) }
			for _, room := range u.WatchRooms {
				want["room\x00"+u.Hub+"\x00"+room] = func(ctx context.Context) { watchHubRoom(ctx, store, client, u.Hub, room) }
			}
		}
		for k, r := range active {
			if _, ok := want[k]; !ok {
				r.cancel()
				<-r.done
				delete(active, k)
			}
		}
		for k, run := range want {
			if _, ok := active[k]; ok {
				continue
			}
			uCtx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			active[k] = running{cancel: cancel, done: done}
			go func() {
				defer close(done)
				run(uCtx)
			}()
		}
	}

	reconcile()
	ticker := time.NewTicker(uplinkScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reconcile()
		}
	}
}

func runOneUplink(ctx context.Context, store *Store, client *OvermindClient, u Uplink) {
	lastStatus := ""
	lastSummary := ""
	lastHB := time.Time{}
	away := false

	syncOnce := func(force bool) bool {
		room, err := store.GetRoom(ctx, u.LocalRoom)
		if err == nil && (room.Status == "finished" || room.Status == "archived") {
			_ = client.DeleteQueen(ctx, u.QueenID)
			_ = store.DetachUplink(ctx, u.LocalRoom, u.Hub)
			return false
		}
		status := u.Status
		summary := u.Summary
		harness := ""
		model := ""
		m, err := store.GetMember(ctx, u.LocalRoom, u.Agent)
		if err == nil && u.LocalRoom == SoloRoom(u.SessionID) {
			// Nobody detaches a session that was closed: its push stops touching its presence.
			idle := store.now().Sub(time.UnixMilli(m.LastSeen))
			if idle > soloDetachAfter {
				_ = store.DetachUplink(ctx, u.LocalRoom, u.Hub)
				return false
			}
			if idle > PresenceTTL {
				if !away {
					away = client.DeleteQueen(ctx, u.QueenID) == nil
				}
				return true
			}
			if away {
				away, lastHB = false, time.Time{}
			}
		}
		if err == nil {
			status = mapLocalStateToHub(m.State)
			if m.Doing != "" {
				summary = m.Doing
			}
			harness = m.Harness
			model = m.Model
		}
		if status == "" {
			status = "working"
		}
		changed := status != lastStatus || summary != lastSummary
		if !force && !changed && time.Since(lastHB) < uplinkHBInterval {
			return true
		}
		payload := QueenPayload{
			Repos:    u.Repos,
			Branch:   u.Branch,
			Env:      u.Env,
			Summary:  summary,
			Touching: u.Touching,
			Status:   status,
			Harness:  harness,
			Model:    model,
		}
		if _, err := client.PutQueen(ctx, u.QueenID, payload); err != nil {
			_ = store.MarkUplinkHeartbeat(ctx, u.LocalRoom, u.Hub, status, summary, err.Error())
		} else {
			lastStatus = status
			lastSummary = summary
			lastHB = time.Now()
			_ = store.MarkUplinkHeartbeat(ctx, u.LocalRoom, u.Hub, status, summary, "")
		}
		if peers, err := client.ListQueens(ctx, "", "", "", ""); err == nil {
			_ = store.UpsertHubPeers(ctx, u.Hub, peers)
		}
		return true
	}

	if !syncOnce(true) {
		return
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !syncOnce(false) {
				return
			}
		}
	}
}

func watchHubRoom(ctx context.Context, store *Store, client *OvermindClient, hub, room string) {
	backoff := time.Second
	for {
		after, err := store.HubCursor(ctx, hub, room, hubSyncCursor)
		if err == nil {
			err = client.Stream(ctx, room, after, "", func(m HubMessage) error {
				backoff = time.Second
				return store.ReceiveHubMessage(ctx, m)
			})
		}
		if ctx.Err() != nil {
			return
		}
		fmt.Fprintf(os.Stderr, "%s uplink @%s/%s: stream ended, reconnecting in %s: %v\n",
			time.Now().UTC().Format(time.RFC3339), hub, room, backoff, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
			if backoff < 30*time.Second {
				backoff *= 2
			}
		}
	}
}
