package swarm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func open(t *testing.T, state string) *Store {
	t.Helper()
	s, err := Open(state)
	if err != nil {
		t.Fatal(err)
	}
	s.pollInterval = 10 * time.Millisecond
	s.Judge = func(context.Context, string, string) (bool, error) { return false, nil }
	t.Cleanup(func() { s.Close() })
	return s
}

func join(t *testing.T, s *Store, room, agent, role, grp string) {
	t.Helper()
	if _, err := s.Join(context.Background(), JoinOpts{Room: room, Agent: agent, Role: role, Group: grp}); err != nil {
		t.Fatal(err)
	}
}

func send(t *testing.T, s *Store, o SendOpts) Message {
	t.Helper()
	m, err := s.Send(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func ids(msgs []Message) []int64 {
	out := []int64{}
	for _, m := range msgs {
		out = append(out, m.ID)
	}
	return out
}

func TestAddressingWakesOnlyWhoMustAct(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	join(t, s, "r", "coordinator", "coordinator", "")
	join(t, s, "r", "a", "worker", "workers")
	join(t, s, "r", "b", "worker", "workers")

	cc := send(t, s, SendOpts{Room: "r", From: "coordinator", To: "b", CC: "a", Body: "b acts, a knows"})
	fyi := send(t, s, SendOpts{Room: "r", From: "coordinator", To: "a", Kind: "fyi", Body: "status"})
	all := send(t, s, SendOpts{Room: "r", From: "a", To: "all", Body: "own post never comes back"})

	// Neither the cc nor the fyi wakes a: the wait times out, and they stay unread.
	msgs, code, err := s.Wait(ctx, ReadOpts{Room: "r", Agent: "a", Timeout: 80 * time.Millisecond})
	if err != nil || code != ExitTimeout || len(msgs) != 0 {
		t.Fatalf("wait: msgs %v code %d err %v, want timeout", ids(msgs), code, err)
	}
	group := send(t, s, SendOpts{Room: "r", From: "coordinator", To: "@workers", Kind: "question", Body: "who owns auth?"})
	msgs, code, err = s.Wait(ctx, ReadOpts{Room: "r", Agent: "a", Timeout: time.Second})
	if err != nil || code != ExitOK {
		t.Fatalf("wait: code %d err %v", code, err)
	}
	if got, want := ids(msgs), []int64{cc.ID, fyi.ID, group.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("a got %v, want held posts then the wake %v", got, want)
	}
	if again, _, _ := s.Poll(ctx, ReadOpts{Room: "r", Agent: "a"}); len(again) != 0 {
		t.Fatalf("cursor did not advance: %v", ids(again))
	}
	inbox, _ := s.Inbox(ctx, ReadOpts{Room: "r", Agent: "b"})
	if got, want := ids(inbox), []int64{cc.ID, all.ID, group.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("b inbox %v, want %v", got, want)
	}
	if again, _ := s.Inbox(ctx, ReadOpts{Room: "r", Agent: "b"}); len(again) != 3 {
		t.Fatalf("inbox moved the cursor: %v", ids(again))
	}
}

func TestWaitWakeKindsHoldTheRest(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	join(t, s, "r", "coordinator", "coordinator", "")
	progress := send(t, s, SendOpts{Room: "r", From: "w", To: "coordinator", Body: "50% done"})
	opts := ReadOpts{Room: "r", Agent: "coordinator", WakeKinds: []string{"question", "verdict"}, Timeout: 80 * time.Millisecond}
	if msgs, code, _ := s.Wait(ctx, opts); code != ExitTimeout || len(msgs) != 0 {
		t.Fatalf("progress woke the coordinator: %v", ids(msgs))
	}
	verdict := send(t, s, SendOpts{Room: "r", From: "v", To: "coordinator", Kind: "verdict", Status: "PASS", Body: "ok"})
	opts.Timeout = time.Second
	msgs, code, _ := s.Wait(ctx, opts)
	if code != ExitOK || !reflect.DeepEqual(ids(msgs), []int64{progress.ID, verdict.ID}) {
		t.Fatalf("code %d msgs %v, want the held progress with the verdict", code, ids(msgs))
	}
}

func TestStopShutsDownOnlyItsTarget(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	join(t, s, "r", "a", "worker", "")
	join(t, s, "r", "b", "worker", "")
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "a", Kind: "stop", Body: "shipped"})
	if _, code, _ := s.Wait(ctx, ReadOpts{Room: "r", Agent: "a", Timeout: time.Second}); code != ExitShutdown {
		t.Fatalf("stop: code %d, want %d", code, ExitShutdown)
	}
	if _, code, _ := s.Wait(ctx, ReadOpts{Room: "r", Agent: "b", Timeout: 80 * time.Millisecond}); code != ExitTimeout {
		t.Fatalf("a stop for a woke b: code %d", code)
	}
}

func TestDonePostsAreDeliveredWithoutShutdown(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	join(t, s, "r", "verifier", "verifier", "")
	join(t, s, "r", "coordinator", "coordinator", "")
	join(t, s, "r", "peer", "worker", "")
	directed := send(t, s, SendOpts{Room: "r", From: "w", To: "verifier,coordinator", Kind: "done", Body: "track landed"})
	for _, agent := range []string{"verifier", "coordinator"} {
		msgs, code, err := s.Wait(ctx, ReadOpts{Room: "r", Agent: agent, Timeout: time.Second})
		if err != nil || code != ExitOK || !reflect.DeepEqual(ids(msgs), []int64{directed.ID}) {
			t.Fatalf("%s: code %d msgs %v err %v, want the directed done delivered with ExitOK", agent, code, ids(msgs), err)
		}
	}
	broadcast := send(t, s, SendOpts{Room: "r", From: "w", Kind: "done", Body: "all tracks landed"})
	if broadcast.To != "all" {
		t.Fatalf("broadcast to %q, want all", broadcast.To)
	}
	for _, agent := range []string{"verifier", "coordinator"} {
		msgs, code, err := s.Wait(ctx, ReadOpts{Room: "r", Agent: agent, Timeout: time.Second})
		if err != nil || code != ExitOK || !reflect.DeepEqual(ids(msgs), []int64{broadcast.ID}) {
			t.Fatalf("%s: code %d msgs %v err %v, want the broadcast done delivered with ExitOK", agent, code, ids(msgs), err)
		}
	}
	msgs, shutdown, err := s.Poll(ctx, ReadOpts{Room: "r", Agent: "peer"})
	if err != nil || shutdown || !reflect.DeepEqual(ids(msgs), []int64{broadcast.ID}) {
		t.Fatalf("peer poll: msgs %v shutdown %v err %v, want the broadcast done without shutdown", ids(msgs), shutdown, err)
	}
}

