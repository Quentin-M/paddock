package e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/route"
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
	// directResults holds the decisions whose finished child came back in the task call itself.
	directResults map[any]bool
}

// runRoute deploys the route hot-reload loader, impl and config JSON with a fake `paddock route place`
// running pickScript, then runs omp once with prompt in a temp git repo holding files.
func runRoute(t *testing.T, routing map[string]any, pickScript, prompt string, files map[string]string, ompArgs ...string) routeRun {
	t.Helper()
	const parent = "agentgateway/claude-sonnet-5-6"
	tmp := t.TempDir()

	pick := filepath.Join(tmp, "paddock-bin")
	must(t, os.WriteFile(pick, []byte("#!/bin/sh\nIN=$(cat)\n"+pickScript+"\n"), 0o755))
	routing["intervention"], routing["classifier"], routing["floor"], routing["timeout_ms"], routing["paddock"], routing["prompt"] = "route/1", parent, 0.0, 30000, pick, route.Prompt
	if _, ok := routing["version"]; !ok {
		routing["version"] = "e2e000000001"
	}
	cfg, err := json.Marshal(routing)
	must(t, err)
	agentDir := filepath.Join(tmp, "agent")
	must(t, os.MkdirAll(filepath.Join(agentDir, "extensions"), 0o755))
	must(t, os.MkdirAll(filepath.Join(agentDir, "paddock"), 0o755))
	copyFile := func(srcName, dstRel string) {
		data, err := os.ReadFile(filepath.Join(code, "src", "agents", "omp", srcName))
		must(t, err)
		must(t, os.WriteFile(filepath.Join(agentDir, dstRel), data, 0o644))
	}
	copyFile("paddock-reload.ts", "paddock/paddock-reload.ts")
	copyFile("paddock-route.ts", "paddock/route.impl.ts")
	copyFile("paddock-route-loader.ts", "extensions/paddock-route.ts")
	must(t, os.WriteFile(filepath.Join(agentDir, "paddock", "route.json"), cfg, 0o644))
	extPath := filepath.Join(agentDir, "extensions", "paddock-route.ts")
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
	args := []string{"-p", "--wait-async", "--session-dir", sessions, "--model", parent, "--no-extensions", "-e", extPath}
	c := exec.CommandContext(ctx, "omp", append(append(args, ompArgs...), prompt)...)
	c.Dir = repo
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("omp: %v\n%s", err, out)
	}

	run := routeRun{outcomeFiles: map[string]bool{}, directResults: map[any]bool{}}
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
				if _, ok := signalsOf(data)["requests"]; ok && filepath.Dir(path) == sessions {
					run.directResults[data["decision"]] = true
				}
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
	const picked = "agentgateway/amazon-ergo-1.0"
	run := runRoute(t, map[string]any{
		"agents": []string{"task"}, "order": []string{"routine", "standard", "demanding"},
		"tiers": map[string]string{"routine": picked, "standard": picked, "demanding": picked},
	}, `echo '{"model":"`+picked+`","tier":"routine","basis":"code"}'`,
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
		if m, _ := signalsOf(o)["model"].(string); strings.Contains(m, "amazon-ergo-1.0") {
			onPicked = true
		}
	}
	if !onPicked {
		t.Fatalf("no outcome reports the child on %s: %v", picked, run.outcomes)
	}
}

