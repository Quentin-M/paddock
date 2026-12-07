// Package warm keeps an idle Claude Code session's prompt cache warm, then compacts it. Claude
// Code's hooks call it; its timer sends into the session's own herdr-core (hc) terminal.
//
//	Stop hook ──▶ kill the old timer, spawn a timer ──▶ wait for the transcript to flush,
//	              read the cache TTL, sleep TTL - min(300, TTL/5)
//	UserPromptSubmit ──▶ our own ping? keep the count : real prompt, kill the timer, count 0
//	timer fires ──▶ idle? box empty twice? ──▶ ping 1..N-1  keep-alive
//	                                           ping N       ask for the handoff files
//	                                           then         /compact
//	SessionEnd ──▶ kill the timer, drop the state
//
// Each ping ends a turn, so its Stop hook arms the next cycle; after the compaction the
// SessionStart(compact) hook restores the handoff. A session's state is three files: timer (its
// pid), pings, and pending (ping number and text in flight). Claude Code runs a session's hooks
// one at a time. A ping counts once it is delivered: its prompt hook or the timer's finished send
// commits it, so a send killed by a re-arm, a prompt or SessionEnd never counts.
package warm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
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

const logMax = 1 << 20

// config is the warmer's knobs; each reads PADDOCK_WARM_<NAME> (seconds for a time), so tests run
// in seconds.
type config struct {
	pings, minTokens int
	delay            time.Duration // DELAY replaces TTL - margin when set
	hasDelay         bool
	flush            time.Duration // Stop fires before the turn's usage line is written
	settle           time.Duration // the box must read empty twice, this far apart
	hold             time.Duration // the longest an hc send may wait on a draft
}

func configFrom(env sys.Env) config {
	secs := func(name string, def time.Duration) (time.Duration, bool) {
		v, err := strconv.ParseFloat(strings.TrimSpace(env.Get("PADDOCK_WARM_"+name)), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return def, false
		}
		return time.Duration(v * float64(time.Second)), true
	}
	num := func(name string, def int) int {
		if n, err := strconv.Atoi(strings.TrimSpace(env.Get("PADDOCK_WARM_" + name))); err == nil && n >= 0 {
			return n
		}
		return def
	}
	c := config{pings: num("PINGS", 3), minTokens: num("MIN_TOKENS", 50_000)}
	c.delay, c.hasDelay = secs("DELAY", 0)
	c.flush, _ = secs("FLUSH", 2*time.Second)
	c.settle, _ = secs("SETTLE", time.Second)
	if c.hold, _ = secs("HOLD", 5*time.Second); c.hold == 0 {
		c.hold = 5 * time.Second
	}
	return c
}

// Runner is one `paddock warm` invocation.
type Runner struct {
	Env   sys.Env
	State string // paddock's state dir
	Self  string // this binary: the timer re-runs it
	Stdin io.Reader
}

// Run is `paddock warm stop|prompt|end` (hooks: they print nothing and exit 0, whatever happens)
// or the detached `timer` they spawn.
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
		if len(argv) != 7 {
			return usageExit()
		}
		r.State = argv[1]
		r.timer(session{r.State, argv[2]}, argv[3], argv[4], argv[5], argv[6])
	default:
		return usageExit()
	}
	return 0
}

func usageExit() int {
	fmt.Fprintln(os.Stderr, `usage: paddock warm stop|prompt|end   (Claude Code hook payload on stdin)
  stop     after a turn: arm the timer that keeps the prompt cache warm, then compacts
  prompt   before a prompt: a real one resets the count and kills the timer
  end      session over: kill the timer, drop the state`)
	return 2
}

// session is one Claude Code session's state directory.
type session struct{ state, sid string }

func (s session) dir() string                { return filepath.Join(s.state, "warm", s.sid) }
func (s session) file(name string) string    { return filepath.Join(s.dir(), name) }
func (s session) read(name string) string    { b, _ := os.ReadFile(s.file(name)); return string(b) }
func (s session) write(name, v string) error { return os.WriteFile(s.file(name), []byte(v), 0o600) }
func (s session) pings() int                 { n, _ := strconv.Atoi(s.read("pings")); return n }