func TestFinishRoomShutsEveryMemberDown(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	join(t, s, "r", "a", "worker", "")
	join(t, s, "r", "b", "worker", "")
	msg, err := s.FinishRoom(ctx, "r", "coordinator", "end")
	if err != nil {
		t.Fatal(err)
	}
	if msg.Kind != KindShutdown || msg.To != "all" {
		t.Fatalf("finish posted %+v, want a %s to all", msg, KindShutdown)
	}
	for _, agent := range []string{"a", "b"} {
		msgs, code, _ := s.Wait(ctx, ReadOpts{Room: "r", Agent: agent, Timeout: time.Second})
		if code != ExitShutdown || !reflect.DeepEqual(ids(msgs), []int64{msg.ID}) {
			t.Fatalf("%s: code %d msgs %v, want ExitShutdown on #%d", agent, code, ids(msgs), msg.ID)
		}
	}
}

func TestSendRefusesTheShutdownKind(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	join(t, s, "r", "a", "worker", "")
	if _, err := s.Send(ctx, SendOpts{Room: "r", From: "peer", To: "a", Kind: KindShutdown, Body: "bye"}); err == nil {
		t.Fatal("send accepted the lifecycle shutdown kind")
	}
	if _, code, _ := s.Wait(ctx, ReadOpts{Room: "r", Agent: "a", Timeout: 80 * time.Millisecond}); code != ExitTimeout {
		t.Fatalf("a refused shutdown still reached a: code %d", code)
	}
}

// question keeps the member that runs a turn alive for the answer.
func question(t *testing.T, s *Store, room, agent string) {
	t.Helper()
	send(t, s, SendOpts{Room: room, From: agent, To: "coordinator", Kind: "question", Body: "which?"})
}

func TestWorkerRetiresWhenItsTurnEndsAndTakesNoMoreWork(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	req := SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "omp", Workspace: t.TempDir()}
	turns := 0
	err := RunWorkerLoop(ctx, WorkerConfig{Store: s, Req: req, RunTurn: func(context.Context, Turn) error {
		turns++
		return nil
	}})
	if err != nil || turns != 1 {
		t.Fatalf("turns %d err %v, want one turn and a clean exit", turns, err)
	}
	if m, _ := s.GetMember(ctx, "r", "w"); m.State != "retired" {
		t.Fatalf("state %q, want retired", m.State)
	}
	if _, err := s.Send(ctx, SendOpts{Room: "r", From: "coordinator", To: "w", Body: "one more"}); !errors.Is(err, ErrReuse) {
		t.Fatalf("send to a finished member: %v, want refusal", err)
	}
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Kind: "fyi", Body: "noted"})

	first, _ := s.GetMember(ctx, "r", "w")
	err = RunWorkerLoop(ctx, WorkerConfig{Store: s, Req: req, RunTurn: func(_ context.Context, tr Turn) error {
		if tr.Resume || tr.SessionID == first.SessionID {
			t.Errorf("respawn of a finished member resumed %s (resume %v)", tr.SessionID, tr.Resume)
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestWorkerWhoseQuestionWasAnsweredRetiresAtTurnEnd(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	join(t, s, "r", "coordinator", "coordinator", "")
	req := SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "omp", Workspace: t.TempDir()}
	done := make(chan error, 1)
	go func() {
		done <- RunWorkerLoop(ctx, WorkerConfig{Store: s, Req: req, RunTurn: func(context.Context, Turn) error {
			question(t, s, "r", "w")
			send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Body: "the left one"})
			_, _, err := s.Poll(ctx, ReadOpts{Room: "r", Agent: "w"})
			return err
		}})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("an answered question kept the worker waiting")
	}
}

func TestSendLeavesMembersSpawnedBeforeTheRuleAlone(t *testing.T) {
	s := open(t, t.TempDir())
	if _, err := s.Join(context.Background(), JoinOpts{Room: "r", Agent: "old", PID: 1}); err != nil {
		t.Fatal(err)
	}
	s.Judge = nil
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "old", Body: "one more"})
}

func TestSendRefusesColdNewTaskAndBroadcast(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	now := time.Now()
	s.now = func() time.Time { return now }
	if _, err := s.Join(ctx, JoinOpts{Room: "r", Agent: "w", Track: "pagination", OneTask: true}); err != nil {
		t.Fatal(err)
	}
	refused := func(o SendOpts, want string) {
		t.Helper()
		_, err := s.Send(ctx, o)
		if !errors.Is(err, ErrReuse) || !strings.Contains(err.Error(), want) {
			t.Fatalf("send %+v: %v, want refusal saying %q", o, err, want)
		}
	}
	msg := SendOpts{Room: "r", From: "coordinator", To: "w", Body: "and migrate auth"}
	send(t, s, msg)
	refused(SendOpts{Room: "r", From: "coordinator", Body: "all hands"}, "broadcast")
	s.Judge = func(_ context.Context, brief, body string) (bool, error) {
		if brief != "pagination" || body != msg.Body {
			t.Errorf("judge got %q / %q", brief, body)
		}
		return true, nil
	}
	refused(msg, "outside its brief")
	s.Judge = func(context.Context, string, string) (bool, error) { return false, errors.New("gateway down") }
	refused(msg, "gateway down")
	s.Judge = nil
	refused(msg, "no judge")
	now = now.Add(ColdAfter)
	if err := s.TouchPresence(ctx, "r", "w"); err != nil {
		t.Fatal(err)
	}
	refused(msg, "cold")
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Kind: "stop", Body: "bye"})
}

