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

func TestRouteExtensionRoutesARealSubagent(t *testing.T) {
	if os.Getenv("PADDOCK_E2E_OMP") != "1" {
		t.Skip("set PADDOCK_E2E_OMP=1 to run omp against a real model")
	}
	const parent, picked = "agentgateway/gemini-4-hydrogen", "agentgateway/gemini-4-neon"
	tmp := t.TempDir()

	pick := filepath.Join(tmp, "paddock")
	must(t, os.WriteFile(pick, []byte("#!/bin/sh\ncat >/dev/null\necho '{\"model\":\""+picked+"\",\"policy\":\"single\",\"stats\":{}}'\n"), 0o755))
	routing, err := json.Marshal(map[string]any{
		"intervention": "route/1", "agents": []string{"task"}, "classifier": parent, "floor": 0.0, "timeout_ms": 30000,
		"order": []string{"routine", "standard", "demanding"},
		"tiers": map[string][]string{"routine": {picked}, "standard": {picked}, "demanding": {picked}},
	})
	must(t, err)
	src, err := os.ReadFile(filepath.Join(code, "src", "agents", "omp", "paddock-route.ts"))
	must(t, err)
	self, _ := json.Marshal(pick)
	ext := strings.Replace(strings.Replace(string(src), "__PADDOCK__", string(self), 1), "__ROUTING__", string(routing), 1)
	extPath := filepath.Join(tmp, "paddock-route.ts")
	must(t, os.WriteFile(extPath, []byte(ext), 0o644))

	repo := filepath.Join(tmp, "repo")
	must(t, os.MkdirAll(repo, 0o755))
	for _, argv := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"}} {
		c := exec.Command("git", argv...)
		c.Dir = repo
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", argv, err, out)
		}
	}

	sessions := filepath.Join(tmp, "sessions")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, "omp", "-p", "--wait-async", "--session-dir", sessions, "--model", parent, "--no-extensions", "-e", extPath,
		"Delegate exactly one task to the task agent with the task tool: have it run `echo ok` with bash and yield. Do nothing else yourself, then say done.")
	c.Dir = repo
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("omp: %v\n%s", err, out)
	}

	var decisions, outcomes []map[string]any
	var decisionFile string
	outcomeFiles := map[string]bool{}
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
				decisionFile = path
			case "paddock.outcome":
				outcomes = append(outcomes, data)
				outcomeFiles[path] = true
			}
		}
		return sc.Err()
	}))

	if len(decisions) != 1 || decisions[0]["kind"] != "route" {
		t.Fatalf("decisions: %v", decisions)
	}
	action, _ := decisions[0]["action"].(map[string]any)
	if action["model"] != picked || action["fail_open"] != nil {
		t.Fatalf("decision did not route: %v", decisions[0])
	}
	if len(outcomes) == 0 {
		t.Fatal("no paddock.outcome entry")
	}
	delete(outcomeFiles, decisionFile)
	if len(outcomeFiles) == 0 {
		t.Fatal("the child session wrote no paddock.outcome of its own")
	}
	var onPicked bool
	for _, o := range outcomes {
		if o["decision"] != decisions[0]["id"] {
			t.Fatalf("outcome for another decision: %v", o)
		}
		sig, _ := o["signals"].(map[string]any)
		if m, _ := sig["model"].(string); strings.HasSuffix(m, "gemini-4-neon") {
			onPicked = true
		}
	}
	if !onPicked {
		t.Fatalf("no outcome reports the child on %s: %v", picked, outcomes)
	}
}
