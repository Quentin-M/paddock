package warm

import (
	"context"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// worker is a running timer: Stop's detached child, which owns the file timer.<pid> until it ends.
type worker struct {
	ctx        context.Context
	r          Runner
	cfg        Config
	s          session
	t          term
	transcript string
	claude     int
	claudeBorn string // Claude Code's start time when armed
	armedAt    time.Time
	gen        int64 // the generation this timer armed under
}

// sleep waits d; false when the timer was cancelled meanwhile.
func (w *worker) sleep(d time.Duration) bool {
	if d <= 0 {
		return w.ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-w.ctx.Done():
		return false
	}
}

func (w *worker) log(msg string) { w.r.log(w.s, msg) }

// current is whether nobody cancelled this timer: not a prompt, a re-arm nor SessionEnd.
func (w *worker) current() bool {
	return w.ctx.Err() == nil && w.s.has(w.s.timerFile(os.Getpid()))
}

// holds runs fn under the lock when this timer's session still exists under its generation; false
// otherwise, and then nothing was touched.
func (w *worker) holds(fn func()) bool {
	ok := false
	_ = w.s.locked(func() {
		if w.s.exists() && w.s.gen() == w.gen {
			ok = true
			fn()
		}
	})
	return ok
}

// runTimer is the timer body; every guard logs why it did nothing.
func (r Runner) runTimer(a []string) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	// a: session, transcript, mux, pane, Claude Code's pid and start time
	claude, _ := strconv.Atoi(a[4])
	w := &worker{ctx: ctx, r: r, cfg: configFrom(r.Env), s: newSession(r.State, a[0]), t: term{mux: a[2], pane: a[3]},
		transcript: a[1], claude: claude, claudeBorn: a[5]}
	// The marker stays until the timer ends, so a prompt or SessionEnd can cancel every step.
	defer os.Remove(w.s.file(w.s.timerFile(os.Getpid())))

	// Stop fires before the turn's usage line is flushed.
	if !w.sleep(w.cfg.Flush) {
		return
	}
	if !w.s.lockedCurrent(&w.gen) {
		return
	}
	recs := tail(w.transcript)
	ttl := cacheTTL(recs)
	if ttl == 0 {
		w.log("skip: no cache info")
		return
	}
	tokens := contextTokens(recs)
	if tokens < w.cfg.MinTokens {
		w.log("skip: small context tokens=" + strconv.Itoa(tokens))
		return
	}
	delay := time.Duration(ttl-min(300, ttl/5)) * time.Second
	wait := delay
	if w.cfg.HasDelay {
		wait = w.cfg.Delay
	}
	w.armedAt = time.Now()
	if last := lastActivity(w.transcript); last.After(w.armedAt) {
		w.armedAt = last
	}
	w.log("armed ttl=" + strconv.Itoa(ttl) + " delay=" + secs(delay) + " sleep=" + secs(wait) + " tokens=" +
		strconv.Itoa(tokens) + " pings=" + strconv.Itoa(w.s.readInt("pings")) + "/" + strconv.Itoa(w.cfg.Pings))

	if !w.sleep(wait) || !w.idle() || !w.emptyBox() || !w.idle() {
		return
	}
	var n int
	if !w.holds(func() { n = w.s.readInt("pings") + 1 }) || !w.current() {
		return
	}
	var text, what string
	switch {
	case n < w.cfg.Pings:
		text, what = KeepAlive, "warm "+strconv.Itoa(n)+"/"+strconv.Itoa(w.cfg.Pings)
	case n == w.cfg.Pings:
		text, what = handoffPing(r.State, w.s.sid), "handoff"
	default:
		text, what = "/compact", "compact"
	}
	if w.t.mux != muxHC {
		text = flatten(text)
	}
	sentAt, ok := w.deliver(text, n)
	if !ok {
		return
	}
	if text == "/compact" && w.t.mux == muxCmux {
		// A compaction may end no turn, so no Stop hook comes to look for the notification.
		quiet := false
		w.holds(func() { quiet = w.s.has("pending") })
		if quiet {
			r.spawnQuiet(w.s, w.t.pane, sentAt)
		}
	}
	w.log(what)
}