// log appends one line to the shared log, rotating it past 1 MiB.
func (s session) log(msg string) {
	path := filepath.Join(s.state, "warm", "warmer.log")
	if fi, err := os.Stat(path); err == nil && fi.Size() > logMax {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s %s\n", time.Now().Format("2006-01-02T15:04:05"), s.sid, msg)
}

// killTimer ends the session's timer and its hc send, which share the timer's process group. The
// command line is checked first: after a reboot the file may name an unrelated process, or
// another session's timer.
func (s session) killTimer() {
	pid, _ := strconv.Atoi(s.read("timer"))
	_ = os.Remove(s.file("timer"))
	if pid > 0 && strings.Contains(command(pid)+" ", " warm timer "+s.state+" "+s.sid+" ") {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

// command is a process's command line; "" when there is no such process.
func command(pid int) string { return ps(pid, "command=") }

// started tells a live Claude Code apart from a new process that reused its pid.
func started(pid int) string { return ps(pid, "lstart=") }

func ps(pid int, field string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-ww", "-o", field, "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// hook decodes the payload and runs fn; bad input is logged and the hook still exits 0.
func (r Runner) hook(event string, fn func(session, payload)) {
	var p payload
	err := json.NewDecoder(io.LimitReader(r.Stdin, 16<<20)).Decode(&p)
	s := session{r.State, p.SessionID}
	if err == nil && (p.SessionID == "" || strings.ContainsAny(p.SessionID, `/\.`)) {
		err = errors.New("no session id")
	}
	if err == nil {
		err = os.MkdirAll(s.dir(), 0o700)
	}
	if err != nil {
		_ = os.MkdirAll(filepath.Join(r.State, "warm"), 0o700)
		session{r.State, "?"}.log("error: bad input event=" + event)
		return
	}
	fn(s, p)
}

// payload is the part of a Claude Code hook payload the warmer reads.
type payload struct {
	SessionID  string `json:"session_id"`
	Transcript string `json:"transcript_path"`
	Prompt     string `json:"prompt"`
}

func (r Runner) onStop(s session, p payload) {
	pane := r.Env.Get("HC_TERMINAL_ID")
	if pane == "" || strings.HasPrefix(pane, "-") {
		s.log("skip: not in an hc terminal")
		return
	}
	pid, _ := strconv.Atoi(r.Env.Get("CLAUDE_PID"))
	if pid <= 0 {
		s.log("skip: no CLAUDE_PID")
		return
	}
	s.killTimer()
	if s.pings() > configFrom(r.Env).pings {
		s.log("skip: done")
		return
	}
	cmd := exec.Command(r.Self, "warm", "timer", r.State, s.sid, p.Transcript, pane, strconv.Itoa(pid), started(pid))
	cmd.Env = r.Env.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		s.log("error: " + err.Error())
		return
	}
	if err := s.write("timer", strconv.Itoa(cmd.Process.Pid)); err != nil {
		s.log("error: " + err.Error())
	}
	_ = cmd.Process.Release()
}

func (r Runner) onPrompt(s session, p payload) {
	n, text, _ := strings.Cut(s.read("pending"), "\n")
	_ = os.Remove(s.file("pending"))
	if text != "" && strings.TrimSpace(p.Prompt) == strings.TrimSpace(text) {
		_ = s.write("pings", n)
		return
	}
	s.killTimer()
	_ = s.write("pings", "0")
}

func (r Runner) onEnd(s session, _ payload) {
	s.killTimer()
	_ = os.RemoveAll(s.dir())
}

// timer is the detached process a Stop arms: one cycle of the warmer for one session.
func (r Runner) timer(s session, transcript, pane, claude, claudeStarted string) {
	defer func() {
		if s.read("timer") == strconv.Itoa(os.Getpid()) {
			_ = os.Remove(s.file("timer"))
		}
	}()
	cfg := configFrom(r.Env)
	time.Sleep(cfg.flush)
	recs := tail(transcript)
	ttl := cacheTTL(recs)
	if ttl == 0 {
		s.log("skip: no cache info")
		return
	}
	tokens := contextTokens(recs)
	if tokens < cfg.minTokens {
		s.log(fmt.Sprintf("skip: small context tokens=%d", tokens))
		return
	}
	delay := time.Duration(ttl-min(300, ttl/5)) * time.Second
	wait := delay
	if cfg.hasDelay {
		wait = cfg.delay
	}
	armed := time.Now()
	n := s.pings() + 1
	s.log(fmt.Sprintf("armed ttl=%d delay=%d sleep=%s tokens=%d pings=%d/%d", ttl, int(delay.Seconds()),
		strconv.FormatFloat(wait.Seconds(), 'f', -1, 64), tokens, n-1, cfg.pings))
	time.Sleep(wait)

	pid, _ := strconv.Atoi(claude)
	idle := func() bool {
		if lastActivity(transcript).After(armed) {
			s.log("skip: session active")
			return false
		}
		if claudeStarted == "" || started(pid) != claudeStarted {
			s.log("skip: claude exited")
			return false
		}
		return true
	}
	if !idle() || !emptyBox(s, pane, cfg.settle) || !idle() {
		return
	}

	text, what := KeepAlive, fmt.Sprintf("warm %d/%d", n, cfg.pings)
	switch {
	case n == cfg.pings:
		text, what = Tag+" Idle handoff before compaction.\n"+handoff.Request(s.state, s.sid)+"\nThen reply with only: ok", "handoff"
	case n > cfg.pings:
		text, what = "/compact", "compact"
	}
	if s.write("pending", strconv.Itoa(n)+"\n"+text) != nil {
		return // SessionEnd removed the directory
	}
	if err := send(pane, text, cfg.hold); err != nil {
		_ = os.Remove(s.file("pending"))
		s.log("abort: " + err.Error())
		return
	}
	_ = s.write("pings", strconv.Itoa(n)) // a /compact may fire no prompt hook
	s.log(what)
}

// emptyBox is whether Claude Code's input box reads empty twice, settle apart: nobody is typing.
// hc send appends to a draft it cannot see as a person's, so the warmer looks for itself.
func emptyBox(s session, pane string, settle time.Duration) bool {
	for i := range 2 {
		if i > 0 {
			time.Sleep(settle)
		}
		out, err := exec.Command("hc", "read", pane).Output()
		box, ok := parseBox(string(out))
		if err != nil || !ok {
			s.log("skip: cannot read screen")
			return false
		}
		if hasDraft(box) {
			s.log("skip: draft in input")
			return false
		}
	}
	return true
}

// send pastes and submits text with one `hc send`, from the terminal itself so it arrives bare. A
// send still waiting on a draft after hold is killed, so the ping never lands in a later turn.
func send(pane, text string, hold time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), hold)
	defer cancel()
	err := exec.CommandContext(ctx, "hc", "send", pane, text).Run()
	if ctx.Err() != nil {
		return errors.New("hc send held, ping left unsent")
	}
	if err != nil {
		return fmt.Errorf("hc send: %w", err)
	}
	return nil
}