func TestRouteExtensionRunsTheFixedReviewer(t *testing.T) {
	if os.Getenv("PADDOCK_E2E_OMP") != "1" {
		t.Skip("set PADDOCK_E2E_OMP=1 to run omp against a real model")
	}
	const arm = "agentgateway/amazon-ergo-1.0"
	run := runRoute(t, map[string]any{
		"agents": []string{"task"}, "order": []string{"routine"},
		"tiers": map[string]string{"routine": arm},
		"fixed": map[string]string{"reviewer": arm},
	}, `exit 1`,
		"Delegate exactly one task to the reviewer agent with the task tool: it reads README.txt and replies with PASS on the first line if the file says hello, otherwise CHANGES_NEEDED. Do nothing else yourself, then say done.",
		map[string]string{"README.txt": "hello\n"})

	if len(run.decisions) != 1 {
		t.Fatalf("decisions: %v", run.decisions)
	}
	d := run.decisions[0]
	action, _ := d["action"].(map[string]any)
	if d["kind"] != "route" || action["tier"] != "fixed:reviewer" || action["model"] != arm || action["fail_open"] != nil || d["classifier"] != nil {
		t.Fatalf("reviewer was not routed to its fixed model: %v", d)
	}
	delete(run.outcomeFiles, run.decisionFile)
	if len(run.outcomeFiles) == 0 {
		t.Fatal("the reviewer child wrote no paddock.outcome of its own")
	}
	var onArm bool
	for _, o := range run.outcomes {
		if o["decision"] != d["id"] {
			t.Fatalf("outcome for another decision: %v", o)
		}
		sig := signalsOf(o)
		if m, _ := sig["model"].(string); strings.Contains(m, "amazon-ergo-1.0") {
			onArm = true
		}
	}
	if !onArm {
		t.Fatalf("no outcome reports the reviewer child on %s: %v", arm, run.outcomes)
	}
}

func TestRouteExtensionRetriesWrongFinishedWorkOneTierUp(t *testing.T) {
	if os.Getenv("PADDOCK_E2E_OMP") != "1" {
		t.Skip("set PADDOCK_E2E_OMP=1 to run omp against a real model")
	}
	for name, async := range map[string]bool{"background job": true, "direct job": false} {
		t.Run(name, func(t *testing.T) { retriesOneTierUp(t, async) })
	}
}

func retriesOneTierUp(t *testing.T, async bool) {
	overlay := filepath.Join(t.TempDir(), "async.yml")
	must(t, os.WriteFile(overlay, fmt.Appendf(nil, "async:\n  enabled: %t\n", async), 0o644))
	const routine, standard = "agentgateway/amazon-ergo-1.0", "agentgateway/claude-sonnet-5-6"
	run := runRoute(t, map[string]any{
		"agents": []string{"task"}, "order": []string{"routine", "standard"},
		"tiers": map[string]string{"routine": routine, "standard": standard},
	}, `echo '{"model":"`+routine+`","tier":"routine","basis":"code"}'`,
		"Delegate one task named Fix to the task agent with the task tool: have it run `echo ok` with bash and yield. Wait until it has finished. "+
			"Then treat its finished work as wrong and delegate the same task once more, under the name the task tool result gave for that case. Wait for it, then say done. Do nothing else yourself.", nil, "--config", overlay)

	if len(run.decisions) != 2 {
		t.Fatalf("decisions: %v", run.decisions)
	}
	first, retry := run.decisions[0], run.decisions[1]
	links, _ := retry["links"].(map[string]any)
	action, _ := retry["action"].(map[string]any)
	if links["retry_of"] != first["id"] || action["model"] != standard || action["tier"] != "standard" {
		t.Fatalf("retry was not placed one tier up: %v", retry)
	}
	if direct := run.directResults[first["id"]]; direct == async {
		t.Fatalf("async %t, but direct result is %t", async, direct)
	}
	ranOn := map[any]string{}
	var rejectedBy []any
	for _, o := range run.outcomes {
		sig := signalsOf(o)
		if m, _ := sig["model"].(string); m != "" {
			ranOn[o["decision"]] = m
		}
		if by := sig["rejected_by"]; by != nil {
			if o["decision"] != first["id"] {
				t.Fatalf("rejected the wrong pick: %v", o)
			}
			rejectedBy = append(rejectedBy, by)
		}
	}
	if len(rejectedBy) != 1 || rejectedBy[0] != retry["id"] {
		t.Fatalf("first pick rejected by %v, want %v", rejectedBy, retry["id"])
	}
	if !strings.Contains(ranOn[first["id"]], "amazon-ergo-1.0") || !strings.Contains(ranOn[retry["id"]], "claude-sonnet-5-6") {
		t.Fatalf("children ran on %v", ranOn)
	}
}

