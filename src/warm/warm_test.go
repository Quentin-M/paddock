package warm

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/handoff"
	"github.com/Quentin-M/paddock/sys"
)

// The detached timer re-runs the binary as `<bin> warm timer ...`: the test binary stands in.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "warm" {
		os.Exit(Runner{Env: sys.OSEnv(), Self: os.Args[0], Stdin: os.Stdin}.Run(os.Args[2:]))
	}
	os.Exit(m.Run())
}

// fakeHC draws Claude Code's input box from $FAKE_BOX for `hc read` and logs each `hc send` that
// completes; FAKE_HC_HOLD holds a send that long first, as hc does on a draft.
const fakeHC = `#!/usr/bin/env bash
case $1 in
  read) [ -n "${FAKE_READ_FAIL:-}" ] && exit 1
    printf '  ⎿  done\n\n────────\n❯ %s\n────────\n  status\n' "$(cat "$FAKE_BOX")" ;;
  send) [ -z "${FAKE_HC_HOLD:-}" ] || sleep "$FAKE_HC_HOLD"
    n=$(ls "$FAKE_DIR"/sent.* 2>/dev/null | wc -l | tr -d ' ')
    printf '%s' "$3" >"$FAKE_DIR/sent.$((n + 1))"
    if [ -n "${FAKE_HC_FAIL_AFTER:-}" ]; then until [ -e "$FAKE_DIR/go" ]; do sleep 0.02; done; exit 1; fi ;;
esac
`

type rig struct {
	t              *testing.T
	dir, state, tr string
	env            sys.Env
	claude         *exec.Cmd
}

const sid = "S1"

func newRig(t *testing.T) *rig {
	t.Helper()
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "hc"), []byte(fakeHC), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, dir: dir, state: filepath.Join(dir, "state"), tr: filepath.Join(dir, "t.jsonl")}
	r.claude = exec.Command("sleep", "600")
	if err := r.claude.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		r.hook("end", "")
		_ = r.claude.Process.Kill()
		_ = r.claude.Wait()
	})
	r.env = sys.Env{
		"PATH": filepath.Join(dir, "bin") + ":" + os.Getenv("PATH"), "HC_TERMINAL_ID": "t7",
		"CLAUDE_PID": strconv.Itoa(r.claude.Process.Pid), "FAKE_DIR": dir, "FAKE_BOX": filepath.Join(dir, "box"),
		"PADDOCK_WARM_FLUSH": "0.05", "PADDOCK_WARM_DELAY": "0.3", "PADDOCK_WARM_SETTLE": "0.05",
	}
	r.box("")
	r.transcript("1h", 200_000)
	return r
}

