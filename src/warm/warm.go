// Package warm keeps an idle Claude Code session's prompt cache warm, then compacts it. Claude
// Code's hooks call it; its timer types into the session's own cmux, herdr, herdr-core (hc) or tmux
// pane.
//
//	Stop hook ──▶ cancel the old timer, spawn a timer ──▶ wait for the transcript to flush,
//	              read the cache TTL, sleep TTL-margin
//	UserPromptSubmit ──▶ our own ping? keep the count : real prompt, reset it and cancel the timer
//	timer fires ──▶ idle? input box empty twice? ──▶ ping 1..N-1  keep-alive
//	                                                 ping N       ask for the handoff files
//	                                                 then         /compact
//	SessionEnd ──▶ cancel the timer, drop the state
//
// Each ping ends a turn, so its Stop hook arms the next cycle. After the compaction the
// SessionStart(compact) hook restores the handoff.
//
// State is a directory per session (see session) behind one lock that is never held across a sleep
// or terminal I/O. A generation number moves when a timer is cancelled (a re-arm, a real prompt,
// SessionEnd), never for our own ping's prompt hook; after every unlocked terminal call a worker
// takes the lock again and, if the generation moved or the directory is gone, touches nothing.
package warm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Quentin-M/paddock/handoff"
	"github.com/Quentin-M/paddock/sys"
)

// Tag opens every prompt the warmer sends; recall skips such prompts.
const Tag = "[cache-warmer]"

// KeepAlive is the ping that holds the cache.
const KeepAlive = Tag + " Keep-alive ping to hold the prompt cache. Reply with only: ok"

// Config is the warmer's knobs; each reads PADDOCK_WARM_<NAME> (seconds for a time) so tests
// run in seconds.
type Config struct {
	Pings     int           // PINGS: pings before the compaction
	MinTokens int           // MIN_TOKENS: below this context a cold rewrite is cheap
	Delay     time.Duration // DELAY: replaces TTL-margin; HasDelay says it was set
	HasDelay  bool
	Flush     time.Duration // FLUSH: Stop fires before the turn's usage line is written
	Settle    time.Duration // SETTLE: the input box must read empty twice, this far apart
	Hold      time.Duration // HOLD: the longest an hc send may be held
	Poll      time.Duration // POLL: between read-backs of the typed ping
	Quiet     time.Duration // QUIET: between looks for cmux's notification of our ping
}

func configFrom(env sys.Env) Config {
	secs := func(name string, def time.Duration, ok func(float64) bool) (time.Duration, bool) {
		v, err := strconv.ParseFloat(strings.TrimSpace(env.Get("PADDOCK_WARM_"+name)), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || !ok(v) {
			return def, false
		}
		return time.Duration(v * float64(time.Second)), true
	}
	nonneg := func(v float64) bool { return v >= 0 }
	pos := func(v float64) bool { return v > 0 }
	num := func(name string, def int) int {
		if n, err := strconv.Atoi(strings.TrimSpace(env.Get("PADDOCK_WARM_" + name))); err == nil && n >= 0 {
			return n
		}
		return def
	}
	c := Config{Pings: num("PINGS", 3), MinTokens: num("MIN_TOKENS", 50_000)}
	c.Delay, c.HasDelay = secs("DELAY", 0, nonneg)
	c.Flush, _ = secs("FLUSH", 2*time.Second, nonneg)
	c.Settle, _ = secs("SETTLE", time.Second, nonneg)
	c.Hold, _ = secs("HOLD", 5*time.Second, pos)
	c.Poll, _ = secs("POLL", 200*time.Millisecond, pos)
	c.Quiet, _ = secs("QUIET", time.Second, pos)
	return c
}

// Runner is one `paddock warm` invocation.
type Runner struct {
	Env   sys.Env
	State string // paddock's state dir
	Self  string // this binary: the timer and the quiet pass re-run it
	Stdin io.Reader
}

// Run is `paddock warm stop|prompt|end` (hooks: they print nothing and exit 0, whatever happens)
// or the detached `timer` and `quiet` they spawn.
func (r Runner) Run(argv []string) int {
	if len(argv) == 0 {
		return usageExit()
	}
	switch argv[0] {
	case "stop":
		r.hook("Stop", r.onStop)
	case "prompt":
		r.hook("UserPromptSubmit", r.onPrompt)
	case "end":
		r.hook("SessionEnd", r.onEnd)
	case "timer":
		if len(argv) != 8 {
			return usageExit()
		}
		r.State = argv[1]
		r.runTimer(argv[2:])
	case "quiet":
		if len(argv) != 5 {
			return usageExit()
		}
		r.State = argv[1]
		r.runQuiet(argv[2], argv[3], argv[4])
	default:
		return usageExit()
	}
	return 0
}

func usageExit() int {
	fmt.Fprintln(os.Stderr, `usage: paddock warm stop|prompt|end   (Claude Code hook payload on stdin)
  stop     after a turn: arm the timer that keeps the prompt cache warm, then compacts
  prompt   before a prompt: a real one resets the count and cancels the timer
  end      session over: cancel the timer, drop the state`)
	return 2
}

// payload is the part of a Claude Code hook payload the warmer reads.
type payload struct {
	SessionID  string `json:"session_id"`
	Transcript string `json:"transcript_path"`
	Prompt     string `json:"prompt"`
}

// hook decodes the payload and runs fn; bad input is logged and the hook still exits 0.
func (r Runner) hook(event string, fn func(session, payload)) {
	var p payload
	err := json.NewDecoder(io.LimitReader(r.Stdin, 16<<20)).Decode(&p)
	sid := strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			return c
		}
		return -1
	}, p.SessionID)
	if err != nil || sid == "" {
		logLine(r.State, "", "error: bad input event="+event)
		return
	}
	fn(newSession(r.State, sid), p)
}