func TestRouteExtensionRetriesAProviderFailureOnTheSameTier(t *testing.T) {
	if os.Getenv("PADDOCK_E2E_OMP") != "1" {
		t.Skip("set PADDOCK_E2E_OMP=1 to run omp against a real model")
	}
	for name, async := range map[string]bool{"background job": true, "direct job": false} {
		t.Run(name, func(t *testing.T) { retriesOutageOnSameTier(t, async) })
	}
}

func retriesOutageOnSameTier(t *testing.T, async bool) {
	const down, standard = "downgw/down", "agentgateway/claude-sonnet-5-6"
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, `{"error":{"message":"service unavailable"}}`, http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	dir := t.TempDir()
	provider, overlay := filepath.Join(dir, "down.ts"), filepath.Join(dir, "retry.yml")
	must(t, os.WriteFile(provider, fmt.Appendf(nil, `export default function (pi) {
	pi.registerProvider("downgw", { baseUrl: %q, apiKey: "test-key", api: "openai-completions", models: [{
		id: "down", name: "Down", reasoning: false, input: ["text"], cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
		contextWindow: 128000, maxTokens: 4096 }] });
}
`, srv.URL+"/v1"), 0o644))
	must(t, os.WriteFile(overlay, fmt.Appendf(nil, "async:\n  enabled: %t\nretry:\n  maxRetries: 1\n  baseDelayMs: 50\n", async), 0o644))

	run := runRoute(t, map[string]any{
		"agents": []string{"task"}, "order": []string{"routine", "standard"},
		"tiers": map[string]string{"routine": down, "standard": standard},
	}, `echo '{"model":"`+down+`","tier":"routine","basis":"code"}'`,
		"Delegate one task named Fix to the task agent with the task tool: have it run `echo ok` with bash and yield. Wait for its result. "+
			"If it failed, delegate the same task exactly once more, under the retry name you were given for that failure, and wait for it. Then say done, whatever happened. Do nothing else yourself.",
		nil, "-e", provider, "--config", overlay)

	if hits.Load() == 0 {
		t.Fatal("no child reached the failing provider")
	}
	if len(run.decisions) != 2 {
		t.Fatalf("%d decisions, want the first try and one retry: %v", len(run.decisions), run.decisions)
	}
	first, retry := run.decisions[0], run.decisions[1]
	links, _ := retry["links"].(map[string]any)
	action, _ := retry["action"].(map[string]any)
	if links["retry_of"] != first["id"] || action["tier"] != "routine" || action["model"] != down {
		t.Fatalf("a retry after an outage was placed at %v, links %v", action, links)
	}
	failed := map[any]bool{}
	for _, o := range run.outcomes {
		sig := signalsOf(o)
		if sig["rejected_by"] != nil {
			t.Fatalf("an outage rejected the pick: %v", o)
		}
		if code, _ := sig["exit_code"].(float64); code != 0 {
			failed[o["decision"]] = true
		}
	}
	if !failed[first["id"]] || !failed[retry["id"]] {
		t.Fatalf("outcomes %v, want both tries failed", run.outcomes)
	}
}