func TestWaitWakesOnAPostFromAnotherProcess(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	reader, writer := open(t, state), open(t, state)
	join(t, reader, "r", "a", "worker", "")
	got := make(chan []Message, 1)
	go func() {
		msgs, _, _ := reader.Wait(ctx, ReadOpts{Room: "r", Agent: "a", Timeout: 5 * time.Second})
		got <- msgs
	}()
	time.Sleep(50 * time.Millisecond)
	m := send(t, writer, SendOpts{Room: "r", From: "b", To: "a", Body: "hi"})
	select {
	case msgs := <-got:
		if !reflect.DeepEqual(ids(msgs), []int64{m.ID}) {
			t.Fatalf("got %v", ids(msgs))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("wait never woke")
	}
}

func TestConcurrentWritersLoseNothing(t *testing.T) {
	state := t.TempDir()
	const writers, each = 6, 40
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := Open(state)
			if err != nil {
				errs <- err
				return
			}
			defer s.Close()
			for i := range each {
				if _, err := s.Send(context.Background(), SendOpts{Room: "r", From: "w" + string(rune('a'+w)), To: "all", Body: strings.Repeat("x", i)}); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	s := open(t, state)
	msgs, err := s.History(context.Background(), "r", writers*each+10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != writers*each {
		t.Fatalf("%d messages, want %d", len(msgs), writers*each)
	}
	for i := 1; i < len(msgs); i++ {
		if msgs[i].ID <= msgs[i-1].ID {
			t.Fatalf("ids out of order at %d: %d after %d", i, msgs[i].ID, msgs[i-1].ID)
		}
	}
}

func TestRollMovesMembersAndCommandsFollow(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	join(t, s, "old", "a", "worker", "")
	if err := s.SetNotes(ctx, "old", "a", "remember the schema"); err != nil {
		t.Fatal(err)
	}
	if err := s.RollRoom(ctx, "old", "new"); err != nil {
		t.Fatal(err)
	}
	room, moved, err := s.ResolveRoom(ctx, "old")
	if err != nil || room != "new" || !moved {
		t.Fatalf("resolve: %q %v %v", room, moved, err)
	}
	if notes, _ := s.Notes(ctx, "new", "a"); notes != "remember the schema" {
		t.Fatalf("notes %q did not move", notes)
	}
	if err := s.RollRoom(ctx, "old", "new"); err == nil {
		t.Fatal("rolled onto an existing room")
	}
}

func TestPresenceGoesGoneAfterTTL(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	t0 := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return t0 }
	join(t, s, "r", "a", "worker", "")
	if m, _ := s.GetMember(ctx, "r", "a"); m.State != "idle" {
		t.Fatalf("state %q, want idle", m.State)
	}
	s.now = func() time.Time { return t0.Add(PresenceTTL + time.Second) }
	if m, _ := s.GetMember(ctx, "r", "a"); m.State != "gone" {
		t.Fatalf("state %q, want gone", m.State)
	}
}

func TestSpawnPolicyValidatesRequests(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "allowed")
	if err := os.MkdirAll(allowed, 0o755); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(allowed, "brief.md")
	os.WriteFile(brief, []byte("do it"), 0o600)
	policy := SpawnPolicy{
		AllowedHarnesses: []string{"claude", "omp"},
		AllowModel:       func(m string) bool { return m == "claude-sonnet-5-5" },
	}
	ok := SpawnRequest{Room: "r", Agent: "a", Harness: "claude", Model: "claude-sonnet-5-5", Workspace: allowed, Brief: "brief.md"}
	if err := ValidateSpawnRequest(&ok, policy); err != nil {
		t.Fatalf("allowed request: %v", err)
	}
	if want, _ := filepath.EvalSymlinks(brief); ok.Brief != want {
		t.Fatalf("brief %q, want canonical %q", ok.Brief, want)
	}
	for name, mut := range map[string]func(*SpawnRequest){
		"brief is a directory":   func(r *SpawnRequest) { r.Brief = allowed },
		"unknown harness":        func(r *SpawnRequest) { r.Harness = "bash" },
		"model not in config":    func(r *SpawnRequest) { r.Model = "evil-model" },
		"model with shell chars": func(r *SpawnRequest) { r.Model = "m;rm -rf ~" },
		"base ref as a flag":     func(r *SpawnRequest) { r.BaseRef = "--upload-pack=x" },
		"agent id with a slash":  func(r *SpawnRequest) { r.Agent = "../a" },
		"room with a space":      func(r *SpawnRequest) { r.Room = "a b" },
		"workspace missing":      func(r *SpawnRequest) { r.Workspace = filepath.Join(root, "nope") },
	} {
		req := SpawnRequest{Room: "r", Agent: "a", Harness: "claude", Model: "claude-sonnet-5-5", Workspace: allowed, Brief: "brief.md"}
		mut(&req)
		if err := ValidateSpawnRequest(&req, policy); err == nil {
			t.Errorf("%s: allowed", name)
		}
	}
}

type journalEntry struct {
	CustomType string         `json:"customType"`
	Data       map[string]any `json:"data"`
}

func readJournal(t *testing.T, state string) []journalEntry {
	t.Helper()
	var out []journalEntry
	if _, err := ReadJournal(context.Background(), state, 0, func(_ int64, line []byte) error {
		var e journalEntry
		if err := json.Unmarshal(line, &e); err != nil {
			return err
		}
		out = append(out, e)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestWorkerLoopRunsBriefThenWakesThenRetires(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	s := open(t, state)
	j, err := OpenJournal(state)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	ws := t.TempDir()
	brief := filepath.Join(ws, "brief.md")
	os.WriteFile(brief, []byte("BUILD THE THING"), 0o600)

	type turn struct {
		prompt, sid string
		resume      bool
	}
	turns := make(chan turn, 8)
	fail := errors.New("boom")
	n := 0
	req := SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "claude", Workspace: ws, Brief: brief, Decision: "d1"}
	done := make(chan error, 1)
	go func() {
		done <- RunWorkerLoop(ctx, WorkerConfig{Store: s, Journal: j, Req: req, LogPath: "/log", RunTurn: func(_ context.Context, tr Turn) error {
			turns <- turn{tr.Prompt, tr.SessionID, tr.Resume}
			n++
			if n == 1 {
				question(t, s, "r", "w")
			}
			if n == 2 {
				return &exec.ExitError{}
			}
			if n == 3 {
				return fail
			}
			return nil
		}})
	}()
	first := <-turns
	if !strings.Contains(first.prompt, "BUILD THE THING") || first.resume || first.sid == "" {
		t.Fatalf("first turn %+v: want the brief, a fresh pinned session", first)
	}
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Topic: "schema", Body: "add an index"})
	second := <-turns
	if !strings.Contains(second.prompt, "add an index") || !second.resume || second.sid != first.sid {
		t.Fatalf("second turn %+v: want the message, resuming %s", second, first.sid)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if m, _ := s.Tail(ctx, "r", 5); len(m) > 0 && m[len(m)-1].Kind == "system" {
			if m[len(m)-1].To != "coordinator" || !strings.Contains(m[len(m)-1].Body, "/log") {
				t.Fatalf("failure post %+v", m[len(m)-1])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a failed turn posted nothing")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if m, _ := s.GetMember(ctx, "r", "w"); m.State != "blocked" {
		t.Fatalf("state %q after a failed turn, want blocked", m.State)
	}
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Kind: "stop", Body: "done"})
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not retire on stop")
	}
	if m, _ := s.GetMember(ctx, "r", "w"); m.State != "retired" || m.SessionID != first.sid {
		t.Fatalf("member %+v: want retired with session %s", m, first.sid)
	}
	var outcomes []any
	for _, e := range readJournal(t, state) {
		outcomes = append(outcomes, e.Data["signals"])
	}
	if !reflect.DeepEqual(outcomes, []any{map[string]any{"exit_code": float64(-1)}}) {
		t.Fatalf("outcomes %v, want the failed turn's exit code", outcomes)
	}
}

