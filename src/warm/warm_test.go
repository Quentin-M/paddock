package warm

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/handoff"
)

// Each test is a row of the failure matrix from the cache-warmer's plan, driven through the real
// hook entry points and a real detached timer (the test binary re-run as `warm timer`) against
// fake cmux, herdr, hc and tmux binaries that record every call. A row that expects nothing to
// happen first waits for the evidence that the machinery ran, so doing nothing cannot pass it.

func sendOf(r *rig, sub string) bool { return strings.Contains(r.calls(), sub) }

// pending is the text of the ping in flight.
func (r *rig) pending() string {
	return strings.TrimSpace(r.readFile(filepath.Join(r.sdir(), "pending")))
}

func (r *rig) hc() {
	r.unset("CMUX_SURFACE_ID")
	r.set("HC_TERMINAL_ID", "t7")
}

func TestRow01OneHourCacheArmsAtThreeThousandThreeHundredAndTheHookReturnsFast(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	start := time.Now()
	r.stop()
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Errorf("Stop hook took %v", took)
	}
	r.waitLog("armed ttl=3600 delay=3300 sleep=0.4 tokens=200510 pings=0/3")
}

func TestRow02FiveMinuteCacheArmsAtTwoHundredForty(t *testing.T) {
	r := newRig(t)
	r.transcript("5m", 200000)
	r.stop()
	r.waitLog("armed ttl=300 delay=240")
}

func TestRow03NoTerminalSkips(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.unset("CMUX_SURFACE_ID")
	r.stop()
	r.mustHave("skip: no supported terminal")
	r.window()
	if len(r.glob(filepath.Join(r.sdir(), "timer.*"))) != 0 || r.sends() != 0 || strings.Contains(r.log(), "armed") {
		t.Errorf("a timer armed without a terminal:\n%s", r.log())
	}
}

func TestRow04NoCacheInfoSkips(t *testing.T) {
	r := newRig(t)
	r.writeFile(r.tr, `{"type":"assistant","message":{"usage":{"input_tokens":90000}}}`+"\n")
	r.stop()
	r.waitLog("skip: no cache info")
	r.mustNotHave("armed")
}

func TestRow05SmallContextSkips(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 1000)
	r.stop()
	r.waitLog("skip: small context tokens=1510")
	r.mustNotHave("armed")
}

func TestRow06ReArmReplacesTheFirstTimer(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.stop()
	r.waitLog("armed") // the first timer is sleeping toward its own fire
	r.stop()
	r.waitLogN("armed", 2)
	r.waitLog("warm 1/3")
	r.window()
	r.mustSend(1)
	if n := strings.Count(r.log(), "warm 1/3"); n != 1 {
		t.Errorf("%d warm 1/3 lines, want 1", n)
	}
}

func TestRow07FireSendsTheKeepAliveAndEnter(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.stop()
	r.waitLog("warm 1/3")
	if !sendOf(r, "send --surface SURF-1 "+KeepAlive+"\n") || !sendOf(r, "send-key --surface SURF-1 enter\n") {
		t.Errorf("calls:\n%s", r.calls())
	}
	if r.pending() != KeepAlive {
		t.Errorf("pending = %q, want the ping", r.pending())
	}
}

// cycle plays Claude Code through a whole warming run, one fire at a time: the ping's own prompt,
// its reply, and the Stop that ends its turn.
func cycle(r *rig, whats ...string) (texts []string) {
	r.transcript("1h", 200000)
	r.stop()
	for _, what := range whats {
		r.waitLog(what)
		text := r.pending()
		texts = append(texts, text)
		r.prompt(text)
		r.transcript("1h", 200000)
		r.stop()
	}
	return texts
}

func TestRows08And09And11TheCycleKeepsAliveHandsOffCompactsAndStops(t *testing.T) {
	r := newRig(t)
	texts := cycle(r, "warm 1/3", "warm 2/3", "handoff", "compact")
	r.waitLog("skip: done")
	r.window()
	r.mustSend(4)
	if got := r.pings(); got != "4" {
		t.Errorf("pings = %q, want 4: our own prompts count once each and never reset", got)
	}
	if n := strings.Count(r.log(), "armed"); n != 4 {
		t.Errorf("%d arms, want 4 (the Stop after the compaction does not re-arm)", n)
	}
	hand := texts[2]
	for _, want := range []string{Tag + " Idle handoff before compaction.", handoff.Path(r.state, sid), "Then reply with only: ok"} {
		if !strings.Contains(hand, want) {
			t.Errorf("handoff ping lacks %q:\n%s", want, hand)
		}
	}
	if strings.Contains(hand, "\n") {
		t.Errorf("a typed ping holds a newline, which would press Enter or break the read-back:\n%s", hand)
	}
	if texts[0] != KeepAlive || texts[1] != KeepAlive || texts[3] != "/compact" {
		t.Errorf("texts = %q", texts)
	}
}

