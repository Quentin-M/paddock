package warm

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/Quentin-M/paddock/sys"
)

const (
	muxHC    = "hc"
	muxTmux  = "tmux"
	muxHerdr = "herdr"
	muxCmux  = "cmux"

	callTimeout = 5 * time.Second
)

// term is the terminal pane that owns the session.
type term struct{ mux, pane string }

// detect picks the pane the session runs in. TERM_PROGRAM names the innermost multiplexer, because
// the pane variables of outer ones leak inward (tmux started in herdr keeps HERDR_PANE_ID).
// herdr-core (hc) sets no TERM_PROGRAM, so its terminal id outranks a leaked CMUX_SURFACE_ID.
func detect(env sys.Env) (term, bool) {
	var t term
	switch env.Get("TERM_PROGRAM") {
	case "tmux":
		t = term{muxTmux, env.Get("TMUX_PANE")}
	case "herdr":
		t = term{muxHerdr, env.Get("HERDR_PANE_ID")}
	default:
		if id := env.Get("HC_TERMINAL_ID"); id != "" {
			t = term{muxHC, id}
		} else {
			t = term{muxCmux, env.Get("CMUX_SURFACE_ID")}
		}
	}
	t.pane = strings.TrimSpace(t.pane)
	return t, t.pane != "" && !strings.HasPrefix(t.pane, "-")
}

// run is one terminal CLI call; ok is whether it exited 0.
func run(name string, args ...string) (out string, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var b bytes.Buffer
	cmd.Stdout = &b
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	return b.String(), err == nil
}

// readScreen is what the pane shows. herdr's `visible` source follows the scrollback viewport and
// tmux's capture-pane ignores copy mode, while typed keys reach the live input or the mode's key
// table: so herdr reads its bottom-anchored `detection` snapshot, and a tmux pane in a mode reads
// as unreadable. `hc read` prints the live screen only.
func (t term) readScreen() (string, bool) {
	switch t.mux {
	case muxCmux:
		return run("cmux", "read-screen", "--surface", t.pane, "--lines", "60")
	case muxHerdr:
		return run("herdr", "pane", "read", t.pane, "--source", "detection")
	case muxHC:
		return run("hc", "read", t.pane)
	case muxTmux:
		if mode, ok := run("tmux", "display-message", "-p", "-t", t.pane, "#{pane_in_mode}"); !ok || strings.TrimSpace(mode) != "0" {
			return "", false
		}
		return run("tmux", "capture-pane", "-p", "-t", t.pane)
	}
	return "", false
}

// box is the input box on the pane's screen.
func (t term) box() ([]string, bool) {
	screen, ok := t.readScreen()
	if !ok {
		return nil, false
	}
	return parseBox(screen)
}

func (t term) typeText(text string) bool {
	var ok bool
	switch t.mux {
	case muxCmux:
		_, ok = run("cmux", "send", "--surface", t.pane, text)
	case muxHerdr:
		_, ok = run("herdr", "pane", "send-text", t.pane, text)
	case muxTmux:
		_, ok = run("tmux", "send-keys", "-t", t.pane, "-l", text)
	}
	return ok
}

func (t term) pressEnter() bool {
	var ok bool
	switch t.mux {
	case muxCmux:
		_, ok = run("cmux", "send-key", "--surface", t.pane, "enter")
	case muxHerdr:
		_, ok = run("herdr", "pane", "send-keys", t.pane, "enter")
	case muxTmux:
		_, ok = run("tmux", "send-keys", "-t", t.pane, "Enter")
	}
	return ok
}

type sendResult int

const (
	sendOK        sendResult = iota
	sendCancelled            // the timer was cancelled while hc send ran
	sendHeld                 // hc send held past the limit; it was killed
	sendFailed
)

// hcSend pastes and submits text in one `hc send`. hc holds the call while a person's draft is
// unfinished, so the call runs in its own process group: a cancel (ctx) or the hold limit kills
// the whole group, and the ping is dropped instead of landing in a turn started meanwhile. A send
// that already exited 0 counts as sent.
func hcSend(ctx context.Context, pane, text string, hold time.Duration) sendResult {
	if ctx.Err() != nil {
		return sendCancelled
	}
	cmd := exec.Command("hc", "send", pane, text)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if cmd.Start() != nil {
		return sendFailed
	}
	pid := cmd.Process.Pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t := time.NewTimer(hold)
	defer t.Stop()
	select {
	case err := <-done:
		killGroup(pid, nil) // whatever the leader left running
		if err != nil {
			return sendFailed
		}
		return sendOK
	case <-t.C:
		if killGroup(pid, done) {
			return sendOK
		}
		return sendHeld
	case <-ctx.Done():
		if killGroup(pid, done) {
			return sendOK
		}
		return sendCancelled
	}
}

// killGroup ends the process group led by pid and reports whether the leader had exited 0. done
// carries the leader's Wait (nil when it was already reaped): TERM first, KILL for what outlives
// 300 ms.
func killGroup(pid int, done <-chan error) (exitedOK bool) {
	var res error
	got := done == nil
	reap := func() {
		if !got {
			select {
			case res = <-done:
				got = true
			default:
			}
		}
	}
	reap()
	if !got || groupAlive(pid) {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		reap()
		if got && !groupAlive(pid) {
			return res == nil
		}
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	if !got {
		select {
		case res = <-done:
			got = true
		case <-time.After(300 * time.Millisecond):
		}
	}
	return got && res == nil
}

func groupAlive(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || err == syscall.EPERM
}

// notification is the part of cmux's list-notifications the quiet pass reads.
type notification struct {
	ID        string `json:"id"`
	SurfaceID string `json:"surface_id"`
	CreatedAt string `json:"created_at"`
}

func listNotifications() ([]notification, bool) {
	out, ok := run("cmux", "--json", "list-notifications")
	if !ok {
		return nil, false
	}
	var ns []notification
	return ns, json.Unmarshal([]byte(out), &ns) == nil
}

func dismissNotification(id string) bool {
	_, ok := run("cmux", "dismiss-notification", "--id", id)
	return ok
}