func TestWorkerEnvPinsIdentityAndDropsSessionMarkers(t *testing.T) {
	base := []string{"PATH=/bin", "SBX_SESSION=x", "SBX_SANDBOXED=1", "HC_TERMINAL_ID=t", "SWARM_AGENT=coordinator", "HOME=/h"}
	got := workerEnv(base, "r", "w")
	want := []string{"PATH=/bin", "HOME=/h", "SWARM_ROOM=r", "SWARM_AGENT=w"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func roomNames(rooms []Room) []string {
	out := []string{}
	for _, r := range rooms {
		out = append(out, r.Name)
	}
	return out
}

// The picker lists only rooms someone is in now. A worker mid-turn far past PresenceTTL stays
// present through its loop's heartbeat; finished, archived, rolled, all-retired and silent rooms
// stay hidden.
func TestLiveRoomsKeepBusyWorkersAndHideDeadRooms(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	s.now, s.heartbeat = c.now, 10*time.Millisecond
	for _, r := range []string{"finished", "archived", "old", "retired", "silent", "busy"} {
		join(t, s, r, "w", "worker", "")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.FinishRoom(ctx, "finished", "coordinator", "end"); err != nil {
		t.Fatal(err)
	}
	must(s.ArchiveRoom(ctx, "archived"))
	must(s.RollRoom(ctx, "old", "new"))
	must(s.SetState(ctx, "retired", "w", "retired", ""))

	inTurn, release := make(chan struct{}), make(chan struct{})
	go RunWorkerLoop(ctx, WorkerConfig{Store: s, Req: SpawnRequest{Room: "busy", Agent: "w", Role: "worker", Harness: "omp", Workspace: t.TempDir()},
		RunTurn: func(context.Context, Turn) error {
			close(inTurn)
			<-release
			return nil
		}})
	<-inTurn
	defer close(release)
	c.add(PresenceTTL + time.Minute) // the turn has run 4 minutes; "new" inherited a stale member
	time.Sleep(60 * time.Millisecond)

	rooms, err := s.LiveRooms(ctx)
	must(err)
	if got := roomNames(rooms); !reflect.DeepEqual(got, []string{"busy"}) {
		t.Fatalf("live rooms %v, want [busy]", got)
	}
	if rooms[0].Live != 1 || rooms[0].Members != 1 {
		t.Fatalf("busy room %+v", rooms[0])
	}
	if m, _ := s.GetMember(ctx, "busy", "w"); m.State != "working" {
		t.Fatalf("busy worker shows %q, want working", m.State)
	}
}

func TestSetStateTracksStateSince(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	cur := time.UnixMilli(1_800_000_000_000)
	s.now = func() time.Time { return cur }

	m, err := s.Join(ctx, JoinOpts{Room: "r", Agent: "w", Role: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	if m.StateSince != cur.UnixMilli() {
		t.Fatalf("after Join: state_since=%d, want %d", m.StateSince, cur.UnixMilli())
	}

	// Setting the same state keeps state_since unchanged.
	cur = cur.Add(10 * time.Second)
	if err := s.SetState(ctx, "r", "w", "idle", "still idle"); err != nil {
		t.Fatal(err)
	}
	m, err = s.GetMember(ctx, "r", "w")
	if err != nil {
		t.Fatal(err)
	}
	if m.StateSince != 1_800_000_000_000 {
		t.Fatalf("same state moved state_since to %d", m.StateSince)
	}

	// Changing state updates state_since to now.
	cur = cur.Add(20 * time.Second)
	if err := s.SetState(ctx, "r", "w", "working", "building"); err != nil {
		t.Fatal(err)
	}
	m, err = s.GetMember(ctx, "r", "w")
	if err != nil {
		t.Fatal(err)
	}
	if m.StateSince != cur.UnixMilli() {
		t.Fatalf("new state: state_since=%d, want %d", m.StateSince, cur.UnixMilli())
	}
}

func TestMigrateAddsStateSince(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	if err := os.MkdirAll(Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+DBPath(state))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE members (
		room       TEXT NOT NULL,
		agent      TEXT NOT NULL,
		role       TEXT NOT NULL DEFAULT 'worker',
		grp        TEXT NOT NULL DEFAULT '',
		track      TEXT NOT NULL DEFAULT '',
		harness    TEXT NOT NULL DEFAULT '',
		model      TEXT NOT NULL DEFAULT '',
		workspace  TEXT NOT NULL DEFAULT '',
		brief      TEXT NOT NULL DEFAULT '',
		state      TEXT NOT NULL DEFAULT 'idle',
		doing      TEXT NOT NULL DEFAULT '',
		verified   INTEGER NOT NULL DEFAULT 0,
		cursor     INTEGER NOT NULL DEFAULT 0,
		pid        INTEGER NOT NULL DEFAULT 0,
		session_id TEXT NOT NULL DEFAULT '',
		decision   TEXT NOT NULL DEFAULT '',
		notes      TEXT NOT NULL DEFAULT '',
		joined_at  INTEGER NOT NULL,
		last_seen  INTEGER NOT NULL,
		PRIMARY KEY (room, agent)
	) WITHOUT ROWID;
	INSERT INTO members(room, agent, joined_at, last_seen) VALUES('r', 'old', 1000, 1000);`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}

	s := open(t, state)
	m, err := s.GetMember(ctx, "r", "old")
	if err != nil {
		t.Fatal(err)
	}
	if m.StateSince != 0 {
		t.Fatalf("migrated row state_since=%d, want 0", m.StateSince)
	}
}

func TestUrgentSteersRunningTurn(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := open(t, t.TempDir())

	inTurn1 := make(chan struct{})
	gotSteer := make(chan string, 1)
	releaseTurn1 := make(chan struct{})
	turn2Prompt := make(chan string, 1)
	n := 0

	done := make(chan error, 1)
	go func() {
		done <- RunWorkerLoop(ctx, WorkerConfig{
			Store: s,
			Req:   SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "omp", Workspace: t.TempDir()},
			RunTurn: func(_ context.Context, turn Turn) error {
				n++
				if n == 1 {
					close(inTurn1)
					st := <-turn.Steer
					if st.Abort {
						t.Errorf("expected live steer, got abort")
					}
					gotSteer <- st.Text
					st.Ack <- nil
					<-releaseTurn1
					return nil
				}
				turn2Prompt <- turn.Prompt
				cancel()
				return nil
			},
		})
	}()

	<-inTurn1
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Topic: "hotfix", Urgent: true, Body: "pivot now"})
	steered := <-gotSteer
	if !strings.Contains(steered, "pivot now") || !strings.Contains(steered, "URGENT") {
		t.Fatalf("steer text %q missing urgent body/marker", steered)
	}

	// Normal message arriving mid-turn after steer must still wake the next turn alone.
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Topic: "followup", Body: "normal follow-up"})
	close(releaseTurn1)

	p2 := <-turn2Prompt
	if !strings.Contains(p2, "normal follow-up") {
		t.Fatalf("turn 2 prompt %q missing normal follow-up", p2)
	}
	if strings.Contains(p2, "pivot now") {
		t.Fatalf("turn 2 prompt %q re-delivered already-steered urgent message", p2)
	}
	<-done
}

func TestUrgentFallsBackToInterruptResume(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	state := t.TempDir()
	s := open(t, state)
	j, err := OpenJournal(state)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	inTurn1 := make(chan struct{})
	type rec struct {
		prompt, sid string
		resume      bool
	}
	turns := make(chan rec, 4)
	n := 0

	done := make(chan error, 1)
	go func() {
		done <- RunWorkerLoop(ctx, WorkerConfig{
			Store:   s,
			Journal: j,
			Req:     SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "omp", Workspace: t.TempDir(), Decision: "dw"},
			LogPath: "/log",
			RunTurn: func(_ context.Context, turn Turn) error {
				turns <- rec{turn.Prompt, turn.SessionID, turn.Resume}
				n++
				if n == 1 {
					close(inTurn1)
					st := <-turn.Steer
					st.Ack <- errors.New("steer unsupported")
					ab := <-turn.Steer
					if !ab.Abort {
						t.Errorf("expected abort after failed steer")
					}
					ab.Ack <- nil
					return errors.New("aborted")
				}
				cancel()
				return nil
			},
		})
	}()

	t1 := <-turns
	<-inTurn1
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Topic: "urgent-fix", Urgent: true, Body: "switch branch"})

	t2 := <-turns
	if !t2.resume || t2.sid != t1.sid || t2.sid == "" {
		t.Fatalf("turn 2 = %+v, want resume=true sid=%q", t2, t1.sid)
	}
	if !strings.Contains(t2.prompt, "switch branch") {
		t.Fatalf("turn 2 prompt %q missing urgent body", t2.prompt)
	}
	<-done

	m, err := s.GetMember(context.Background(), "r", "w")
	if err != nil {
		t.Fatal(err)
	}
	if m.SessionID != t1.sid {
		t.Fatalf("saved session_id=%q, want %q", m.SessionID, t1.sid)
	}
	if m.State == "blocked" {
		t.Fatalf("preempted turn set member state to blocked")
	}
	msgs, err := s.Tail(context.Background(), "r", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range msgs {
		if msg.Kind == "system" {
			t.Fatalf("unexpected system failure post on preempted turn: %+v", msg)
		}
	}
	for _, e := range readJournal(t, state) {
		if e.CustomType == OutcomeType {
			t.Fatalf("unexpected journal outcome on preempted turn: %+v", e)
		}
	}
}

func TestUrgentStopEndsTurnAndRetires(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())

	inTurn := make(chan struct{})
	gotAbort := make(chan bool, 1)
	done := make(chan error, 1)
	go func() {
		done <- RunWorkerLoop(ctx, WorkerConfig{
			Store: s,
			Req:   SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "omp", Workspace: t.TempDir()},
			RunTurn: func(_ context.Context, turn Turn) error {
				close(inTurn)
				st := <-turn.Steer
				gotAbort <- st.Abort
				st.Ack <- nil
				return errors.New("aborted")
			},
		})
	}()

	<-inTurn
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Kind: "stop", Urgent: true, Body: "halt now"})

	if !<-gotAbort {
		t.Fatalf("urgent stop did not send Abort")
	}
	if err := <-done; err != nil {
		t.Fatalf("worker loop returned error: %v", err)
	}
	m, err := s.GetMember(ctx, "r", "w")
	if err != nil {
		t.Fatal(err)
	}
	if m.State != "retired" {
		t.Fatalf("member state=%q, want retired", m.State)
	}
}

func TestNormalAndCcMessagesNeverPreempt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := open(t, t.TempDir())

	inTurn := make(chan struct{})
	release := make(chan struct{})
	steered := false
	done := make(chan error, 1)
	go func() {
		done <- RunWorkerLoop(ctx, WorkerConfig{
			Store: s,
			Req:   SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "omp", Workspace: t.TempDir()},
			RunTurn: func(_ context.Context, turn Turn) error {
				close(inTurn)
				select {
				case st := <-turn.Steer:
					steered = true
					st.Ack <- nil
				case <-release:
				}
				cancel()
				return nil
			},
		})
	}()

	<-inTurn
	// Normal message to w
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Body: "normal msg"})
	// Urgent message with w only on CC
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "other", CC: "w", Urgent: true, Body: "urgent for other"})
	time.Sleep(60 * time.Millisecond)
	close(release)
	<-done

	if steered {
		t.Fatalf("normal or cc urgent message preempted running turn")
	}
}

func TestSendRejectsUrgentBroadcastAndFyi(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())

	cases := []SendOpts{
		{Room: "r", From: "coordinator", To: "all", Urgent: true, Body: "broadcast"},
		{Room: "r", From: "coordinator", Urgent: true, Body: "default all"},
		{Room: "r", From: "coordinator", To: "w,all", Urgent: true, Body: "mixed all"},
		{Room: "r", From: "coordinator", To: "w", Kind: "fyi", Urgent: true, Body: "fyi"},
		{Room: "r", From: "coordinator", To: "w", Kind: "ack", Urgent: true, Body: "ack"},
	}
	for _, tc := range cases {
		if _, err := s.Send(ctx, tc); err == nil {
			t.Errorf("Send(%+v) succeeded, want error", tc)
		}
	}
}

func TestOpenAddsUrgentColumns(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	if err := os.MkdirAll(Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+DBPath(state))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
	CREATE TABLE members (
		room       TEXT NOT NULL,
		agent      TEXT NOT NULL,
		role       TEXT NOT NULL DEFAULT 'worker',
		grp        TEXT NOT NULL DEFAULT '',
		track      TEXT NOT NULL DEFAULT '',
		harness    TEXT NOT NULL DEFAULT '',
		model      TEXT NOT NULL DEFAULT '',
		workspace  TEXT NOT NULL DEFAULT '',
		brief      TEXT NOT NULL DEFAULT '',
		state      TEXT NOT NULL DEFAULT 'idle',
		doing      TEXT NOT NULL DEFAULT '',
		verified   INTEGER NOT NULL DEFAULT 0,
		cursor     INTEGER NOT NULL DEFAULT 0,
		pid        INTEGER NOT NULL DEFAULT 0,
		session_id TEXT NOT NULL DEFAULT '',
		decision   TEXT NOT NULL DEFAULT '',
		notes      TEXT NOT NULL DEFAULT '',
		joined_at  INTEGER NOT NULL,
		last_seen  INTEGER NOT NULL,
		state_since INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (room, agent)
	) WITHOUT ROWID;
	CREATE TABLE messages (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		room       TEXT NOT NULL,
		sender     TEXT NOT NULL,
		to_list    TEXT NOT NULL DEFAULT 'all',
		cc_list    TEXT NOT NULL DEFAULT '',
		topic      TEXT NOT NULL DEFAULT '',
		kind       TEXT NOT NULL DEFAULT 'msg',
		reply_to   INTEGER NOT NULL DEFAULT 0,
		sha        TEXT NOT NULL DEFAULT '',
		status     TEXT NOT NULL DEFAULT '',
		body       TEXT NOT NULL,
		proof      TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	);
	INSERT INTO members(room, agent, joined_at, last_seen) VALUES('r', 'w', 1000, 1000);`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}

	s := open(t, state)
	msg := send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Urgent: true, Body: "ping"})
	if !msg.Urgent {
		t.Fatalf("sent message Urgent=false, want true")
	}
	pending, err := s.UrgentPending(ctx, "r", "w")
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != msg.ID {
		t.Fatalf("UrgentPending=%+v, want [%d]", pending, msg.ID)
	}
	if err := s.MarkUrgent(ctx, "r", "w", msg.ID); err != nil {
		t.Fatal(err)
	}
	pending, err = s.UrgentPending(ctx, "r", "w")
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("UrgentPending after MarkUrgent=%+v, want empty", pending)
	}
}

// Finding 1: urgent_cursor must only suppress urgent messages directly in To, never urgent CC messages.
func TestUrgentCursorDoesNotHideUrgentCC(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	join(t, s, "r", "w", "worker", "")
	join(t, s, "r", "other", "worker", "")

	ccUrgent := send(t, s, SendOpts{Room: "r", From: "coordinator", To: "other", CC: "w", Urgent: true, Body: "cc urgent"})
	toUrgent := send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Urgent: true, Body: "to urgent"})

	if err := s.MarkUrgent(ctx, "r", "w", toUrgent.ID); err != nil {
		t.Fatal(err)
	}

	msgs, _, err := s.Poll(ctx, ReadOpts{Room: "r", Agent: "w"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := ids(msgs), []int64{ccUrgent.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Poll=%v, want urgent CC %v (and not steered To %d)", got, want, toUrgent.ID)
	}
}

// Finding 2: if the runner acks a steer with nil and immediately returns, the watcher must still MarkUrgent.
func TestSteerAckBeforeTurnEndStillMarksUrgent(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	s.pollInterval = 2 * time.Millisecond
	join(t, s, "r", "w", "worker", "")

	cfg := WorkerConfig{
		Store: s,
		Req:   SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "omp", Workspace: t.TempDir()},
		RunTurn: func(_ context.Context, turn Turn) error {
			// Let the watcher poll and park on steerCh so this goroutine runs the
			// receive -> ack -> return -> close(turnDone) sequence without yielding.
			time.Sleep(5 * time.Millisecond)
			st := <-turn.Steer
			st.Ack <- nil
			return nil
		},
	}

	// Run enough iterations that a select race between <-ack and <-turnDone would reliably fail without draining ack.
	for i := range 25 {
		msg := send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Urgent: true, Body: "steer at turn end"})
		preempted, pending, err := runOneTurn(ctx, cfg, "work", "sid-1", false, "work")
		if err != nil || preempted || len(pending) != 0 {
			t.Fatalf("iter %d: runOneTurn=(%v, %v, %v), want (false, nil, nil)", i, preempted, pending, err)
		}
		unread, err := s.Inbox(ctx, ReadOpts{Room: "r", Agent: "w"})
		if err != nil {
			t.Fatal(err)
		}
		if len(unread) != 0 {
			t.Fatalf("iter %d: steered urgent msg %d still unread in Inbox: %v", i, msg.ID, ids(unread))
		}
	}
}

