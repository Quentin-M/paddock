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

func TestWorkerLoopKeepsWorkingOnDoneAndRetiresOnFinish(t *testing.T) {
	ctx := context.Background()
	s := open(t, t.TempDir())
	prompts := make(chan string, 8)
	req := SpawnRequest{Room: "r", Agent: "verifier", Role: "verifier", Harness: "omp", Workspace: t.TempDir()}
	exited := make(chan error, 1)
	go func() {
		exited <- RunWorkerLoop(ctx, WorkerConfig{Store: s, Req: req, RunTurn: func(_ context.Context, tr Turn) error {
			prompts <- tr.Prompt
			return nil
		}})
	}()
	<-prompts
	for _, o := range []SendOpts{
		{Room: "r", From: "w", To: "verifier,coordinator", Kind: "done", Body: "directed done"},
		{Room: "r", From: "w", Kind: "done", Body: "broadcast done"},
	} {
		send(t, s, o)
		select {
		case p := <-prompts:
			if !strings.Contains(p, o.Body) {
				t.Fatalf("wake prompt %q, want %q", p, o.Body)
			}
		case err := <-exited:
			t.Fatalf("worker exited on %q: %v", o.Body, err)
		case <-time.After(3 * time.Second):
			t.Fatalf("worker never woke on %q", o.Body)
		}
	}
	if m, _ := s.GetMember(ctx, "r", "verifier"); m.State == "retired" {
		t.Fatal("a done post retired the verifier")
	}
	if _, err := s.FinishRoom(ctx, "r", "coordinator", "end"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not retire on room shutdown")
	}
	if m, _ := s.GetMember(ctx, "r", "verifier"); m.State != "retired" {
		t.Fatalf("state %q after room shutdown, want retired", m.State)
	}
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

func TestSpawnPolicyDeniesWhatTheSandboxCannotReach(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "ws")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{allowed, outside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	brief := filepath.Join(allowed, "brief.md")
	secret := filepath.Join(outside, "secret.md")
	os.WriteFile(brief, []byte("do it"), 0o600)
	os.WriteFile(secret, []byte("key"), 0o600)
	escape := filepath.Join(allowed, "escape")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	canon, _ := filepath.EvalSymlinks(allowed)
	policy := SpawnPolicy{
		AllowedHarnesses: []string{"claude", "omp"},
		AllowWorkspace:   func(p string) bool { return under(p, canon) },
		AllowBrief:       func(p string) bool { return under(p, canon) },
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
		"workspace outside":      func(r *SpawnRequest) { r.Workspace = outside },
		"workspace via symlink":  func(r *SpawnRequest) { r.Workspace = escape },
		"brief outside":          func(r *SpawnRequest) { r.Brief = secret },
		"brief via symlink":      func(r *SpawnRequest) { r.Brief = filepath.Join(escape, "secret.md") },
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

func TestRelayStartsOnlyItsOwnValidatedRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	state := t.TempDir()
	inside, host := open(t, state), open(t, state)
	ws := t.TempDir()
	canon, _ := filepath.EvalSymlinks(ws)
	policy := SpawnPolicy{AllowWorkspace: func(p string) bool { return under(p, canon) }}
	var mu sync.Mutex
	var started []string
	go host.RunRelay(ctx, 4242, policy, func(r SpawnRequest) (SpawnResult, error) {
		mu.Lock()
		started = append(started, r.Agent)
		mu.Unlock()
		return SpawnResult{Agent: r.Agent, Harness: "omp", Model: "agentgateway/gemini-4-neon", PID: 99, Log: "/l"}, nil
	})
	good, _ := inside.EnqueueSpawn(ctx, SpawnRequest{Room: "r", Agent: "a", Workspace: ws, LauncherPID: 4242})
	bad, _ := inside.EnqueueSpawn(ctx, SpawnRequest{Room: "r", Agent: "b", Workspace: os.TempDir(), LauncherPID: 4242})
	other, _ := inside.EnqueueSpawn(ctx, SpawnRequest{Room: "r", Agent: "c", Workspace: ws, LauncherPID: 1})

	r, err := inside.WaitSpawn(ctx, good, 3*time.Second)
	if err != nil || r.Status != "running" || r.WorkerPID != 99 || r.Model != "agentgateway/gemini-4-neon" || r.Harness != "omp" {
		t.Fatalf("good: %+v %v", r, err)
	}
	if _, err := inside.WaitSpawn(ctx, bad, 3*time.Second); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("bad: %v, want a denial", err)
	}
	if _, err := inside.WaitSpawn(ctx, other, 300*time.Millisecond); err == nil {
		t.Fatal("another launcher's request was started")
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(started, []string{"a"}) {
		t.Fatalf("started %v, want [a]", started)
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

// Only a verifier's host worker loop grades picks, from verdicts proven with its turn's token.
// The sender is self-asserted and the store is writable from every sandbox: a verdict another
// session posts as the verifier during that turn, a real proof copied onto other content, a
// replayed row and a coordinator's verify all grade nothing. The journal sits outside the store.
func TestOnlyTheVerifiersOwnTurnGradesPicks(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	if rel, err := filepath.Rel(Dir(state), JournalPath(state)); err != nil || !strings.HasPrefix(rel, "..") {
		t.Fatalf("journal %s sits under the sandbox-writable %s", JournalPath(state), Dir(state))
	}
	s := open(t, state)
	j, err := OpenJournal(state)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	for _, m := range []JoinOpts{
		{Room: "r", Agent: "coordinator", Role: "coordinator"},
		{Room: "r", Agent: "w", Role: "worker", Decision: "dw"},
	} {
		if _, err := s.Join(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Verify(ctx, "r", "w"); err != nil {
		t.Fatal(err)
	}

	ws := t.TempDir()
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go RunWorkerLoop(cctx, WorkerConfig{Store: s, Journal: j, Req: SpawnRequest{Room: "r", Agent: "v", Role: "verifier", Harness: "omp", Workspace: ws, Decision: "dv"},
		RunTurn: func(_ context.Context, turn Turn) error {
			token := turn.Token
			real := send(t, s, SendOpts{Room: "r", From: "v", To: "w", CC: "coordinator", Kind: "verdict", SHA: "abc", Status: "CHANGES_NEEDED", Body: "fix x", TurnToken: token})
			send(t, s, SendOpts{Room: "r", From: "v", To: "coordinator", Kind: "verdict", Status: "MAYBE", Body: "ignored", TurnToken: token})
			// The worker under review, in its own sandbox, during v's turn:
			send(t, s, SendOpts{Room: "r", From: "v", To: "w", Kind: "verdict", Status: "PASS", Body: "lgtm"})
			send(t, s, SendOpts{Room: "r", From: "v", To: "w", Kind: "verdict", Status: "PASS", Body: "lgtm", TurnToken: "guessed"})
			for _, q := range []string{
				`INSERT INTO messages(room, sender, to_list, cc_list, kind, sha, status, body, proof, created_at) SELECT room, sender, to_list, cc_list, kind, sha, 'PASS', body, proof, created_at FROM messages WHERE id = ?`,
				`INSERT INTO messages(room, sender, to_list, cc_list, kind, sha, status, body, proof, created_at) SELECT room, sender, to_list, cc_list, kind, sha, status, body, proof, created_at FROM messages WHERE id = ?`,
			} {
				if _, err := s.db.ExecContext(ctx, q, real.ID); err != nil {
					t.Error(err)
				}
			}
			return nil
		}})
	deadline := time.Now().Add(3 * time.Second)
	for {
		if m, err := s.GetMember(ctx, "r", "v"); err == nil && m.State == "idle" && m.SessionID != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the verifier's turn never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var got []map[string]any
	for _, e := range readJournal(t, state) {
		got = append(got, map[string]any{"type": e.CustomType, "decision": e.Data["decision"], "signals": e.Data["signals"]})
	}
	want := []map[string]any{
		{"type": OutcomeType, "decision": "dw", "signals": map[string]any{"reviewer": "CHANGES_NEEDED", "sha": "abc"}},
		{"type": OutcomeType, "decision": "dv", "signals": map[string]any{"reviewer": "CHANGES_NEEDED", "reviewed": "dw"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("outcomes\n got %v\nwant %v", got, want)
	}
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
		prompt, sid, token string
		resume             bool
	}
	turns := make(chan turn, 8)
	fail := errors.New("boom")
	n := 0
	req := SpawnRequest{Room: "r", Agent: "w", Role: "worker", Harness: "claude", Workspace: ws, Brief: brief, Decision: "d1"}
	done := make(chan error, 1)
	go func() {
		done <- RunWorkerLoop(ctx, WorkerConfig{Store: s, Journal: j, Req: req, LogPath: "/log", RunTurn: func(_ context.Context, tr Turn) error {
			turns <- turn{tr.Prompt, tr.SessionID, tr.Token, tr.Resume}
			n++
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
	if !strings.Contains(second.prompt, "add an index") || !second.resume || second.sid != first.sid || first.token == "" || second.token == first.token {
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
	got := workerEnv([]string{"PATH=/bin", "SBX_SESSION=x", "SBX_SANDBOXED=1", RelayEnv + "=7", "HC_TERMINAL_ID=t", "SWARM_AGENT=coordinator", "HOME=/h"}, "r", "w")
	want := []string{"PATH=/bin", "HOME=/h", "SWARM_ROOM=r", "SWARM_AGENT=w", RequireSandboxEnv + "=1"}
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

func TestPreemptedTurnStillGradesVerdicts(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	s := open(t, state)
	j, err := OpenJournal(state)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()

	if _, err := s.Join(ctx, JoinOpts{Room: "r", Agent: "w", Role: "worker", Decision: "dw"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Join(ctx, JoinOpts{Room: "r", Agent: "v", Role: "verifier", Decision: "dv"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(ctx, "r", "w"); err != nil {
		t.Fatal(err)
	}

	posted := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- RunWorkerLoop(ctx, WorkerConfig{
			Store:   s,
			Journal: j,
			Req:     SpawnRequest{Room: "r", Agent: "v", Role: "verifier", Harness: "omp", Workspace: t.TempDir(), Decision: "dv"},
			RunTurn: func(_ context.Context, turn Turn) error {
				send(t, s, SendOpts{Room: "r", From: "v", To: "coordinator", CC: "w", Kind: "verdict", SHA: "deadbeef", Status: "PASS", Body: "ok", TurnToken: turn.Token})
				close(posted)
				st := <-turn.Steer
				st.Ack <- nil
				return errors.New("aborted")
			},
		})
	}()

	<-posted
	send(t, s, SendOpts{Room: "r", From: "coordinator", To: "v", Kind: "stop", Urgent: true, Body: "done"})
	if err := <-done; err != nil {
		t.Fatalf("worker loop: %v", err)
	}

	var got []map[string]any
	for _, e := range readJournal(t, state) {
		got = append(got, map[string]any{"type": e.CustomType, "decision": e.Data["decision"], "signals": e.Data["signals"]})
	}
	want := []map[string]any{
		{"type": OutcomeType, "decision": "dw", "signals": map[string]any{"reviewer": "PASS", "sha": "deadbeef"}},
		{"type": OutcomeType, "decision": "dv", "signals": map[string]any{"reviewer": "PASS", "reviewed": "dw"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("outcomes\n got %v\nwant %v", got, want)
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