func secs(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', -1, 64) }

// lockedCurrent reads the generation of the session this timer owns; false when it was cancelled.
func (s session) lockedCurrent(gen *int64) bool {
	ok := false
	_ = s.locked(func() {
		if s.exists() && s.has(s.timerFile(os.Getpid())) {
			*gen, ok = s.gen(), true
		}
	})
	return ok
}

// idle is whether nobody used the session since this timer armed, and its Claude Code still runs
// (a killed one leaves its last screen, with an empty box, over a shell).
func (w *worker) idle() bool {
	if !w.current() {
		return false
	}
	if lastActivity(w.transcript).After(w.armedAt) {
		w.log("skip: session active")
		return false
	}
	if w.claudeBorn == "" || processStarted(w.claude) != w.claudeBorn {
		w.log("skip: claude exited")
		return false
	}
	return true
}

// emptyBox is whether the input box stays empty across the settle wait: nobody is typing into it.
func (w *worker) emptyBox() bool {
	for i := range 2 {
		if i > 0 && !w.sleep(w.cfg.Settle) {
			return false
		}
		box, ok := w.t.box()
		if !ok {
			w.log("skip: cannot read screen")
			return false
		}
		if hasDraft(box) {
			w.log("skip: draft in input")
			return false
		}
	}
	return true
}

// deliver sends text as ping n and commits the count; sentAt is when it went out. Every state
// change takes the lock and holds only for this timer's generation, so a superseded timer, or one
// whose session ended, touches nothing.
func (w *worker) deliver(text string, n int) (sentAt string, ok bool) {
	sentAt = time.Now().UTC().Format("2006-01-02T15:04:05Z")
	started := false
	w.holds(func() {
		if w.current() {
			w.s.write("pending", text)
			w.s.write("pending_pings", strconv.Itoa(n))
			w.s.write("sent_at", sentAt)
			started = true
		}
	})
	if !started {
		return sentAt, false
	}
	// drop takes back what this send wrote, unless a prompt hook already consumed it.
	drop := func() {
		w.holds(func() {
			if w.s.has("pending") {
				w.s.rm("pending", "pending_pings", "sent_at")
			}
			w.s.rm(w.s.timerFile(os.Getpid()))
		})
	}
	// commit counts the ping once: the prompt hook of our own ping may have counted it already.
	commit := func() {
		if w.s.has("pending_pings") {
			w.s.write("pings", strconv.Itoa(n))
			w.s.rm("pending_pings")
		}
	}

	if w.t.mux == muxHC {
		// hc pastes and submits in one call and can hold on a person's unfinished draft. The
		// timer file stays through the call, so a prompt or SessionEnd cancels the held send.
		res := hcSend(w.ctx, w.t.pane, text, w.cfg.Hold)
		switch res {
		case sendOK:
			if !w.holds(func() { commit(); w.s.rm(w.s.timerFile(os.Getpid())) }) {
				return sentAt, false
			}
			return sentAt, true
		case sendHeld:
			w.log("abort: hc send held, ping left unsent")
			drop()
		case sendFailed:
			w.log("error: send failed")
			drop()
		}
		return sentAt, false
	}

	if !w.t.typeText(text) {
		drop()
		w.log("error: send failed")
		return sentAt, false
	}
	if !w.idle() {
		drop()
		return sentAt, false
	}
	// Enter submits the whole box, so press it only while the box holds the ping alone. Nothing
	// but this read may sit between the match and Enter.
	matched := false
	for range 10 {
		if box, ok := w.t.box(); ok && boxHolds(box, text) {
			matched = true
			break
		}
		if !w.sleep(w.cfg.Poll) {
			return sentAt, false
		}
	}
	if !matched {
		drop()
		w.log("abort: input changed, ping left unsent")
		return sentAt, false
	}
	// Count the ping and release the timer file before Enter, so the prompt hook that Enter
	// brings cannot signal this timer ahead of its own bookkeeping.
	prev := 0
	if !w.holds(func() {
		prev = w.s.readInt("pings")
		commit()
		w.s.rm(w.s.timerFile(os.Getpid()))
	}) {
		return sentAt, false
	}
	if !w.t.pressEnter() {
		w.holds(func() {
			if w.s.has("pending") {
				w.s.write("pings", strconv.Itoa(prev))
				w.s.rm("pending", "pending_pings", "sent_at")
			}
		})
		w.log("error: send failed")
		return sentAt, false
	}
	return sentAt, true
}

// runQuiet dismisses the cmux notifications on surface created since our ping went out. cmux posts
// its turn-complete notification from a hook running beside ours, so it polls for it.
func (r Runner) runQuiet(sid, surface, since string) {
	s := newSession(r.State, sid)
	cfg := configFrom(r.Env)
	floor, err := time.Parse(time.RFC3339, since)
	var ids []string
	for range 10 {
		time.Sleep(cfg.Quiet)
		ns, ok := listNotifications()
		if !ok {
			continue
		}
		for _, n := range ns {
			if n.ID != "" && n.SurfaceID == surface && notBefore(n.CreatedAt, since, floor, err == nil) {
				ids = append(ids, n.ID)
			}
		}
		if len(ids) > 0 {
			break
		}
	}
	if len(ids) == 0 {
		r.log(s, "quiet: none")
		return
	}
	done := 0
	for _, id := range ids {
		if dismissNotification(id) {
			done++
		}
	}
	r.log(s, "quiet: dismissed "+strconv.Itoa(done))
}

// notBefore is whether a notification was created at or after since; times parse when they can, and
// a stamp with a fraction would otherwise sort before the same second without one.
func notBefore(created, since string, floor time.Time, floorOK bool) bool {
	if t, err := time.Parse(time.RFC3339Nano, created); err == nil && floorOK {
		return !t.Before(floor)
	}
	return strings.Compare(created, since) >= 0
}
