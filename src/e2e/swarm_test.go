package e2e

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/swarm"
)

const hubRoom = "@team/repo:org/app"

// swarmHost is one machine with swarms a and b attached to a hub.
type swarmHost struct {
	t   *testing.T
	env []string
	bob *swarm.OvermindClient
	// onRegister runs each time a queen registers or heartbeats, before the hub answers it.
	onRegister atomic.Pointer[func(queenID string)]
}

func newSwarmHost(t *testing.T) *swarmHost {
	srv, err := swarm.NewOvermindServer(swarm.ServerConfig{
		BearerTokens: map[string]string{"tok-alice": "alice@example.com", "tok-bob": "bob@example.com"},
	})
	must(t, err)
	t.Cleanup(func() { srv.Close() })
	h := &swarmHost{t: t}
	hub := srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, isQueen := strings.CutPrefix(r.URL.Path, "/v1/queens/")
		if fn := h.onRegister.Load(); isQueen && r.Method == http.MethodPut && fn != nil {
			(*fn)(id)
		}
		hub.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { ts.CloseClientConnections(); ts.Close() })
	h.bob, err = swarm.NewOvermindClient("team", swarm.HubConfig{URL: ts.URL, Token: "tok-bob"})
	must(t, err)

	dir := t.TempDir()
	cfg := filepath.Join(dir, "swarm.yaml")
	write(t, cfg, dumpYAML(t, kv{"hubs": kv{"team": kv{"url": ts.URL, "token": "tok-alice", "default_id": "alice:{{room}}"}}}))
	h.env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "HARNESS_STATE=" + filepath.Join(dir, "state"), "PADDOCK_SWARM_CONFIG=" + cfg,
	}
	t.Cleanup(func() { _ = exec.Command("pkill", "-9", "-f", uplinkProc()).Run() })
	for _, room := range []string{"a", "b"} {
		h.run(room, "join", "--as", "coordinator", "--role", "coordinator")
		h.run(room, "attach", "team", "--repo", "org/app")
	}
	return h
}

func uplinkProc() string { return harnessBin + " swarm uplink run" }

func (h *swarmHost) cmd(room string, args ...string) *exec.Cmd {
	c := exec.Command(harnessBin, append([]string{"swarm"}, args...)...)
	c.Env = h.env
	if room != "" {
		c.Env = append(c.Env[:len(c.Env):len(c.Env)], "SWARM_ROOM="+room)
	}
	return c
}

func (h *swarmHost) run(room string, args ...string) string {
	h.t.Helper()
	out, err := h.cmd(room, args...).CombinedOutput()
	if err != nil {
		h.t.Fatalf("swarm %q: %v\n%s", args, err, out)
	}
	return string(out)
}

func (h *swarmHost) killUplink() {
	h.t.Helper()
	if !waitFor(func() bool { return exec.Command("pgrep", "-f", uplinkProc()).Run() == nil }) {
		h.t.Fatal("no uplink is running")
	}
	must(h.t, exec.Command("pkill", "-9", "-f", uplinkProc()).Run())
	if !waitFor(func() bool { return exec.Command("pgrep", "-f", uplinkProc()).Run() != nil }) {
		h.t.Fatal("uplink survived the kill")
	}
}

func TestWaitGetsPeerMessagesThoughTheUplinkDied(t *testing.T) {
	for _, when := range []string{"before wait", "during wait"} {
		t.Run(when, func(t *testing.T) {
			h := newSwarmHost(t)
			if when == "before wait" {
				h.killUplink()
			}
			var out strings.Builder
			wait := h.cmd("b", "wait", "--as", "coordinator", "--include-hubs", "--timeout", "15")
			wait.Stdout, wait.Stderr = &out, &out
			must(t, wait.Start())
			if when == "during wait" {
				time.Sleep(500 * time.Millisecond)
				h.killUplink()
			}
			_, err := h.bob.PostMessage(t.Context(), "repo:org/app", swarm.HubSendPayload{
				From: "bob:core", To: []string{"alice:b"}, Kind: "question", Body: "still there?",
			})
			must(t, err)
			if err := wait.Wait(); err != nil || !strings.Contains(out.String(), "still there?") {
				t.Fatalf("wait: %v\n%s", err, out.String())
			}
		})
	}
}

// The herdr panel sends outside any swarm, on a host with several attached.
func TestHubSendFromOutsideASwarm(t *testing.T) {
	h := newSwarmHost(t)
	h.run("", "send", "--room", hubRoom, "--kind", "fyi", "--from", "alice:herdr", "--", "--looks like a flag")
	msgs, err := h.bob.TailMessages(t.Context(), "repo:org/app", 1)
	must(t, err)
	if len(msgs) != 1 || msgs[0].From != "alice:herdr" || msgs[0].Body != "--looks like a flag" {
		t.Fatalf("hub got %+v", msgs)
	}
	if out, err := h.cmd("", "send", "--room", hubRoom, "who am I").CombinedOutput(); err == nil || !strings.Contains(string(out), "--from") {
		t.Fatalf("an ambiguous sender must be refused: %v\n%s", err, out)
	}
}