// Finding 4: a runner that stalls on steer must time out after abortTimeout and fall back to abort+resume.
func TestStalledSteerTimesOutAndAbortsToResume(t *testing.T) {
	origTimeout := abortTimeout
	abortTimeout = 40 * time.Millisecond
	t.Cleanup(func() { abortTimeout = origTimeout })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := open(t, t.TempDir())

	inTurn1 := make(chan struct{})
	type rec struct {
		prompt, sid string
		resume      bool
	}
	turns := make(chan rec, 4)
	n := 0

	done := make(chan error, 1)
	go func() {
		done <- RunWorkerLoop(ctx, WorkerConfig{
			Store: s,
			Req:   SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "omp", Workspace: t.TempDir()},
			RunTurn: func(turnCtx context.Context, turn Turn) error {
				turns <- rec{turn.Prompt, turn.SessionID, turn.Resume}
				n++
				if n == 1 {
					close(inTurn1)
					// Stall: never read turn.Steer; wait until the watcher cancels turnCtx.
					<-turnCtx.Done()
					return turnCtx.Err()
				}
				cancel()
				return nil
			},
		})
	}()

	t1 := <-turns
	<-inTurn1
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Urgent: true, Body: "unblock via abort"})

	select {
	case t2 := <-turns:
		if !t2.resume || t2.sid != t1.sid || !strings.Contains(t2.prompt, "unblock via abort") {
			t.Fatalf("turn 2 = %+v, want resume=true sid=%q containing urgent body", t2, t1.sid)
		}
	case <-time.After(1500 * time.Millisecond):
		cancel()
		t.Fatal("stalled steer blocked abort+resume")
	}
	<-done
}