func TestRouteExtensionHotReloadsLiveSession(t *testing.T) {
	if os.Getenv("PADDOCK_E2E_OMP") != "1" {
		t.Skip("set PADDOCK_E2E_OMP=1 to run omp against a real model")
	}
	const parent = "agentgateway/gemini-4-hydrogen"
	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, "agent")
	must(t, os.MkdirAll(filepath.Join(agentDir, "extensions"), 0o755))
	must(t, os.MkdirAll(filepath.Join(agentDir, "paddock"), 0o755))

	readSrc := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(code, "src", "agents", "omp", name))
		must(t, err)
		return b
	}
	guardSrc := readSrc("paddock-guard.ts")
	must(t, os.WriteFile(filepath.Join(agentDir, "paddock", "paddock-reload.ts"), readSrc("paddock-reload.ts"), 0o644))
	must(t, os.WriteFile(filepath.Join(agentDir, "paddock", "guard.impl.ts"), guardSrc, 0o644))
	must(t, os.WriteFile(filepath.Join(agentDir, "extensions", "paddock-guard.ts"), readSrc("paddock-guard-loader.ts"), 0o644))

	writeGuardCfg := func(ver string) {
		cfg := map[string]any{
			"block": map[string]any{"intervention": "guard.block/1", "version": ver, "enabled": true},
			"brief": map[string]any{"intervention": "guard.brief/1", "version": ver, "agents": []string{"sonic"}},
		}
		b, err := json.Marshal(cfg)
		must(t, err)
		tmpCfg := filepath.Join(agentDir, "paddock", "guard.json.tmp")
		must(t, os.WriteFile(tmpCfg, b, 0o644))
		must(t, os.Rename(tmpCfg, filepath.Join(agentDir, "paddock", "guard.json")))
	}
	writeGuardCfg("111111111111")

	repo := filepath.Join(tmp, "repo")
	must(t, os.MkdirAll(repo, 0o755))
	must(t, os.WriteFile(filepath.Join(repo, "a.txt"), []byte("alpha\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(repo, "b.txt"), []byte("beta\n"), 0o644))
	for _, argv := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"}} {
		c := exec.Command("git", argv...)
		c.Dir = repo
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", argv, err, out)
		}
	}

	// Watch for the session's midpoint trigger file and atomically swap guard.impl.ts + guard.json.
	trigger := filepath.Join(repo, "trigger")
	reloaded := make(chan struct{})
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if _, err := os.Stat(trigger); err == nil {
					v2 := strings.Replace(string(guardSrc), "Use the read tool, not bash:", "HotReloadV2 read tool:", 1)
					tmpImpl := filepath.Join(agentDir, "paddock", "guard.impl.ts.tmp")
					must(t, os.WriteFile(tmpImpl, []byte(v2), 0o644))
					must(t, os.Rename(tmpImpl, filepath.Join(agentDir, "paddock", "guard.impl.ts")))
					writeGuardCfg("222222222222")
					close(reloaded)
					return
				}
			}
		}
	}()

	sessions := filepath.Join(tmp, "sessions")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	extPath := filepath.Join(agentDir, "extensions", "paddock-guard.ts")
	prompt := "This is a test of the bash guard extension. Execute these exact three bash tool calls one at a time, in order, without calling the read tool even if a call is blocked:\n" +
		"1. `cat a.txt`\n" +
		"2. `touch trigger && sleep 3`\n" +
		"3. `cat b.txt`\n" +
		"After attempting all three bash calls, reply with the single word done."
	c := exec.CommandContext(ctx, "omp", "-p", "--session-dir", sessions, "--model", parent, "--no-extensions", "-e", extPath, prompt)
	c.Dir = repo
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("omp: %v\n%s", err, out)
	}

	select {
	case <-reloaded:
	default:
		t.Fatal("trigger file was never created during the omp session")
	}

	var decisions []map[string]any
	var outcomes []map[string]any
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
				decisions = append(decisions, data)
			case "paddock.outcome":
				outcomes = append(outcomes, data)
			}
		}
		return sc.Err()
	}))

	if len(decisions) < 2 {
		t.Fatalf("expected at least 2 guard decisions (before & after hot reload), got %d: %v", len(decisions), decisions)
	}
	first, last := decisions[0], decisions[len(decisions)-1]
	firstReason, _ := first["action"].(map[string]any)["reason"].(string)
	lastReason, _ := last["action"].(map[string]any)["reason"].(string)
	if first["version"] != "111111111111" || !strings.HasPrefix(firstReason, "Use the read tool, not bash:") {
		t.Fatalf("first decision did not run v1: %v", first)
	}
	if last["version"] != "222222222222" || !strings.HasPrefix(lastReason, "HotReloadV2 read tool:") {
		t.Fatalf("last decision did not hot-reload v2: %v", last)
	}
	if len(outcomes) == 0 || outcomes[0]["decision"] != first["id"] {
		t.Fatalf("v1 decision did not receive its outcome across the reload: outcomes=%v first=%v", outcomes, first)
	}
	t.Logf("live hot-reload verified: decision1=(version=%v, reason=%q) -> decision2=(version=%v, reason=%q), outcomes=%d",
		first["version"], firstReason, last["version"], lastReason, len(outcomes))
}
