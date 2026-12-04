package agents

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/fsx"
	"github.com/Quentin-M/paddock/memory"
)

func TestOmpMemoryWiring(t *testing.T) {
	ctx := fixture(t, gateway())
	mcp := filepath.Join(OmpAgentDir(ctx.State), "mcp.json")
	write(t, mcp, `{"mcpServers": {"mine": {"type": "stdio", "command": "mine"}}}`, 0o644)
	write(t, filepath.Join(OmpAgentDir(ctx.State), "config.yml"), "sharpshooter:\n  enabled: true\n  model: x\n", 0o644)
	if err := (omp{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	cfg, err := fsx.ReadYAML(filepath.Join(OmpAgentDir(ctx.State), "config.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if sh := cfg["sharpshooter"].(map[string]any); sh["enabled"] != false || sh["model"] != "x" {
		t.Errorf("sharpshooter = %v, want it off and its other settings kept", sh)
	}
	var m struct {
		MCPServers map[string]map[string]any `json:"mcpServers"`
	}
	b, _ := os.ReadFile(mcp)
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if m.MCPServers["mine"]["command"] != "mine" || m.MCPServers["memory"]["command"] != ctx.Self() {
		t.Errorf("mcp.json = %s, want the user's server kept and memory added", b)
	}
	ext, err := os.ReadFile(filepath.Join(OmpAgentDir(ctx.State), ompMemoryExt))
	if err != nil {
		t.Fatal(err)
	}
	self, _ := json.Marshal(ctx.Self())
	if !strings.Contains(string(ext), "const PADDOCK = "+string(self)+";") || !strings.Contains(string(ext), `"before_agent_start"`) {
		t.Errorf("extension does not call this paddock:\n%s", ext)
	}
}

// pruned archives one session file and deletes it, as an idle prune would.
func pruned(t *testing.T, ctx *Ctx, rel, body string) {
	t.Helper()
	p := filepath.Join(ctx.State, rel)
	write(t, p, body, 0o644)
	old := time.Now().Add(-memory.Idle - time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	a, err := memory.OpenArchive(ctx.State, false)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	c := context.Background()
	if _, err := a.Sync(c); err != nil {
		t.Fatal(err)
	}
	if st, err := a.Prune(c, memory.Idle, false, nil); err != nil || st.Sessions != 1 {
		t.Fatalf("prune %+v %v", st, err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("%s still on disk", rel)
	}
}

func TestResumeBringsAPrunedSessionBack(t *testing.T) {
	for _, c := range []struct {
		name string
		d    Driver
		rel  string
		args []string
	}{
		{"claude", claude{}, "claude/projects/-w-gg/0b1c2d3e-0000-4000-8000-000000000001.jsonl", []string{"--resume", "0b1c2d3e"}},
		{"codex", codex{}, "codex/sessions/2026/11/10/rollout-2026-11-10T12-00-00-0199aaaa-bbbb-cccc-dddd-eeeeeeeeeeee.jsonl",
			[]string{"resume", "0199aaaa-bbbb-cccc-dddd-eeeeeeeeeeee"}},
		{"omp", omp{}, "omp/agent/sessions/--w-gg--/2026-11-03T19-55-00-768Z_01a1a2fa-b120-728e-a1d0-c5228fc0454a.jsonl",
			[]string{"--resume", "01a1a2fa"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := fixture(t, gateway())
			pruned(t, ctx, c.rel, "{\"turn\":1}\n")
			if _, err := c.d.Args(ctx, c.args); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(filepath.Join(ctx.State, c.rel))
			if err != nil || string(b) != "{\"turn\":1}\n" {
				t.Fatalf("after %v: %q %v, want the session back", c.args, b, err)
			}
		})
	}
}

func TestContinueBringsTheNewestPrunedClaudeSessionBack(t *testing.T) {
	ctx := fixture(t, gateway())
	dir := filepath.Join("claude", "projects", memory.Key(ctx.Cwd))
	pruned(t, ctx, filepath.Join(dir, "0b1c2d3e-0000-4000-8000-000000000002.jsonl"), "{\"turn\":2}\n")
	if _, err := (claude{}).Args(ctx, []string{"--continue"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ctx.State, dir, "0b1c2d3e-0000-4000-8000-000000000002.jsonl")); err != nil {
		t.Fatal("--continue did not bring the newest pruned session back")
	}
	// A newer transcript on disk wins: nothing comes back.
	ctx2 := fixture(t, gateway())
	dir2 := filepath.Join("claude", "projects", memory.Key(ctx2.Cwd))
	pruned(t, ctx2, filepath.Join(dir2, "0b1c2d3e-0000-4000-8000-000000000003.jsonl"), "{}\n")
	write(t, filepath.Join(ctx2.State, dir2, "0b1c2d3e-0000-4000-8000-000000000004.jsonl"), "{}\n", 0o644)
	if _, err := (claude{}).Args(ctx2, []string{"-c"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ctx2.State, dir2, "0b1c2d3e-0000-4000-8000-000000000003.jsonl")); err == nil {
		t.Fatal("--continue restored an older session than the one on disk")
	}
}