// Finding 7: if the turn fails before an abort is handed to the runner, treat it as a real failure and keep urgent pending.
func TestTurnFailureBeforeAbortIsNotClassifiedAsPreemption(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	s := open(t, state)
	s.pollInterval = 5 * time.Millisecond
	j, err := OpenJournal(state)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	if _, err := s.Join(ctx, JoinOpts{Room: "r", Agent: "w", Role: "worker", Decision: "dw"}); err != nil {
		t.Fatal(err)
	}

	inTurn := make(chan struct{})
	crashErr := errors.New("real turn crash")
	cfg := WorkerConfig{
		Store:   s,
		Journal: j,
		Req:     SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "omp", Workspace: t.TempDir(), Decision: "dw"},
		LogPath: "/log",
		RunTurn: func(_ context.Context, turn Turn) error {
			close(inTurn)
			st := <-turn.Steer
			st.Ack <- errors.New("steer unsupported")
			// Crash immediately without accepting the subsequent Abort.
			return crashErr
		},
	}

	type res struct {
		preempted bool
		pending   []Message
		err       error
	}
	out := make(chan res, 1)
	go func() {
		p, pend, err := runOneTurn(ctx, cfg, "work", "sid-1", false, "work")
		out <- res{p, pend, err}
	}()

	<-inTurn
	msg := send(t, s, SendOpts{Room: "r", From: "coordinator", To: "w", Urgent: true, Body: "keep pending"})

	r := <-out
	if r.preempted {
		t.Fatalf("real crash classified as preempted (pending=%v, err=%v)", ids(r.pending), r.err)
	}
	if !errors.Is(r.err, crashErr) {
		t.Fatalf("err=%v, want %v", r.err, crashErr)
	}
	if len(r.pending) != 0 {
		t.Fatalf("pending=%v, want nil so Wait delivers it later", ids(r.pending))
	}
	m, err := s.GetMember(ctx, "r", "w")
	if err != nil {
		t.Fatal(err)
	}
	if m.State != "blocked" {
		t.Fatalf("member state=%q, want blocked", m.State)
	}
	pending, err := s.UrgentPending(ctx, "r", "w")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := ids(pending), []int64{msg.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("UrgentPending=%v, want %v unmarked", got, want)
	}
}