// hc pastes, so the handoff ping keeps handoff.Request as it is, and the next fire compacts.
func TestHandoffPingCarriesTheRequestThenTheNextFireCompacts(t *testing.T) {
	r := newRig(t)
	r.hc()
	texts := cycle(r, "warm 1/3", "warm 2/3", "handoff", "compact")
	sent := r.hcTexts()
	if len(sent) != 4 || sent[3] != "/compact" {
		t.Fatalf("hc sent %q", sent)
	}
	want := Tag + " Idle handoff before compaction.\n" + handoff.Request(r.state, sid) + "\nThen reply with only: ok"
	if sent[2] != want || texts[2] != want {
		t.Errorf("ping 3 = %q, want %q", sent[2], want)
	}
	if !strings.Contains(sent[2], handoff.Path(r.state, sid)) {
		t.Errorf("ping 3 does not name %s", handoff.Path(r.state, sid))
	}
	r.waitLog("skip: done")
}

func TestRow10UserPromptCancelsTheTimer(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.stop()
	r.waitLog("armed")
	r.prompt("real question")
	r.window()
	r.mustSend(0)
	if r.pings() != "0" || len(r.glob(filepath.Join(r.sdir(), "timer.*"))) != 0 {
		t.Errorf("pings %q, timers %v", r.pings(), r.glob(filepath.Join(r.sdir(), "timer.*")))
	}
}

