package swarm

import (
	"context"
	"os"
	"path/filepath"
	"sync"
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

// RunUplinks maintains live hub heartbeats, status sync, peer caching, and SSE room watchers for
// every active uplink in store until ctx is cancelled.
func acquireUplinkLock(ctx context.Context, stateDir string) (*os.File, bool) {
	lockPath := filepath.Join(Dir(stateDir), "uplink.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	for {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			return f, true
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, false
		case <-time.After(uplinkScanInterval):
		}
	}
}

func RunUplinks(ctx context.Context, store *Store, cfg OvermindConfig) {
	lockFile, ok := acquireUplinkLock(ctx, store.StateDir())
	if !ok {
		return
	}
	defer func() {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		_ = lockFile.Close()
	}()
	type running struct {
		cancel context.CancelFunc
		done   chan struct{}
	}
	active := map[string]running{}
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
		want := map[string]Uplink{}
		for _, u := range uplinks {
			want[u.LocalRoom+"\x00"+u.Hub] = u
		}
		for k, r := range active {
			if _, ok := want[k]; !ok {
				r.cancel()
				<-r.done
				delete(active, k)
			}
		}
		for k, u := range want {
			if _, ok := active[k]; ok {
				continue
			}
			hcfg, ok := cfg.Hubs[u.Hub]
			if !ok {
				continue
			}
			client, err := NewOvermindClient(u.Hub, hcfg)
			if err != nil {
				_ = store.MarkUplinkHeartbeat(ctx, u.LocalRoom, u.Hub, u.Status, u.Summary, err.Error())
				continue
			}
			uCtx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			active[k] = running{cancel: cancel, done: done}
			go func(u Uplink) {
				defer close(done)
				runOneUplink(uCtx, store, client, u)
			}(u)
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

func runOneUplink(parentCtx context.Context, store *Store, client *OvermindClient, u Uplink) {
	ctx, cancel := context.WithCancel(parentCtx)
	var wg sync.WaitGroup
	for _, rm := range u.WatchRooms {
		room := rm
		wg.Add(1)
		go func() {
			defer wg.Done()
			watchHubRoom(ctx, store, client, u.Hub, room)
		}()
	}
	defer wg.Wait()
	defer cancel()
	lastStatus := ""
	lastSummary := ""
	lastHB := time.Time{}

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
		if m, err := store.GetMember(ctx, u.LocalRoom, u.Agent); err == nil {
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
		var after int64
		if msgs, err := store.TailHubMessages(ctx, hub, room, 1); err == nil && len(msgs) > 0 {
			after = msgs[len(msgs)-1].ID
		}
		err := client.Stream(ctx, room, after, "", func(m HubMessage) error {
			backoff = time.Second
			_, err := store.InsertHubMessage(ctx, m)
			return err
		})
		if ctx.Err() != nil {
			return
		}
		_ = err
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