// Finding 8: concurrent Open calls racing on an old-schema DB must all succeed without busy or duplicate-column errors.
func TestConcurrentOpenMigration(t *testing.T) {
	const oldSchema = `
	CREATE TABLE members (
		room       TEXT NOT NULL,
		agent      TEXT NOT NULL,
		role       TEXT NOT NULL DEFAULT 'worker',
		grp        TEXT NOT NULL DEFAULT '',
		track      TEXT NOT NULL DEFAULT '',
		harness    TEXT NOT NULL DEFAULT '',
		model      TEXT NOT NULL DEFAULT '',
		workspace  TEXT NOT NULL DEFAULT '',
		brief      TEXT NOT NULL DEFAULT '',
		state      TEXT NOT NULL DEFAULT 'idle',
		doing      TEXT NOT NULL DEFAULT '',
		verified   INTEGER NOT NULL DEFAULT 0,
		cursor     INTEGER NOT NULL DEFAULT 0,
		pid        INTEGER NOT NULL DEFAULT 0,
		session_id TEXT NOT NULL DEFAULT '',
		decision   TEXT NOT NULL DEFAULT '',
		notes      TEXT NOT NULL DEFAULT '',
		joined_at  INTEGER NOT NULL,
		last_seen  INTEGER NOT NULL,
		PRIMARY KEY (room, agent)
	) WITHOUT ROWID;
	CREATE TABLE messages (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		room       TEXT NOT NULL,
		sender     TEXT NOT NULL,
		to_list    TEXT NOT NULL DEFAULT 'all',
		cc_list    TEXT NOT NULL DEFAULT '',
		topic      TEXT NOT NULL DEFAULT '',
		kind       TEXT NOT NULL DEFAULT 'msg',
		reply_to   INTEGER NOT NULL DEFAULT 0,
		sha        TEXT NOT NULL DEFAULT '',
		status     TEXT NOT NULL DEFAULT '',
		body       TEXT NOT NULL,
		proof      TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	);`

	for round := range 10 {
		state := t.TempDir()
		if err := os.MkdirAll(Dir(state), 0o700); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", "file:"+DBPath(state)+"?_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(oldSchema)
		db.Close()
		if err != nil {
			t.Fatal(err)
		}

		const openers = 8
		start := make(chan struct{})
		errs := make(chan error, openers)
		var wg sync.WaitGroup
		for range openers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				s, err := Open(state)
				if err != nil {
					errs <- err
					return
				}
				_ = s.Close()
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("round %d: concurrent Open failed: %v", round, err)
		}
	}
}

func TestWorkerBriefIsFrozenAtSpawn(t *testing.T) {
	dir := t.TempDir()
	out, bin, brief := filepath.Join(dir, "args"), filepath.Join(dir, "paddock"), filepath.Join(dir, "brief.md")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + out + ".tmp && mv " + out + ".tmp " + out + "\n"
	for path, body := range map[string]string{bin: script, brief: "fix the parser"} {
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	req := SpawnRequest{Room: "r", Agent: "a", Role: "worker", Workspace: dir, Brief: brief}
	if _, err := StartWorker(bin, filepath.Join(dir, "state"), os.Environ(), req); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brief, []byte("fix the parser, then the lexer"), 0o600); err != nil {
		t.Fatal(err)
	}
	var args []string
	for deadline := time.Now().Add(5 * time.Second); args == nil; time.Sleep(10 * time.Millisecond) {
		if data, err := os.ReadFile(out); err == nil {
			args = strings.Split(string(data), "\n")
		} else if time.Now().After(deadline) {
			t.Fatal("the worker never started")
		}
	}
	got, err := os.ReadFile(args[slices.Index(args, "--brief")+1])
	if err != nil || string(got) != "fix the parser" {
		t.Fatalf("worker's brief reads %q, %v after the original was edited", got, err)
	}
}