func TestRow12ActivityAfterArmSkips(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.stop()
	r.waitLog("armed")
	time.Sleep(10 * time.Millisecond)
	r.appendTranscript(fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"usage":{}}}`, stamp()))
	r.waitLog("skip: session active")
	r.mustSend(0)
}

func TestRow19IdleRecapAndMetadataDoNotCountAsActivity(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.stop()
	r.waitLog("armed")
	time.Sleep(10 * time.Millisecond)
	r.appendTranscript(fmt.Sprintf(`{"type":"system","subtype":"away_summary","timestamp":%q}`, stamp()),
		`{"type":"ai-title","aiTitle":"x"}`)
	r.waitLog("warm 1/3")
}

func TestRow13DraftInInputSkips(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.writeFile(r.env["FAKE_BOX"], "half a thought")
	r.stop()
	r.waitLog("skip: draft in input")
	r.mustSend(0)
	r.mustHave("armed")
}

func TestRow14UnreadableScreenSkips(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.set("FAKE_SCREEN_FAIL", "1")
	r.stop()
	r.waitLog("skip: cannot read screen")
	r.mustSend(0)
}

func TestRow15SessionEndCancelsAndDropsTheState(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.stop()
	r.waitLog("armed")
	r.end()
	r.window()
	r.mustSend(0)
	if _, err := os.Stat(r.sdir()); !os.IsNotExist(err) {
		t.Errorf("session dir still there: %v", err)
	}
}

func TestRow16BadInputExitsZeroAndLogs(t *testing.T) {
	for name, stdin := range map[string]string{"not json": "not json", "no session": `{"prompt":"x"}`, "empty": ""} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			for _, sub := range []string{"stop", "prompt", "end"} {
				if code := r.runner([]byte(stdin)).Run([]string{sub}); code != 0 {
					t.Errorf("%s exited %d", sub, code)
				}
			}
			if n := strings.Count(r.log(), "error: bad input event="); n != 3 {
				t.Errorf("%d bad-input lines, want 3:\n%s", n, r.log())
			}
		})
	}
}

func TestRow17UsageLineWrittenAfterStopStillArms(t *testing.T) {
	r := newRig(t)
	r.set("PADDOCK_WARM_FLUSH", "0.6")
	r.transcript("1h", 1000)
	r.stop()
	r.transcript("1h", 200000)
	r.waitLog("warm 1/3")
}

func TestRow18FirstPromptBeforeTheTranscriptExists(t *testing.T) {
	r := newRig(t)
	r.prompt("first prompt")
	if strings.Contains(r.log(), "error") || r.pings() != "0" {
		t.Errorf("log %q, pings %q", r.log(), r.pings())
	}
}

// pingTurn sends our ping and plays its prompt, leaving the turn's Stop to the caller.
func pingTurn(r *rig) {
	r.transcript("1h", 200000)
	r.stop()
	r.waitLog("warm 1/3")
	r.prompt(r.pending())
}

func note(id, surface, created string) string {
	return fmt.Sprintf(`{"id":%q,"surface_id":%q,"created_at":%q,"body":"ok"}`, id, surface, created)
}

func TestRow20OwnPingsNotificationIsDismissed(t *testing.T) {
	r := newRig(t)
	pingTurn(r)
	r.writeFile(r.env["FAKE_NOTES"], "["+note("N-PING", "SURF-1", time.Now().UTC().Format(time.RFC3339))+"]")
	r.stop()
	r.waitLog("quiet: dismissed 1")
	if !sendOf(r, "dismiss-notification --id N-PING\n") {
		t.Errorf("calls:\n%s", r.calls())
	}
}

func TestRow21OnlyNotificationsSinceTheSendAreDismissed(t *testing.T) {
	r := newRig(t)
	pingTurn(r)
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z") // a fraction sorts before the same second without one
	r.writeFile(r.env["FAKE_NOTES"], "["+strings.Join([]string{note("N-OLD", "SURF-1", "2020-01-01T00:00:00Z"),
		note("N-OTHER", "SURF-2", now), note("N-PING", "SURF-1", now)}, ",")+"]")
	r.stop()
	r.waitLog("quiet: dismissed 1")
	if !sendOf(r, "dismiss-notification --id N-PING\n") || sendOf(r, "N-OLD") || sendOf(r, "N-OTHER") {
		t.Errorf("calls:\n%s", r.calls())
	}
}

func TestRow22AUserTurnIsNotQuieted(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.prompt("real question")
	r.writeFile(r.env["FAKE_NOTES"], "["+note("N-REAL", "SURF-1", time.Now().UTC().Format(time.RFC3339))+"]")
	r.stop()
	r.waitLog("armed")
	time.Sleep(400 * time.Millisecond)
	if sendOf(r, "notification") {
		t.Errorf("calls:\n%s", r.calls())
	}
}

func TestRow23NoNotificationEverShowsUp(t *testing.T) {
	r := newRig(t)
	pingTurn(r)
	r.stop()
	r.waitLog("quiet: none")
}

func TestRow24TypingBetweenTheTwoReadsSkips(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.set("FAKE_TYPE_ON_READ", "2")
	r.stop()
	r.waitLog("skip: draft in input")
	r.mustSend(0)
}

// mixed: the user's keystroke lands with the ping, and Enter would submit both.
func TestRows25And35And37And39AMixedInputBoxIsNeverSubmitted(t *testing.T) {
	for name, env := range map[string][]string{
		"row 25 typed character": {"FAKE_USER_TYPES", "h"},
		"row 35 typed marker":    {"FAKE_USER_TYPES", "❯"},
		"row 37 typed space":     {"FAKE_USER_SPACE", "4"},
		"row 39 doubled space":   {"FAKE_USER_SPACE", "14"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.transcript("1h", 200000)
			r.set(env...)
			r.stop()
			r.waitLog("abort: input changed, ping left unsent")
			r.mustSend(1)
			r.mustEnter(0)
			if _, err := os.Stat(filepath.Join(r.sdir(), "pending")); !os.IsNotExist(err) {
				t.Errorf("pending kept after an abort: %v", err)
			}
			if r.pings() != "" && r.pings() != "0" {
				t.Errorf("pings = %q, an unsent ping must not count", r.pings())
			}
		})
	}
}

func TestRow26DeadClaudeCodeSkips(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.stop()
	r.waitLog("armed")
	r.killClaude()
	r.waitLog("skip: claude exited")
	r.mustSend(0)
}

func TestRow32UnknownClaudeCodeStartTimeSkips(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.killClaude()
	r.stop()
	r.waitLog("skip: claude exited")
	r.mustSend(0)
	r.mustHave("armed")
}

func TestRow33PromptDuringTheSettleWaitCancels(t *testing.T) {
	r := newRig(t)
	r.set("PADDOCK_WARM_SETTLE", "1.5", "PADDOCK_WARM_DELAY", "0.5")
	r.transcript("1h", 200000)
	r.stop()
	r.waitLog("armed")
	time.Sleep(900 * time.Millisecond) // the first box read is done, the settle wait is running
	if got := strings.TrimSpace(r.readFile(r.env["FAKE_READS"])); got != "1" {
		t.Fatalf("%q reads at the prompt, want the timer inside its settle wait", got)
	}
	r.prompt("real question")
	time.Sleep(1800 * time.Millisecond) // past the settle wait
	r.mustSend(0)
}

func TestRow34ClaudeExitDuringTheSettleWaitSkips(t *testing.T) {
	r := newRig(t)
	r.set("PADDOCK_WARM_SETTLE", "1.5", "PADDOCK_WARM_DELAY", "0.5")
	r.transcript("1h", 200000)
	r.stop()
	r.waitLog("armed")
	time.Sleep(900 * time.Millisecond)
	if got := strings.TrimSpace(r.readFile(r.env["FAKE_READS"])); got != "1" {
		t.Fatalf("%q reads, want the timer inside its settle wait", got)
	}
	r.killClaude()
	r.waitLog("skip: claude exited")
	r.mustSend(0)
}

func TestRow36TmuxCopyModeSkips(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.unset("CMUX_SURFACE_ID")
	r.set("TERM_PROGRAM", "tmux", "TMUX_PANE", "%3", "FAKE_TMUX_MODE", "1")
	r.stop()
	r.waitLog("skip: cannot read screen")
	r.mustSend(0)
}

func TestRows38And40AWrappedPingStillSends(t *testing.T) {
	for name, wrap := range map[string]string{"row 38 at spaces": "word", "row 40 mid-word": "hard"} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.transcript("1h", 200000)
			r.set("FAKE_WRAP", wrap)
			r.stop()
			r.waitLog("warm 1/3")
			r.mustSend(1)
			r.mustEnter(1)
		})
	}
}

func TestRows27To30TheInnermostTerminalGetsTheKeys(t *testing.T) {
	cases := []struct {
		name        string
		env         []string
		unset, want string
		not         []string // substrings no call may hold: the outer terminals stay untouched
	}{
		{"row 27 herdr", []string{"TERM_PROGRAM", "herdr", "HERDR_PANE_ID", "w0:p1"}, "CMUX_SURFACE_ID",
			"herdr pane send-text w0:p1 " + KeepAlive, nil},
		{"row 28 tmux", []string{"TERM_PROGRAM", "tmux", "TMUX_PANE", "%3"}, "CMUX_SURFACE_ID",
			"tmux send-keys -t %3 -l " + KeepAlive, nil},
		{"row 29 tmux in herdr in cmux", []string{"TERM_PROGRAM", "tmux", "TMUX_PANE", "%3", "HERDR_PANE_ID", "w0:p1"}, "",
			"tmux send-keys -t %3 -l " + KeepAlive, []string{"herdr pane", "--surface"}},
		{"row 30 herdr in cmux", []string{"TERM_PROGRAM", "herdr", "HERDR_PANE_ID", "w0:p1"}, "",
			"herdr pane send-text w0:p1 " + KeepAlive, []string{"--surface"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			r.transcript("1h", 200000)
			if c.unset != "" {
				r.unset(c.unset)
			}
			r.set(c.env...)
			r.stop()
			r.waitLog("warm 1/3")
			r.mustSend(1)
			if !sendOf(r, c.want+"\n") {
				t.Errorf("calls:\n%s", r.calls())
			}
			for _, n := range c.not {
				if sendOf(r, n) {
					t.Errorf("calls reached %q:\n%s", n, r.calls())
				}
			}
		})
	}
}

func TestRow31LogRotatesPastOneMegabyte(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	if err := os.MkdirAll(filepath.Join(r.state, "warm"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.writeFile(filepath.Join(r.state, "warm", "warmer.log"), strings.Repeat("x", 1_100_000))
	r.unset("CMUX_SURFACE_ID")
	r.stop()
	if n := len(r.log()); n == 0 || n > 1000 {
		t.Errorf("new log is %d bytes", n)
	}
	if fi, err := os.Stat(filepath.Join(r.state, "warm", "warmer.log.1")); err != nil || fi.Size() < 1_000_000 {
		t.Errorf("warmer.log.1: %v %v", fi, err)
	}
}

func TestRow41HcPastesAndSubmitsInOneCall(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.hc()
	r.stop()
	r.waitLog("warm 1/3")
	r.mustSend(1)
	if !sendOf(r, "hc send t7 sent.1\n") || r.hcTexts()[0] != KeepAlive {
		t.Errorf("calls:\n%s\ntexts %q", r.calls(), r.hcTexts())
	}
}

func TestRow42HcInsideCmuxTypesIntoHc(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.set("HC_TERMINAL_ID", "t7")
	r.stop()
	r.waitLog("warm 1/3")
	if !sendOf(r, "hc send t7 ") || sendOf(r, "send --surface") || sendOf(r, "read-screen") || r.sends() != 1 {
		t.Errorf("calls:\n%s", r.calls())
	}
}

func TestRow43HcWithADraftIsLeftAlone(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.hc()
	r.writeFile(r.env["FAKE_BOX"], "draft")
	r.stop()
	r.waitLog("skip: draft in input")
	r.mustSend(0)
}

func TestRow44PromptDuringAHeldHcSendCancelsIt(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.hc()
	r.set("FAKE_HC_HOLD", "30")
	r.stop()
	r.waitFile("hc-started")
	r.waitFor("the held send's sleep", func() bool { return r.pidFile("hc-sleep") > 0 })
	held := r.pidFile("hc-sleep")
	r.prompt("my own prompt")
	r.waitFor("the held send's whole process group to die", func() bool { return !alive(held) })
	time.Sleep(300 * time.Millisecond)
	r.mustSend(0)
	r.mustNotHave("warm")
	r.mustNotHave("abort")
	if r.pings() != "0" || len(r.glob(filepath.Join(r.sdir(), "pending*"))) != 0 {
		t.Errorf("pings %q, pending files %v", r.pings(), r.glob(filepath.Join(r.sdir(), "pending*")))
	}
}

func TestRow45HcSendHeldPastTheLimitIsDropped(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.hc()
	r.set("FAKE_HC_HOLD", "30", "PADDOCK_WARM_HOLD", "0.5")
	r.stop()
	r.waitLog("abort: hc send held, ping left unsent")
	held := r.pidFile("hc-sleep")
	if held == 0 {
		t.Fatal("the send never started")
	}
	r.waitFor("the held send's process group to die", func() bool { return !alive(held) })
	r.waitFor("the timer to end", func() bool { return len(r.glob(filepath.Join(r.sdir(), "timer.*"))) == 0 })
	r.mustSend(0)
	r.mustNotHave("warm 1/3")
	if len(r.glob(filepath.Join(r.sdir(), "pending*"))) != 0 || len(r.glob(filepath.Join(r.sdir(), "timer.*"))) != 0 {
		t.Errorf("state left behind: %v", r.glob(filepath.Join(r.sdir(), "*")))
	}
}

// At the hold limit the send gets TERM and 300 ms; one that ignores it and exits 0 inside them was
// sent.
func TestHoldLimitKeepsASendThatExitsZeroInTheGrace(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.hc()
	r.set("FAKE_HC_HOLD", "0.45", "FAKE_HC_IGNORE_TERM", "1", "PADDOCK_WARM_HOLD", "0.3")
	r.stop()
	r.waitLog("warm 1/3")
	r.mustNotHave("abort")
	r.mustSend(1)
}

// The prompt hook of our own ping can run before hc send returns: the ping counts once, and the
// generation does not move, so the sender goes on.
func TestOwnPromptHookBeforeHcSendReturnsCountsThePingOnce(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.hc()
	r.set("FAKE_HC_RELEASE", "1")
	r.stop()
	r.waitFile("hc-started")
	r.waitFor("pending", func() bool { return r.pending() != "" })
	gen := r.readFile(filepath.Join(r.sdir(), "gen"))
	r.prompt(r.pending())
	if got := r.pings(); got != "1" {
		t.Fatalf("pings = %q right after the prompt hook, want 1: it commits pending_pings itself", got)
	}
	if got := r.readFile(filepath.Join(r.sdir(), "gen")); got != gen {
		t.Errorf("generation moved from %s to %s on our own prompt", gen, got)
	}
	r.writeFile(filepath.Join(r.dir, "hc-release"), "")
	r.waitLog("warm 1/3")
	if got := r.pings(); got != "1" {
		t.Errorf("pings = %q after the send returned, want 1 (counted once)", got)
	}
	if len(r.glob(filepath.Join(r.sdir(), "pending*"))) != 0 || !fileExists(filepath.Join(r.sdir(), "quiet")) {
		t.Errorf("state: %v", r.glob(filepath.Join(r.sdir(), "*")))
	}
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// A real prompt arrives while hc send is held, and the send still exits 0 (it ignores the TERM
// that cancels it): the worker finds the generation moved and touches nothing.
func TestRealPromptDuringHcSendLeavesTheWorkerWithNoStateToTouch(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.hc()
	r.set("FAKE_HC_RELEASE", "1", "FAKE_HC_IGNORE_TERM", "1")
	r.stop()
	r.waitFile("hc-started")
	r.waitFor("pending", func() bool { return r.pending() != "" })
	gen := r.readFile(filepath.Join(r.sdir(), "gen"))
	r.prompt("real question")
	r.writeFile(filepath.Join(r.dir, "hc-release"), "") // inside the 300 ms the cancelled send is given
	r.waitFor("the send to land", func() bool { return r.sends() == 1 })
	time.Sleep(800 * time.Millisecond)
	if after := r.readFile(filepath.Join(r.sdir(), "gen")); after == gen {
		t.Errorf("a real prompt left the generation at %s", gen)
	}
	r.mustNotHave("warm")
	if r.pings() != "0" || len(r.glob(filepath.Join(r.sdir(), "*"))) != 2 { // gen and pings only
		t.Errorf("pings %q, state %v", r.pings(), r.glob(filepath.Join(r.sdir(), "*")))
	}
}

// SessionEnd removes the session mid-send; the worker that wakes finds no directory and does not
// make one.
func TestSessionEndDuringHcSendIsNotUndone(t *testing.T) {
	r := newRig(t)
	r.transcript("1h", 200000)
	r.hc()
	r.set("FAKE_HC_RELEASE", "1", "FAKE_HC_IGNORE_TERM", "1")
	r.stop()
	r.waitFile("hc-started")
	r.end()
	r.writeFile(filepath.Join(r.dir, "hc-release"), "")
	r.waitFor("the send to land", func() bool { return r.sends() == 1 })
	time.Sleep(800 * time.Millisecond)
	if fileExists(r.sdir()) {
		t.Errorf("session dir recreated: %v", r.glob(filepath.Join(r.sdir(), "*")))
	}
	r.mustNotHave("warm")
}

func TestGenerationOnlyGrowsAcrossASessionEnd(t *testing.T) {
	s := newSession(t.TempDir(), "S")
	if err := s.mkdir(); err != nil {
		t.Fatal(err)
	}
	var a, b, c int64
	_ = s.locked(func() { s.bump(); a = s.gen(); s.bump(); b = s.gen() })
	_ = s.locked(func() { s.killTimers(); _ = os.RemoveAll(s.dir) })
	_ = s.mkdir()
	_ = s.locked(func() { s.bump(); c = s.gen() })
	if !(a > 0 && b > a && c > b) {
		t.Errorf("generations %d, %d, %d: a session resumed under the same id must not meet a number an old worker holds", a, b, c)
	}
}

func TestKillTimersRemovesEveryMarkerAndSignalsTheTimers(t *testing.T) {
	r := newRig(t)
	s := newSession(r.state, sid)
	if err := s.mkdir(); err != nil {
		t.Fatal(err)
	}
	victim := exec.Command("sleep", "60")
	if err := victim.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = victim.Process.Kill() })
	s.write(s.timerFile(victim.Process.Pid), "")
	s.write("timer.notapid", "")
	s.write("pings", "2")
	_ = s.locked(func() { s.killTimers() })
	if left := r.glob(filepath.Join(s.dir, "timer.*")); len(left) != 0 {
		t.Errorf("markers left: %v", left)
	}
	if s.readInt("pings") != 2 {
		t.Error("cancelling a timer reset the count")
	}
	done := make(chan error, 1)
	go func() { done <- victim.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the timer was not signalled")
	}
}
