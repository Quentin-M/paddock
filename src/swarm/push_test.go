package swarm

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClosedSoloSessionLeavesTheHub(t *testing.T) {
	const session = "01900000-0000-7000-8000-0000aaaa0001"
	hcfg, bob, _ := hubWithMessages(t, 0)
	s := open(t, t.TempDir())
	var ahead atomic.Int64
	s.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	ctx, cancel := context.WithCancel(t.Context())
	room := SoloRoom(session)
	if _, err := s.Join(ctx, JoinOpts{Room: room, Agent: "coordinator", Role: "coordinator", SessionID: session}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertUplink(ctx, Uplink{
		LocalRoom: room, Hub: "team", QueenID: "alice:solo", SessionID: session, WatchRooms: []string{"repo:org/app"},
	}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunUplinks(ctx, s, OvermindConfig{Hubs: map[string]HubConfig{"team": hcfg}})
	}()
	defer func() { cancel(); <-done }()

	onHub := func(want int) {
		t.Helper()
		var got []HubPeer
		for range 60 {
			var err error
			if got, err = bob.ListQueens(ctx, "", "", "", ""); err != nil {
				t.Fatal(err)
			}
			if len(got) == want {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("hub lists %+v, want %d queens", got, want)
	}
	onHub(1)
	ahead.Store(int64(PresenceTTL + time.Second))
	onHub(0)
	if ups, err := s.SessionUplinks(ctx, session); err != nil || len(ups) != 1 {
		t.Fatalf("uplinks after a short absence = %+v, %v; want it kept", ups, err)
	}
	if err := s.TouchPresence(ctx, room, "coordinator"); err != nil {
		t.Fatal(err)
	}
	onHub(1)
	ahead.Add(int64(soloDetachAfter + time.Second))
	for range 60 {
		if ups, err := s.SessionUplinks(ctx, session); err != nil {
			t.Fatal(err)
		} else if len(ups) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("uplink still active a day after its session closed")
}

func TestFormatPushIsBounded(t *testing.T) {
	msgs := make([]HubMessage, pushMaxMessages+3)
	for i := range msgs {
		msgs[i] = HubMessage{Hub: "team", Room: "repo:org/app", ID: int64(i + 1), Body: strings.Repeat("é", pushMaxBody)}
	}
	got := FormatPush(msgs)
	if n := strings.Count(got, "<untrusted-peer "); n != pushMaxMessages {
		t.Errorf("%d messages, want %d", n, pushMaxMessages)
	}
	if !strings.Contains(got, "3 older messages left out") || !strings.Contains(got, `id="23"`) || strings.Contains(got, `id="3"`) {
		t.Errorf("want the newest kept and the rest counted:\n%.300s", got)
	}
	if strings.Contains(got, "\uFFFD") || len(got) > pushMaxMessages*(pushMaxBody+500) {
		t.Errorf("bodies not clipped on a rune boundary: %d bytes", len(got))
	}
}
