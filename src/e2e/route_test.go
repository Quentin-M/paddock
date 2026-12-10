package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type sessionEntry struct {
	Type       string          `json:"type"`
	CustomType string          `json:"customType"`
	Data       json.RawMessage `json:"data"`
}

type routeRun struct {
	decisions    []map[string]any
	outcomes     []map[string]any
	decisionFile string
	outcomeFiles map[string]bool
}

// runRoute renders the route extension with routing and a fake `paddock route pick` running pickScript,
// then runs omp once with prompt in a temp git repo holding files.
func runRoute(t *testing.T, routing map[string]any, pickScript, prompt string, files map[string]string) routeRun {
	t.Helper()
	const parent = "agentgateway/gemini-4-hydrogen"
	tmp := t.TempDir()

	pick := filepath.Join(tmp, "paddock")
	must(t, os.WriteFile(pick, []byte("#!/bin/sh\nIN=$(cat)\n"+pickScript+"\n"), 0o755))
	routing["intervention"], routing["classifier"], routing["floor"], routing["timeout_ms"] = "route/1", parent, 0.0, 30000
	cfg, err := json.Marshal(routing)
	must(t, err)
	src, err := os.ReadFile(filepath.Join(code, "src", "agents", "omp", "paddock-route.ts"))
	must(t, err)
	self, _ := json.Marshal(pick)
	ext := strings.Replace(strings.Replace(string(src), "__PADDOCK__", string(self), 1), "__ROUTING__", string(cfg), 1)
	extPath := filepath.Join(tmp, "paddock-route.ts")
	must(t, os.WriteFile(extPath, []byte(ext), 0o644))

	repo := filepath.Join(tmp, "repo")
	must(t, os.MkdirAll(repo, 0o755))
	for name, text := range files {
		must(t, os.WriteFile(filepath.Join(repo, name), []byte(text), 0o644))
	}
	for _, argv := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"}} {
		c := exec.Command("git", argv...)
		c.Dir = repo
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", argv, err, out)
		}
	}

	sessions := filepath.Join(tmp, "sessions")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, "omp", "-p", "--wait-async", "--session-dir", sessions, "--model", parent, "--no-extensions", "-e", extPath, prompt)
	c.Dir = repo
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("omp: %v\n%s", err, out)
	}

	run := routeRun{outcomeFiles: map[string]bool{}}
	must(t, filepath.WalkDir(sessions, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".jsonl" {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<26)
		for sc.Scan() {
			var e sessionEntry
			if json.Unmarshal(sc.Bytes(), &e) != nil || e.Type != "custom" {
				continue
			}
			var data map[string]any
			if json.Unmarshal(e.Data, &data) != nil {
				continue
			}
			switch e.CustomType {
			case "paddock.decision":
				run.decisions = append(run.decisions, data)
				run.decisionFile = path
			case "paddock.outcome":
				run.outcomes = append(run.outcomes, data)
				run.outcomeFiles[path] = true
			}
		}
		return sc.Err()
	}))
	return run
}

func signalsOf(o map[string]any) map[string]any {
	sig, _ := o["signals"].(map[string]any)
	return sig
}

func TestRouteExtensionRoutesARealSubagent(t *testing.T) {
	if os.Getenv("PADDOCK_E2E_OMP") != "1" {
		t.Skip("set PADDOCK_E2E_OMP=1 to run omp against a real model")
	}
	const picked = "agentgateway/gemini-4-neon"
	run := runRoute(t, map[string]any{
		"agents": []string{"task"}, "order": []string{"routine", "standard", "demanding"},
		"tiers": map[string][]string{"routine": {picked}, "standard": {picked}, "demanding": {picked}},
	}, `echo '{"model":"`+picked+`","policy":"single","stats":{}}'`,
		"Delegate exactly one task to the task agent with the task tool: have it run `echo ok` with bash and yield. Do nothing else yourself, then say done.", nil)

	if len(run.decisions) != 1 || run.decisions[0]["kind"] != "route" {
		t.Fatalf("decisions: %v", run.decisions)
	}
	action, _ := run.decisions[0]["action"].(map[string]any)
	if action["model"] != picked || action["fail_open"] != nil {
		t.Fatalf("decision did not route: %v", run.decisions[0])
	}
	if len(run.outcomes) == 0 {
		t.Fatal("no paddock.outcome entry")
	}
	delete(run.outcomeFiles, run.decisionFile)
	if len(run.outcomeFiles) == 0 {
		t.Fatal("the child session wrote no paddock.outcome of its own")
	}
	var onPicked bool
	for _, o := range run.outcomes {
		if o["decision"] != run.decisions[0]["id"] {
			t.Fatalf("outcome for another decision: %v", o)
		}
		if m, _ := signalsOf(o)["model"].(string); strings.HasSuffix(m, "gemini-4-neon") {
			onPicked = true
		}
	}
	if !onPicked {
		t.Fatalf("no outcome reports the child on %s: %v", picked, run.outcomes)
	}
}

func TestRouteExtensionABsAFixedReviewer(t *testing.T) {
	if os.Getenv("PADDOCK_E2E_OMP") != "1" {
		t.Skip("set PADDOCK_E2E_OMP=1 to run omp against a real model")
	}
	const arm = "agentgateway/gemini-4-hydrogen"
	run := runRoute(t, map[string]any{
		"agents": []string{"task"}, "order": []string{"routine"},
		"tiers": map[string][]string{"routine": {arm}},
		"fixed": map[string][]string{"reviewer": {arm, "agentgateway/gemini-4-neon"}},
	}, `case "$IN" in *fixed:reviewer*) echo '{"model":"`+arm+`","policy":"uniform","stats":{}}';; *) exit 1;; esac`,
		"Delegate exactly one task to the reviewer agent with the task tool: it reads README.txt and replies with PASS on the first line if the file says hello, otherwise CHANGES_NEEDED. Do nothing else yourself, then say done.",
		map[string]string{"README.txt": "hello\n"})

	if len(run.decisions) != 1 {
		t.Fatalf("decisions: %v", run.decisions)
	}
	d := run.decisions[0]
	action, _ := d["action"].(map[string]any)
	if d["kind"] != "route" || action["tier"] != "fixed:reviewer" || action["model"] != arm || action["fail_open"] != nil || d["classifier"] != nil {
		t.Fatalf("reviewer was not routed by its fixed arms: %v", d)
	}
	delete(run.outcomeFiles, run.decisionFile)
	if len(run.outcomeFiles) == 0 {
		t.Fatal("the reviewer child wrote no paddock.outcome of its own")
	}
	var onArm, verdict bool
	for _, o := range run.outcomes {
		if o["decision"] != d["id"] {
			t.Fatalf("outcome for another decision: %v", o)
		}
		sig := signalsOf(o)
		if m, _ := sig["model"].(string); strings.HasSuffix(m, "gemini-4-hydrogen") {
			onArm = true
		}
		if v, _ := sig["reviewer"].(string); v == "PASS" || v == "CHANGES_NEEDED" {
			if _, ok := sig["reviewed"]; !ok {
				t.Fatalf("verdict outcome without reviewed: %v", o)
			}
			verdict = true
		}
	}
	if !onArm {
		t.Fatalf("no outcome reports the reviewer child on %s: %v", arm, run.outcomes)
	}
	if !verdict {
		t.Fatalf("the reviewer's verdict never reached its own decision: %v", run.outcomes)
	}
}