func (r Runner) log(s session, msg string) { logLine(r.State, s.sid, msg) }

// processStarted tells a live Claude Code apart from a new process that reused its pid; "" when
// there is no such process.
func processStarted(pid int) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// spawn starts a detached copy of this binary: its own session, no stdio, never waited for.
func (r Runner) spawn(args ...string) (int, error) {
	cmd := exec.Command(r.Self, append([]string{"warm"}, args...)...)
	cmd.Env = r.Env.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	return pid, cmd.Process.Release()
}

func (r Runner) onStop(s session, p payload) {
	t, ok := detect(r.Env)
	if !ok {
		r.log(s, "skip: no supported terminal")
		return
	}
	pid, _ := strconv.Atoi(r.Env.Get("CLAUDE_PID"))
	if pid <= 0 {
		r.log(s, "skip: no CLAUDE_PID")
		return
	}
	start := processStarted(pid)
	cfg := configFrom(r.Env)
	if err := s.mkdir(); err != nil {
		r.log(s, "error: "+err.Error())
		return
	}
	err := s.locked(func() {
		// cmux's own Stop hook posts a notification for every turn, our pings included: after a
		// ping's turn, dismiss it.
		if since := s.read("quiet"); since != "" {
			s.rm("quiet")
			if t.mux == muxCmux {
				r.spawnQuiet(s, t.pane, since)
			}
		}
		s.killTimers()
		if s.readInt("pings") > cfg.Pings {
			r.log(s, "skip: done")
			return
		}
		tpid, err := r.spawn("timer", r.State, s.sid, p.Transcript, t.mux, t.pane, strconv.Itoa(pid), start)
		if err != nil {
			r.log(s, "error: "+err.Error())
			return
		}
		// The marker is what makes the timer current; it exists before the lock is let go.
		s.write(s.timerFile(tpid), "")
	})
	if err != nil {
		r.log(s, "error: "+err.Error())
	}
}

func (r Runner) spawnQuiet(s session, surface, since string) {
	if _, err := r.spawn("quiet", r.State, s.sid, surface, since); err != nil {
		r.log(s, "error: "+err.Error())
	}
}

// same is whether two prompts are one text, whatever line endings the terminal gave a paste.
func same(a, b string) bool {
	norm := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }
	return norm(a) == norm(b)
}

func (r Runner) onPrompt(s session, p payload) {
	if s.mkdir() != nil {
		return
	}
	_ = s.locked(func() {
		pending := s.read("pending")
		s.rm("pending", "quiet")
		if pending != "" && same(p.Prompt, pending) {
			// Our own ping: it counts once, from here or from the sender, whichever comes first,
			// and the generation stays, so the sender goes on.
			if n := s.read("pending_pings"); n != "" {
				s.write("pings", n)
			}
			s.rm("pending_pings")
			if s.has("sent_at") {
				_ = os.Rename(s.file("sent_at"), s.file("quiet"))
			}
			return
		}
		s.killTimers()
		s.rm("pending_pings", "sent_at")
		s.write("pings", "0")
	})
}

func (r Runner) onEnd(s session, _ payload) {
	_ = s.locked(func() {
		s.killTimers()
		_ = os.RemoveAll(s.dir)
	})
}

// handoffPing is ping N: it asks for the handoff files while the session still holds its context,
// ahead of the compaction that follows.
func handoffPing(state, sid string) string {
	return Tag + " Idle handoff before compaction.\n" + handoff.Request(state, sid) + "\nThen reply with only: ok"
}

// flatten is a ping as one line. Typed into a pane, a newline would press Enter or insert a break
// the read-back cannot match; hc pastes, so it keeps the text as is.
func flatten(text string) string { return strings.Join(strings.Fields(text), " ") }
