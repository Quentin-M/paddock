package e2e

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/swarm"
)

const (
	soloOmp    = "01900000-0000-7000-8000-0000aaaa0001"
	soloClaude = "00000000-0000-4000-8000-0000bbbb0002"
)

func (h *swarmHost) session(key, id string, args ...string) *exec.Cmd {
	c := h.cmd("", args...)
	c.Env = append(c.Env[:len(c.Env):len(c.Env)], key+"="+id)
	return c
}

func (h *swarmHost) attachSolo(key, id string) {
	h.t.Helper()
	if out, err := h.session(key, id, "attach", "team", "--repo", "org/app", "--summary", "solo work").CombinedOutput(); err != nil {
		h.t.Fatalf("attach: %v\n%s", err, out)
	}
}

func (h *swarmHost) post(to, kind, body string) {
	h.t.Helper()
	p := swarm.HubSendPayload{From: "bob:core", Kind: kind, Body: body}
	if to != "" {
		p.To = []string{to}
	}
	_, err := h.bob.PostMessage(h.t.Context(), "repo:org/app", p)
	must(h.t, err)
}

// pusher runs the push omp's extension runs; next returns its next batch, "" when none comes.
func (h *swarmHost) pusher(id string) (next func(time.Duration) string, closeStdin func() error) {
	h.t.Helper()
	c := h.cmd("", "push", "--session", id)
	stdin, err := c.StdinPipe()
	must(h.t, err)
	stdout, err := c.StdoutPipe()
	must(h.t, err)
	must(h.t, c.Start())
	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		for sc := bufio.NewScanner(stdout); sc.Scan(); {
			var l struct{ Text string }
			_ = json.Unmarshal(sc.Bytes(), &l)
			lines <- l.Text
		}
	}()
	h.t.Cleanup(func() { _ = c.Process.Kill() })
	return func(d time.Duration) string {
			select {
			case l := <-lines:
				return l
			case <-time.After(d):
				return ""
			}
		}, func() error {
			stdin.Close()
			return c.Wait()
		}
}

func TestPushReachesOnlyTheSoloSessionThatAttached(t *testing.T) {
	h := newSwarmHost(t)
	h.post("", "question", "asked before the attach")
	h.attachSolo("PI_SESSION_ID", soloOmp)
	h.attachSolo("CLAUDE_CODE_SESSION_ID", soloClaude)

	if out, err := h.cmd("", "push", "--session", "01900000-0000-7000-8000-0000cccc0003").CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("a session that never attached: %v %q, want a silent exit 0", err, out)
	}

	next, closeStdin := h.pusher(soloOmp)
	h.post("", "fyi", "held note")
	h.post("alice:solo-bbbb0002", "question", "for the other session")
	if got := next(3 * time.Second); got != "" {
		t.Fatalf("fyi, history or another session's message woke it:\n%s", got)
	}
	h.post("", "question", "who owns <staging>?")
	got := next(10 * time.Second)
	for _, want := range []string{swarm.UntrustedPeerNotice, "held note", "who owns &lt;staging&gt;?"} {
		if !strings.Contains(got, want) {
			t.Errorf("push misses %q:\n%s", want, got)
		}
	}
	for _, not := range []string{"before the attach", "for the other session"} {
		if strings.Contains(got, not) {
			t.Errorf("push contains %q:\n%s", not, got)
		}
	}
	h.post("alice:solo-aaaa0001", "fyi", "direct note")
	if got := next(10 * time.Second); !strings.Contains(got, "direct note") || strings.Contains(got, "who owns") {
		t.Errorf("a direct fyi must wake it, once:\n%s", got)
	}

	if out, err := h.cmd("", "push", "--session", soloOmp).CombinedOutput(); err == nil {
		t.Errorf("a second push for the session must fail so its owner retries: %s", out)
	}
	if err := closeStdin(); err != nil {
		t.Errorf("push after its stdin closed: %v, want exit 0", err)
	}

	h.post("", "question", "asked while closed")
	next, _ = h.pusher(soloOmp)
	if got := next(10 * time.Second); !strings.Contains(got, "asked while closed") {
		t.Errorf("a resumed session misses what came while it was closed:\n%s", got)
	}

	if out, err := h.session("PI_SESSION_ID", soloOmp, "send", "--room", hubRoom, "mine").CombinedOutput(); err != nil {
		t.Fatalf("send: %v\n%s", err, out)
	}
	msgs, err := h.bob.TailMessages(t.Context(), "repo:org/app", 1)
	must(t, err)
	if len(msgs) != 1 || msgs[0].From != "alice:solo-aaaa0001" {
		t.Errorf("solo send signed %+v", msgs)
	}
	if out, err := h.session("PI_SESSION_ID", soloOmp, "detach", "team").CombinedOutput(); err != nil {
		t.Fatalf("detach: %v\n%s", err, out)
	}
	if out, err := h.cmd("", "push", "--session", soloOmp).CombinedOutput(); err != nil || len(out) != 0 {
		t.Errorf("push after detach: %v %q, want a silent exit 0", err, out)
	}
}

func TestPushHookWakesClaudeOnce(t *testing.T) {
	h := newSwarmHost(t)
	h.attachSolo("CLAUDE_CODE_SESSION_ID", soloClaude)
	hook := func(payload string, extra ...string) (*exec.Cmd, *strings.Builder) {
		c := h.cmd("", "push", "--hook")
		c.Env = append(c.Env[:len(c.Env):len(c.Env)], extra...)
		c.Stdin = strings.NewReader(payload)
		var errOut strings.Builder
		c.Stdout, c.Stderr = io.Discard, &errOut
		must(t, c.Start())
		return c, &errOut
	}
	payload := `{"session_id":"` + soloClaude + `"}`

	sub, _ := hook(`{"session_id":"` + soloClaude + `","agent_id":"a1"}`)
	if err := sub.Wait(); err != nil {
		t.Errorf("a subagent's hook: %v, want exit 0", err)
	}

	first, text := hook(payload)
	time.Sleep(time.Second)
	second, _ := hook(payload)
	if err := second.Wait(); err != nil {
		t.Errorf("a hook while one waits: %v, want exit 0", err)
	}
	h.post("", "handoff", "take over the branch")
	var exit *exec.ExitError
	if err := first.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(text.String(), "take over the branch") {
		t.Fatalf("hook: %v, want exit 2 with the message\n%s", err, text)
	}

	claude := exec.Command("sleep", "60")
	must(t, claude.Start())
	orphan, text := hook(payload, "CLAUDE_PID="+strconv.Itoa(claude.Process.Pid))
	time.Sleep(time.Second)
	must(t, claude.Process.Kill())
	_ = claude.Wait()
	if err := orphan.Wait(); err != nil {
		t.Errorf("a hook whose Claude died: %v, want exit 0\n%s", err, text)
	}
}

func TestQuestionAskedAsTheQueenRegistersIsPushed(t *testing.T) {
	h := newSwarmHost(t)
	var once sync.Once
	ask := func(id string) {
		if id == "alice:solo-aaaa0001" {
			once.Do(func() { h.post(id, "question", "welcome, who are you?") })
		}
	}
	h.onRegister.Store(&ask)
	h.attachSolo("PI_SESSION_ID", soloOmp)
	next, _ := h.pusher(soloOmp)
	if got := next(10 * time.Second); !strings.Contains(got, "welcome, who are you?") {
		t.Fatalf("a question asked during the attach was lost: %q", got)
	}
}
