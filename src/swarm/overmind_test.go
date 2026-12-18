package swarm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOvermindServerAuthFailClosedAndOwnership(t *testing.T) {
	if _, err := NewOvermindServer(ServerConfig{Listen: "127.0.0.1:0"}); err == nil {
		t.Fatal("expected fail-closed error when no auth configured")
	}
	if _, err := NewOvermindServer(ServerConfig{Listen: "0.0.0.0:7420", DevOwner: "alice@example.com"}); err == nil {
		t.Fatal("expected dev_owner to refuse non-loopback listen")
	}

	srv, err := NewOvermindServer(ServerConfig{
		Listen: "127.0.0.1:0",
		BearerTokens: map[string]string{
			"tok-alice": "alice@example.com",
			"tok-bob":   "bob@example.com",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/v1/queens")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", resp.StatusCode)
	}

	aliceClient, err := NewOvermindClient("team", HubConfig{URL: ts.URL, Token: "tok-alice"})
	if err != nil {
		t.Fatal(err)
	}
	bobClient, err := NewOvermindClient("team", HubConfig{URL: ts.URL, Token: "tok-bob"})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	peer, err := aliceClient.PutQueen(ctx, "alice:app", QueenPayload{
		Repos:   []string{"org/app"},
		Env:     "dev",
		Branch:  "main",
		Summary: "testing",
		Status:  "working",
	})
	if err != nil {
		t.Fatalf("PutQueen: %v", err)
	}
	if peer.Owner != "alice@example.com" || len(peer.Rooms) != 1 || peer.Rooms[0] != "repo:org/app" {
		t.Fatalf("unexpected peer: %+v", peer)
	}

	if _, err := bobClient.PutQueen(ctx, "alice:app", QueenPayload{Summary: "hijack"}); err == nil {
		t.Fatal("expected 403 when overwriting another owner's queen")
	}
	if err := bobClient.DeleteQueen(ctx, "alice:app"); err == nil {
		t.Fatal("expected 403 when deleting another owner's queen")
	}

	msgCh := make(chan HubMessage, 1)
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	go func() {
		_ = aliceClient.Stream(streamCtx, "repo:org/app", 0, "", func(m HubMessage) error {
			msgCh <- m
			cancelStream()
			return nil
		})
	}()
	time.Sleep(50 * time.Millisecond)

	posted, err := bobClient.PostMessage(ctx, "repo:org/app", HubSendPayload{
		From:  "bob:core",
		To:    []string{"alice:app"},
		Kind:  "question",
		Topic: "sha",
		Refs:  map[string]string{"sha": "abc1234"},
		Body:  "ready for wave 1?",
	})
	if err != nil {
		t.Fatalf("PostMessage: %v", err)
	}
	if posted.Owner != "bob@example.com" || posted.ID != 1 {
		t.Fatalf("unexpected posted message: %+v", posted)
	}

	select {
	case got := <-msgCh:
		if got.ID != 1 || got.From != "bob:core" || got.Body != "ready for wave 1?" {
			t.Fatalf("unexpected SSE message: %+v", got)
		}
		framed := FormatHubMessage(got)
		if !strings.Contains(framed, "<untrusted-peer") || !strings.Contains(framed, "sha=abc1234") {
			t.Fatalf("unexpected framing: %s", framed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SSE message")
	}
}

func TestSnapshotAndEventsTransactionalHandoff(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())

	if _, err := s.Join(ctx, JoinOpts{Room: "r1", Agent: "coordinator", Role: "coordinator"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(ctx, SendOpts{Room: "r1", From: "coordinator", To: "all", Kind: "msg", Body: "before snap"}); err != nil {
		t.Fatal(err)
	}

	snap, err := s.LoadSnapshot(ctx, SnapshotOpts{All: true, MsgLimit: 50}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Seq == 0 || len(snap.Broods) != 1 || len(snap.Broods[0].Messages) != 1 {
		t.Fatalf("unexpected snapshot: seq=%d broods=%d", snap.Seq, len(snap.Broods))
	}

	if err := s.SetState(ctx, "r1", "coordinator", "working", "building"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(ctx, SendOpts{Room: "r1", From: "coordinator", To: "all", Kind: "msg", Body: "after snap"}); err != nil {
		t.Fatal(err)
	}

	var evs []Event
	if err := s.StreamEvents(ctx, EventsOpts{Since: snap.Seq, Follow: false}, func(e Event) error {
		evs = append(evs, e)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 {
		t.Fatalf("got %d events after snap.Seq=%d, want 2: %+v", len(evs), snap.Seq, evs)
	}
	if evs[0].Type != "member" || evs[1].Type != "message" || evs[0].Seq != snap.Seq+1 || evs[1].Seq != snap.Seq+2 {
		t.Fatalf("unexpected event sequence: %+v", evs)
	}
}

func TestUplinkEndToEndAndWaitWithHubs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := NewOvermindServer(ServerConfig{
		Listen: "127.0.0.1:0",
		BearerTokens: map[string]string{
			"tok-alice": "alice@example.com",
			"tok-bob":   "bob@example.com",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	s := open(t, t.TempDir())
	s.pollInterval = 25 * time.Millisecond

	if _, err := s.Join(ctx, JoinOpts{Room: "app-cost", Agent: "coordinator", Role: "coordinator"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetState(ctx, "app-cost", "coordinator", "working", "Wave 0"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertUplink(ctx, Uplink{
		LocalRoom:  "app-cost",
		Hub:        "team",
		QueenID:    "alice:app-cost",
		Agent:      "coordinator",
		Repos:      []string{"org/app"},
		Env:        "dev",
		WatchRooms: []string{"repo:org/app"},
		WakeKinds:  []string{"question", "handoff"},
	}); err != nil {
		t.Fatal(err)
	}

	cfg := OvermindConfig{
		Hubs: map[string]HubConfig{
			"team": {URL: ts.URL, Token: "tok-alice"},
		},
	}
	uplinkDone := make(chan struct{})
	go func() {
		defer close(uplinkDone)
		RunUplinks(ctx, s, cfg)
	}()

	bobClient, err := NewOvermindClient("team", HubConfig{URL: ts.URL, Token: "tok-bob"})
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		qs, err := bobClient.ListQueens(ctx, "org/app", "", "", "")
		if err == nil && len(qs) == 1 && qs[0].QueenID == "alice:app-cost" && qs[0].Summary == "Wave 0" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("uplink never registered queen on hub: %+v", qs)
		}
		time.Sleep(50 * time.Millisecond)
	}

	waitCh := make(chan WaitResult, 1)
	go func() {
		res, err := s.WaitWithHubs(ctx, ReadOpts{Room: "app-cost", Agent: "coordinator", Timeout: 5 * time.Second}, true)
		if err != nil {
			t.Errorf("WaitWithHubs: %v", err)
		}
		waitCh <- res
	}()

	time.Sleep(100 * time.Millisecond)
	if _, err := bobClient.PostMessage(ctx, "repo:org/app", HubSendPayload{
		From: "bob:core",
		To:   []string{"alice:app-cost"},
		Kind: "question",
		Body: "can we roll dev?",
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case res := <-waitCh:
		if res.Code != ExitOK || len(res.HubMessages) != 1 || res.HubMessages[0].Body != "can we roll dev?" {
			t.Fatalf("unexpected WaitWithHubs result: %+v", res)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("WaitWithHubs did not wake on hub message")
	}

	if _, err := s.FinishRoom(ctx, "app-cost", "coordinator", "done"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for {
		qs, err := bobClient.ListQueens(ctx, "", "", "", "")
		if err == nil && len(qs) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queen not deregistered after FinishRoom: %+v", qs)
		}
		time.Sleep(50 * time.Millisecond)
	}

	cancel()
	<-uplinkDone
}

func TestWaitWithHubsDeliversPriorFYIWhenWakeKindArrives(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	s.pollInterval = 20 * time.Millisecond

	if _, err := s.Join(ctx, JoinOpts{Room: "r", Agent: "coordinator", Role: "coordinator"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertUplink(ctx, Uplink{
		LocalRoom:  "r",
		Hub:        "team",
		QueenID:    "alice:r",
		Agent:      "coordinator",
		WatchRooms: []string{"repo:org/r"},
		WakeKinds:  []string{"question"},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := s.InsertHubMessage(ctx, HubMessage{
		Hub: "team", Room: "repo:org/r", ID: 1, From: "bob:a", Kind: "fyi", Body: "heads up",
	}); err != nil {
		t.Fatal(err)
	}
	res, err := s.WaitWithHubs(ctx, ReadOpts{Room: "r", Agent: "coordinator", Timeout: 60 * time.Millisecond}, true)
	if err != nil || res.Code != ExitTimeout {
		t.Fatalf("expected timeout on fyi-only, got code=%d err=%v", res.Code, err)
	}

	if _, err := s.InsertHubMessage(ctx, HubMessage{
		Hub: "team", Room: "repo:org/r", ID: 2, From: "bob:a", Kind: "question", Body: "ping?",
	}); err != nil {
		t.Fatal(err)
	}
	res, err = s.WaitWithHubs(ctx, ReadOpts{Room: "r", Agent: "coordinator", Timeout: time.Second}, true)
	if err != nil || res.Code != ExitOK || len(res.HubMessages) != 2 {
		t.Fatalf("expected 2 hub messages on wake, got code=%d len=%d err=%v", res.Code, len(res.HubMessages), err)
	}
	cur, err := s.HubCursor(ctx, "team", "repo:org/r", "r:coordinator")
	if err != nil || cur != 2 {
		t.Fatalf("cursor = %d, want 2 (err=%v)", cur, err)
	}
}

func TestAcquireUplinkLockSingleLeader(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	defer s.Close()

	f1, ok := acquireUplinkLock(context.Background(), dir)
	if !ok {
		t.Fatal("first runner failed to acquire lock")
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel2()
	if f2, ok := acquireUplinkLock(ctx2, dir); ok {
		f2.Close()
		t.Fatal("second runner acquired lock while first held it")
	}

	f1.Close()
	f3, ok := acquireUplinkLock(context.Background(), dir)
	if !ok {
		t.Fatal("standby runner failed to take over after leader closed")
	}
	f3.Close()
}

func TestWaitWithHubsIsolatesCursorsAcrossLocalRooms(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	s.pollInterval = 20 * time.Millisecond

	for _, tc := range []struct{ room, qid string }{
		{"proj-a", "alice:a"},
		{"proj-b", "alice:b"},
	} {
		if _, err := s.Join(ctx, JoinOpts{Room: tc.room, Agent: "coordinator", Role: "coordinator"}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpsertUplink(ctx, Uplink{
			LocalRoom:  tc.room,
			Hub:        "team",
			QueenID:    tc.qid,
			Agent:      "coordinator",
			WatchRooms: []string{"repo:org/app"},
			WakeKinds:  []string{"question"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Broadcast question: both local rooms must independently receive it, and a non-owner worker must not.
	if _, err := s.Join(ctx, JoinOpts{Room: "proj-a", Agent: "drone1", Role: "worker"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InsertHubMessage(ctx, HubMessage{
		Hub: "team", Room: "repo:org/app", ID: 1, From: "bob:core", Kind: "question", Body: "broadcast ping",
	}); err != nil {
		t.Fatal(err)
	}

	resDrone, err := s.WaitWithHubs(ctx, ReadOpts{Room: "proj-a", Agent: "drone1", Timeout: 50 * time.Millisecond}, true)
	if err != nil || resDrone.Code != ExitTimeout || len(resDrone.HubMessages) != 0 {
		t.Fatalf("worker drone should not receive coordinator uplink messages: %+v (err=%v)", resDrone, err)
	}
	resA, err := s.WaitWithHubs(ctx, ReadOpts{Room: "proj-a", Agent: "coordinator", Timeout: time.Second}, true)
	if err != nil || resA.Code != ExitOK || len(resA.HubMessages) != 1 || resA.HubMessages[0].Body != "broadcast ping" {
		t.Fatalf("proj-a got %+v (err=%v), want broadcast ping", resA, err)
	}
	resB, err := s.WaitWithHubs(ctx, ReadOpts{Room: "proj-b", Agent: "coordinator", Timeout: time.Second}, true)
	if err != nil || resB.Code != ExitOK || len(resB.HubMessages) != 1 || resB.HubMessages[0].Body != "broadcast ping" {
		t.Fatalf("proj-b got %+v (err=%v), want broadcast ping", resB, err)
	}
}

func TestRunUplinksReconcilesReplacementAfterFinish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := NewOvermindServer(ServerConfig{
		Listen:       "127.0.0.1:0",
		BearerTokens: map[string]string{"tok-alice": "alice@example.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	s := open(t, t.TempDir())
	if _, err := s.Join(ctx, JoinOpts{Room: "r1", Agent: "coordinator", Role: "coordinator"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertUplink(ctx, Uplink{
		LocalRoom: "r1", Hub: "team", QueenID: "alice:r1", Agent: "coordinator",
		Repos: []string{"org/app"}, WatchRooms: []string{"repo:org/app"},
	}); err != nil {
		t.Fatal(err)
	}

	cfg := OvermindConfig{Hubs: map[string]HubConfig{"team": {URL: ts.URL, Token: "tok-alice"}}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunUplinks(ctx, s, cfg)
	}()

	client, err := NewOvermindClient("team", HubConfig{URL: ts.URL, Token: "tok-alice"})
	if err != nil {
		t.Fatal(err)
	}
	waitQueen := func(wantID string) {
		t.Helper()
		dl := time.Now().Add(4 * time.Second)
		for {
			qs, err := client.ListQueens(ctx, "", "", "", "")
			if err == nil && len(qs) == 1 && qs[0].QueenID == wantID {
				return
			}
			if time.Now().After(dl) {
				t.Fatalf("timed out waiting for queen %q, got %+v", wantID, qs)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	waitQueen("alice:r1")
	if _, err := s.FinishRoom(ctx, "r1", "coordinator", "done"); err != nil {
		t.Fatal(err)
	}
	// Reconcile must not hang on r1's SSE watcher and must pick up r2.
	if _, err := s.Join(ctx, JoinOpts{Room: "r2", Agent: "coordinator", Role: "coordinator"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertUplink(ctx, Uplink{
		LocalRoom: "r2", Hub: "team", QueenID: "alice:r2", Agent: "coordinator",
		Repos: []string{"org/app"}, WatchRooms: []string{"repo:org/app"},
	}); err != nil {
		t.Fatal(err)
	}
	waitQueen("alice:r2")

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("RunUplinks hung on shutdown")
	}
}