func (r *rig) box(s string) {
	if err := os.WriteFile(r.env["FAKE_BOX"], []byte(s), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// transcript is a session whose last turn wrote a cache entry of that lifetime and context size.
func (r *rig) transcript(ttl string, tokens int) {
	split := `"ephemeral_1h_input_tokens":10`
	switch ttl {
	case "5m":
		split = `"ephemeral_5m_input_tokens":10`
	case "none":
		split = ``
	}
	ts := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	line := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"usage":{"input_tokens":10,"cache_read_input_tokens":%d,"cache_creation_input_tokens":10,"cache_creation":{%s}}}}`+"\n", ts, tokens-20, split)
	if err := os.WriteFile(r.tr, []byte(line), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// activity appends a user record dated now: the session was used after the arm.
func (r *rig) activity() {
	f, err := os.OpenFile(r.tr, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	fmt.Fprintf(f, `{"type":"user","timestamp":%q}`+"\n", time.Now().UTC().Format(time.RFC3339Nano))
}

func (r *rig) hook(event, prompt string) {
	in := fmt.Sprintf(`{"session_id":%q,"transcript_path":%q,"prompt":%q}`, sid, r.tr, prompt)
	if code := (Runner{Env: r.env, State: r.state, Self: os.Args[0], Stdin: strings.NewReader(in)}).Run([]string{event}); code != 0 {
		r.t.Fatalf("warm %s exited %d", event, code)
	}
}

func (r *rig) sends() []string {
	var out []string
	for i := 1; ; i++ {
		b, err := os.ReadFile(filepath.Join(r.dir, "sent."+strconv.Itoa(i)))
		if err != nil {
			return out
		}
		out = append(out, string(b))
	}
}

func (r *rig) log() string {
	b, _ := os.ReadFile(filepath.Join(r.state, "warm", "warmer.log"))
	return string(b)
}

func (r *rig) timerRunning() bool {
	pid, _ := strconv.Atoi(session{r.state, sid}.read("timer"))
	return pid > 0 && strings.Contains(command(pid), " warm timer ")
}

// waitLog waits for the log to hold want; it fails on timeout.
func (r *rig) waitLog(want string) {
	r.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if strings.Contains(r.log(), want) {
			return
		}
	}
	r.t.Fatalf("log never had %q:\n%s", want, r.log())
}

// settle waits until the session's timer has exited, so the absence of a send means something.
func (r *rig) settle() {
	r.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if !r.timerRunning() {
			return
		}
	}
	r.t.Fatal("timer never exited")
}

// One cycle per Stop: pings 1..N-1 hold the cache, ping N asks for the handoff, the next one
// compacts, and a Stop after the compaction arms nothing.
func TestCycleWarmsThenHandsOffThenCompacts(t *testing.T) {
	r := newRig(t)
	r.env["PADDOCK_WARM_PINGS"] = "2"
	for i, want := range []string{"warm 1/2", "handoff", "compact"} {
		r.hook("stop", "")
		r.waitLog(want)
		r.settle()
		got := r.sends()
		if len(got) != i+1 {
			t.Fatalf("after %s: %d sends, want %d", want, len(got), i+1)
		}
		if got[i] != "/compact" { // /compact may run no prompt hook; the timer counts it
			r.hook("prompt", got[i]) // the ping arrives as a prompt: it keeps the count
		}
	}
	got := r.sends()
	if got[0] != KeepAlive || !strings.Contains(got[1], handoff.Path(r.state, sid)) || got[2] != "/compact" {
		t.Fatalf("sends = %q", got)
	}
	r.hook("stop", "")
	r.waitLog("skip: done")
	if r.timerRunning() {
		t.Fatal("a timer armed after the compaction")
	}
}

func TestArmDelayFollowsTheCacheTTL(t *testing.T) {
	for ttl, want := range map[string]string{"1h": "ttl=3600 delay=3300", "5m": "ttl=300 delay=240"} {
		t.Run(ttl, func(t *testing.T) {
			r := newRig(t)
			r.transcript(ttl, 200_000)
			r.hook("stop", "")
			r.waitLog(want)
		})
	}
}

// Each guard leaves the pane alone and says why.
func TestGuardsSendNothing(t *testing.T) {
	for _, c := range []struct {
		name, log string
		setup     func(*rig)
	}{
		{"not in hc", "skip: not in an hc terminal", func(r *rig) { delete(r.env, "HC_TERMINAL_ID") }},
		{"no cache info", "skip: no cache info", func(r *rig) { r.transcript("none", 200_000) }},
		{"small context", "skip: small context tokens=1000", func(r *rig) { r.transcript("1h", 1000) }},
		{"draft in the box", "skip: draft in input", func(r *rig) { r.box("half a thought") }},
		{"screen unreadable", "skip: cannot read screen", func(r *rig) { r.env["FAKE_READ_FAIL"] = "1" }},
		{"claude exited", "skip: claude exited", func(r *rig) { _ = r.claude.Process.Kill(); _ = r.claude.Wait() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			c.setup(r)
			r.hook("stop", "")
			r.waitLog(c.log)
			r.settle()
			if s := r.sends(); len(s) != 0 {
				t.Fatalf("sent %q", s)
			}
		})
	}
}

func TestSessionUsedAfterTheArmIsNotPinged(t *testing.T) {
	r := newRig(t)
	r.hook("stop", "")
	r.waitLog("armed")
	r.activity()
	r.waitLog("skip: session active")
	r.settle()
	if s := r.sends(); len(s) != 0 {
		t.Fatalf("sent %q", s)
	}
}

// A real prompt, a re-arm or SessionEnd kills the armed timer; only the last Stop's timer sends.
func TestCancelsKillTheTimer(t *testing.T) {
	t.Run("real prompt resets the count", func(t *testing.T) {
		r := newRig(t)
		_ = os.MkdirAll(session{r.state, sid}.dir(), 0o700)
		_ = session{r.state, sid}.write("pings", "2")
		r.hook("stop", "")
		r.waitLog("armed")
		r.hook("prompt", "fix the build")
		time.Sleep(500 * time.Millisecond)
		if s := r.sends(); len(s) != 0 || r.timerRunning() {
			t.Fatalf("sent %q after a real prompt", s)
		}
		if n := (session{r.state, sid}).pings(); n != 0 {
			t.Fatalf("pings = %d after a real prompt, want 0", n)
		}
	})
	t.Run("re-arm", func(t *testing.T) {
		r := newRig(t)
		r.hook("stop", "")
		r.waitLog("armed")
		first := (session{r.state, sid}).read("timer")
		r.hook("stop", "")
		pid, _ := strconv.Atoi(first)
		if second := (session{r.state, sid}).read("timer"); second == first || strings.Contains(command(pid), " warm timer ") {
			t.Fatalf("re-arm kept timer %s (now %s)", first, second)
		}
		r.waitLog("warm 1/3")
		r.settle()
		time.Sleep(300 * time.Millisecond)
		if s := r.sends(); len(s) != 1 || strings.Count(r.log(), "armed") != 2 {
			t.Fatalf("%d sends after a re-arm, want 1 from the second timer:\n%s", len(s), r.log())
		}
	})
	t.Run("re-arm during a held send does not count it", func(t *testing.T) {
		r := newRig(t)
		r.env["FAKE_HC_HOLD"] = "2"
		r.hook("stop", "")
		for deadline := time.Now().Add(3 * time.Second); (session{r.state, sid}).read("pending") == ""; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("send never started")
			}
		}
		r.hook("stop", "")
		for deadline := time.Now().Add(3 * time.Second); strings.Count(r.log(), "armed") < 2; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("second timer never armed:\n%s", r.log())
			}
		}
		if n := (session{r.state, sid}).pings(); n != 0 || !strings.Contains(r.log(), "pings=0/3\n") {
			t.Fatalf("pings = %d after the killed send, want 0:\n%s", n, r.log())
		}
	})
	t.Run("SessionEnd", func(t *testing.T) {
		r := newRig(t)
		r.hook("stop", "")
		r.waitLog("armed")
		r.hook("end", "")
		time.Sleep(500 * time.Millisecond)
		if s := r.sends(); len(s) != 0 {
			t.Fatalf("sent %q after SessionEnd", s)
		}
		if _, err := os.Stat(session{r.state, sid}.dir()); err == nil {
			t.Fatal("session dir still there after SessionEnd")
		}
	})
}

// A send hc holds on a draft dies with a real prompt, or at the hold limit; neither counts.
func TestHeldSend(t *testing.T) {
	t.Run("dropped at the hold limit", func(t *testing.T) {
		r := newRig(t)
		r.env["FAKE_HC_HOLD"], r.env["PADDOCK_WARM_HOLD"] = "3", "0.3"
		r.hook("stop", "")
		r.waitLog("abort: hc send held, ping left unsent")
		r.settle()
		s := session{r.state, sid}
		if n := s.pings(); n != 0 || s.read("pending") != "" {
			t.Fatalf("pings = %d, pending = %q after a dropped send; want 0 and none", n, s.read("pending"))
		}
	})
	t.Run("killed by a real prompt", func(t *testing.T) {
		r := newRig(t)
		r.env["FAKE_HC_HOLD"] = "2"
		r.hook("stop", "")
		for deadline := time.Now().Add(3 * time.Second); (session{r.state, sid}).read("pending") == ""; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("send never started")
			}
		}
		r.hook("prompt", "my own question")
		time.Sleep(2500 * time.Millisecond)
		if s := r.sends(); len(s) != 0 {
			t.Fatalf("the held ping landed after a real prompt: %q", s)
		}
		if n := (session{r.state, sid}).pings(); n != 0 {
			t.Fatalf("pings = %d, want 0", n)
		}
	})
}

// hc can report an error for a ping Claude Code already took: its prompt hook's count stands.
func TestFailedSendAfterDeliveryKeepsTheCount(t *testing.T) {
	r := newRig(t)
	r.env["FAKE_HC_FAIL_AFTER"] = "1"
	r.hook("stop", "")
	for deadline := time.Now().Add(3 * time.Second); len(r.sends()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("send never started")
		}
	}
	r.hook("prompt", r.sends()[0])
	if err := os.WriteFile(filepath.Join(r.dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.waitLog("abort: hc send")
	r.settle()
	if n := (session{r.state, sid}).pings(); n != 1 {
		t.Fatalf("pings = %d, want the delivered ping counted once", n)
	}
}

// A timer file left from before a reboot can name an unrelated process or another session's
// timer; both survive.
func TestStaleTimerPidIsNotKilled(t *testing.T) {
	r := newRig(t)
	for name, argv := range map[string][]string{
		"unrelated":             {"sleep", "600"},
		"other session's timer": {os.Args[0], "warm", "timer", r.state, "S2", r.tr, "t7", "1", "x"},
	} {
		other := exec.Command(argv[0], argv[1:]...)
		other.Env = append(r.env.Environ(), "PADDOCK_WARM_FLUSH=60")
		other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // a group leader, like a reused shell
		if err := other.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan struct{})
		go func() { _ = other.Wait(); close(exited) }()
		_ = os.MkdirAll(session{r.state, sid}.dir(), 0o700)
		_ = session{r.state, sid}.write("timer", strconv.Itoa(other.Process.Pid))
		time.Sleep(100 * time.Millisecond) // let the child exec, so ps shows its command
		r.hook("prompt", "hello")
		select {
		case <-exited:
			t.Fatalf("%s: killed a process this session's warmer never started", name)
		case <-time.After(300 * time.Millisecond):
		}
		_ = other.Process.Kill()
		<-exited
	}
}

func TestBadInputExitsZeroAndLogs(t *testing.T) {
	state := t.TempDir()
	for _, in := range []string{"not json", `{"session_id":"../x"}`} {
		if code := (Runner{Env: sys.Env{}, State: state, Stdin: strings.NewReader(in)}).Run([]string{"stop"}); code != 0 {
			t.Fatalf("exit %d on %q", code, in)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(state, "warm", "warmer.log")); strings.Count(string(b), "error: bad input") != 2 {
		t.Fatalf("log = %q", b)
	}
}

func TestLogRotates(t *testing.T) {
	state := t.TempDir()
	s := session{state, sid}
	_ = os.MkdirAll(filepath.Join(state, "warm"), 0o700)
	path := filepath.Join(state, "warm", "warmer.log")
	if err := os.WriteFile(path, make([]byte, logMax+1), 0o600); err != nil {
		t.Fatal(err)
	}
	s.log("after")
	if fi, err := os.Stat(path); err != nil || fi.Size() > 100 {
		t.Fatalf("log not rotated: %v %v", fi, err)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatal(err)
	}
}
