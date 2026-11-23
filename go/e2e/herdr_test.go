package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestHerdrResumeAfterLoss drives the real chain on this machine's herdr-core, launcher and claude:
// a kept terminal runs claude, its root shell dies the way a reboot kills it, the core restarts
// the shell, and the shell resumes the same session. It needs the zshrc resume hook from
// infra/nix. Opt in with HARNESS_E2E_HERDR=1: it starts a real claude session.
func TestHerdrResumeAfterLoss(t *testing.T) {
	if os.Getenv("HARNESS_E2E_HERDR") != "1" {
		t.Skip("HARNESS_E2E_HERDR=1 runs it against this machine's herdr-core and claude")
	}
	hc := hcClient{t: t}
	name := fmt.Sprintf("harness-e2e-%d", time.Now().UnixNano()%1_000_000)
	var term struct{ Address string }
	hc.json(&term, "run", "--bg", "--keep", "--no-parent", "--name", name, "--cwd", code, "--", "/bin/zsh", "-l")
	t.Cleanup(func() {
		hc.quiet("kill", term.Address)
		hc.quiet("rm", term.Address)
	})
	record := filepath.Join(os.Getenv("HOME"), ".local/state/harness/herdr", term.Address+".json")
	t.Cleanup(func() { os.Remove(record) })

	hc.do("send", term.Address, filepath.Join(code, "go/cmd/claude/main.sh"))
	hc.untilScreen(term.Address, "bypass permissions", 90*time.Second)
	rec := readRecord(t, record, 30*time.Second)
	hc.keys(term.Address, "/rename harness-e2e")
	hc.do("keys", term.Address, "enter")
	until(t, 30*time.Second, "transcript "+rec.Transcript, func() bool { _, err := os.Stat(rec.Transcript); return err == nil })
	t.Cleanup(func() { os.Remove(rec.Transcript) })

	root := hc.get(term.Address).Pid
	if err := syscall.Kill(root, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	until(t, 90*time.Second, "claude --resume "+rec.Session+" in the recovered shell", func() bool {
		g := hc.get(term.Address)
		return g.Pid != root && strings.Contains(strings.Join(g.Foreground.Argv, " "), "--resume "+rec.Session)
	})
	if again := readRecord(t, record, 30*time.Second); again.Session != rec.Session {
		t.Errorf("record moved to %s, want %s", again.Session, rec.Session)
	}

	hc.untilScreen(term.Address, "bypass permissions", 90*time.Second)
	hc.keys(term.Address, "/exit")
	hc.do("keys", term.Address, "enter")
	until(t, 30*time.Second, "record dropped after /exit", func() bool { _, err := os.Stat(record); return os.IsNotExist(err) })
}

type herdrRecord struct{ Session, Transcript string }

func readRecord(t *testing.T, path string, d time.Duration) herdrRecord {
	t.Helper()
	var r herdrRecord
	until(t, d, "record "+path, func() bool {
		b, err := os.ReadFile(path)
		return err == nil && json.Unmarshal(b, &r) == nil && r.Session != ""
	})
	return r
}

func until(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out after %s waiting for %s", d, what)
}

// hcClient runs herdr-core as no terminal: from inside an agent's terminal, hc would wrap sent
// text in <hc from=…> tags.
type hcClient struct{ t *testing.T }

func (c hcClient) cmd(args ...string) *exec.Cmd {
	cmd := exec.Command("herdr-core", args...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HC_TERMINAL_ID=") && !strings.HasPrefix(kv, "HC_SCOPE=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	return cmd
}

func (c hcClient) do(args ...string) []byte {
	c.t.Helper()
	out, err := c.cmd(args...).Output()
	if err != nil {
		c.t.Fatalf("herdr-core %v: %v", args, err)
	}
	return out
}

func (c hcClient) quiet(args ...string) { _ = c.cmd(args...).Run() }

func (c hcClient) json(v any, args ...string) {
	c.t.Helper()
	args = append([]string{args[0], "--json"}, args[1:]...) // before any "--" that ends hc's flags
	if err := json.Unmarshal(c.do(args...), v); err != nil {
		c.t.Fatal(err)
	}
}

// keys types text one key at a time, so a slash command reaches claude's prompt as typed.
func (c hcClient) keys(addr, text string) {
	c.t.Helper()
	ks := []string{"keys", addr}
	for _, r := range text {
		k := string(r)
		if r == ' ' {
			k = "space"
		}
		ks = append(ks, k)
	}
	c.do(ks...)
}

type hcTerminal struct {
	Pid        int
	Foreground struct{ Argv []string }
}

func (c hcClient) get(addr string) hcTerminal {
	c.t.Helper()
	var g hcTerminal
	c.json(&g, "get", addr)
	return g
}

func (c hcClient) untilScreen(addr, text string, d time.Duration) {
	c.t.Helper()
	until(c.t, d, fmt.Sprintf("%q on %s", text, addr), func() bool {
		out, err := c.cmd("read", addr).Output()
		if strings.Contains(string(out), "Yes, I trust this folder") {
			c.quiet("keys", addr, "down", "enter")
		}
		return err == nil && strings.Contains(string(out), text)
	})
}