func TestFreezeBriefKeepsEachVersionApart(t *testing.T) {
	dir := t.TempDir()
	src, log := filepath.Join(dir, "brief.md"), filepath.Join(dir, "a.log")
	freeze := func(body string) string {
		t.Helper()
		if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		path, err := freezeBrief(src, log)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	first := freeze("fix the parser")
	second := freeze("fix the parser, then the lexer")
	if again := freeze("fix the parser"); again != first || second == first {
		t.Fatalf("same text gave %s then %s, other text gave %s", first, again, second)
	}
	for path, want := range map[string]string{first: "fix the parser", second: "fix the parser, then the lexer"} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s reads %q, %v; want %q", path, got, err, want)
		}
	}
}

func TestWarmRespawnResumesOnlyOnTheSameBrief(t *testing.T) {
	for name, c := range map[string]struct {
		edit   string
		resume bool
	}{"same brief": {"fix the parser", true}, "edited brief": {"fix the parser, then the lexer", false}} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			s := open(t, dir)
			src := filepath.Join(dir, "brief.md")
			spawn := func(body string, turn func(Turn)) {
				t.Helper()
				if err := os.WriteFile(src, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
				frozen, err := freezeBrief(src, filepath.Join(dir, "w.log"))
				if err != nil {
					t.Fatal(err)
				}
				req := SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "omp", Workspace: dir, Brief: frozen}
				if err := RunWorkerLoop(ctx, WorkerConfig{Store: s, Req: req, RunTurn: func(_ context.Context, tr Turn) error {
					turn(tr)
					return nil
				}}); err != nil {
					t.Fatal(err)
				}
			}
			spawn("fix the parser", func(Turn) {})
			if err := s.SetState(ctx, "r", "w", "working", "killed mid-task"); err != nil {
				t.Fatal(err)
			}
			prior, err := s.GetMember(ctx, "r", "w")
			if err != nil || prior.SessionID == "" {
				t.Fatalf("no session to resume: %+v, %v", prior, err)
			}
			spawn(c.edit, func(tr Turn) {
				if tr.Resume != c.resume || (tr.SessionID == prior.SessionID) != c.resume {
					t.Errorf("respawn ran session %s with resume %v; prior session %s, want resume %v", tr.SessionID, tr.Resume, prior.SessionID, c.resume)
				}
			})
		})
	}
}

func TestRetryOfReadsTheFailedMember(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	if _, err := s.Join(ctx, JoinOpts{Room: "r", Agent: "a", Model: "gw/hydrogen", Decision: "d1", PID: 1}); err != nil {
		t.Fatal(err)
	}
	got, err := s.RetryOf(ctx, "r", "a")
	if want := (Retry{Agent: "a", Model: "gw/hydrogen", Decision: "d1"}); err != nil || got != want {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
	if _, err := s.RetryOf(ctx, "r", "missing"); err == nil {
		t.Fatal("a retry of an unknown member was accepted")
	}
}

func TestWorkerJournalsSuccessOnlyWhenItsTaskIsDone(t *testing.T) {
	crash := errors.New("boom")
	for name, c := range map[string]struct {
		turn func(s *Store, n int, tr Turn) error
		wake SendOpts
		want []any
	}{
		"finished": {
			turn: func(*Store, int, Turn) error { return nil },
			want: []any{map[string]any{"exit_code": float64(0)}},
		},
		"finished after its question was answered": {
			turn: func(s *Store, n int, _ Turn) error {
				if n == 1 {
					question(t, s, "r", "w")
				}
				return nil
			},
			wake: SendOpts{Topic: "answer", Body: "yes"},
			want: []any{map[string]any{"exit_code": float64(0)}},
		},
		"stopped while its question was open": {
			turn: func(s *Store, _ int, _ Turn) error { question(t, s, "r", "w"); return nil },
			wake: SendOpts{Kind: "stop", Body: "bye"},
		},
		"stopped mid-turn": {
			turn: func(_ *Store, _ int, tr Turn) error {
				st := <-tr.Steer
				st.Ack <- nil
				return nil
			},
			wake: SendOpts{Kind: "stop", Urgent: true, Body: "halt"},
		},
		"finished after a crash": {
			turn: func(_ *Store, n int, _ Turn) error {
				if n == 1 {
					return crash
				}
				return nil
			},
			wake: SendOpts{Topic: "again", Body: "try again"},
			want: []any{map[string]any{"exit_code": float64(1)}, map[string]any{"exit_code": float64(0)}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			state := t.TempDir()
			s := open(t, state)
			j, err := OpenJournal(state)
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			req := SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "omp", Workspace: t.TempDir(), Decision: "d1"}
			started, done := make(chan struct{}, 8), make(chan error, 1)
			n := 0
			go func() {
				done <- RunWorkerLoop(ctx, WorkerConfig{Store: s, Journal: j, Req: req, RunTurn: func(_ context.Context, tr Turn) error {
					n++
					started <- struct{}{}
					return c.turn(s, n, tr)
				}})
			}()
			<-started
			if c.wake.Body != "" {
				if !c.wake.Urgent {
					for {
						if m, _ := s.GetMember(ctx, "r", "w"); m.State != "working" || ctx.Err() != nil {
							break
						}
						time.Sleep(5 * time.Millisecond)
					}
				}
				c.wake.Room, c.wake.From, c.wake.To = "r", "coordinator", "w"
				send(t, s, c.wake)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var got []any
			for _, e := range readJournal(t, state) {
				got = append(got, e.Data["signals"])
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("outcomes %v, want %v", got, c.want)
			}
		})
	}
}

func TestRetryOfAWorkerWhoseTurnFailedIsACrash(t *testing.T) {
	for _, kind := range []string{"", "stop"} {
		t.Run("wake "+kind, func(t *testing.T) {
			ctx := context.Background()
			s := open(t, t.TempDir())
			done := make(chan error, 1)
			go func() {
				done <- RunWorkerLoop(ctx, WorkerConfig{Store: s, Req: SpawnRequest{Room: "r", Agent: "a", Role: "worker", Harness: "omp", Workspace: t.TempDir()},
					RunTurn: func(context.Context, Turn) error { return errors.New("no connection") }})
			}()
			for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if m, _ := s.GetMember(ctx, "r", "a"); m.State == "blocked" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the failed turn never blocked the worker")
				}
			}
			if kind != "" {
				send(t, s, SendOpts{Room: "r", From: "coordinator", To: "a", Kind: kind, Body: "bye"})
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			if got, err := s.RetryOf(ctx, "r", "a"); err != nil || !got.Crashed {
				t.Fatalf("got %+v, %v; want a crash", got, err)
			}
			if kind == "" {
				send(t, s, SendOpts{Room: "r", From: "coordinator", To: "a", Kind: "stop", Body: "bye"})
				<-done
			}
		})
	}
}
