package cost

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestMeterClaudeAndOmp(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")

	m := NewMeter()
	if _, ok := m.Session("claude", ""); ok {
		t.Fatal("empty id: want ok=false")
	}
	if _, ok := m.Session("claude", "missing"); ok {
		t.Fatal("missing session: want ok=false")
	}

	// Claude: main transcript with two lines repeating one message id (higher output wins),
	// plus a subagent transcript under <id>/subagents/.
	claudeID := "sess-claude-1"
	claudeProj := filepath.Join(home, ".claude", "projects", "-tmp-repo")
	claudeSubDir := filepath.Join(claudeProj, claudeID, "subagents")
	if err := os.MkdirAll(claudeSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeMain := filepath.Join(claudeProj, claudeID+".jsonl")
	claudeMainLines := "" +
		`{"type":"user","timestamp":"2026-04-01T10:00:00Z","message":{"role":"user","content":"hi"}}` + "\n" +
		`{"type":"assistant","timestamp":"2026-04-01T10:00:01Z","message":{"id":"msg_1","model":"claude-sonnet-5-5","usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":200,"cache_creation":{"ephemeral_5m_input_tokens":50,"ephemeral_1h_input_tokens":25}}}}` + "\n" +
		`{"type":"assistant","timestamp":"2026-04-01T10:00:02Z","message":{"id":"msg_1","model":"claude-sonnet-5-5","usage":{"input_tokens":100,"output_tokens":40,"cache_read_input_tokens":200,"cache_creation":{"ephemeral_5m_input_tokens":50,"ephemeral_1h_input_tokens":25}}}}` + "\n"
	if err := os.WriteFile(claudeMain, []byte(claudeMainLines), 0o600); err != nil {
		t.Fatal(err)
	}
	claudeSub := filepath.Join(claudeSubDir, "agent-1.jsonl")
	claudeSubLines := `{"type":"assistant","timestamp":"2026-04-01T10:00:05Z","message":{"id":"msg_sub","model":"claude-haiku-5-5","usage":{"input_tokens":50,"output_tokens":20,"cache_read_input_tokens":10,"cache_creation_input_tokens":5}}}` + "\n"
	if err := os.WriteFile(claudeSub, []byte(claudeSubLines), 0o600); err != nil {
		t.Fatal(err)
	}

	got, ok := m.Session("claude", claudeID)
	if !ok {
		t.Fatal("claude session: want ok=true")
	}
	// sonnet 200+400+20+125+100, haiku 5+10+0.1+0.625: µ$ at the list prices.
	const wantUSD = 0.000860725
	if got.Input != 150 || got.Output != 60 || got.CacheRead != 210 || got.CacheWrite != 80 || got.Calls != 2 || got.Model != "claude-haiku-5-5" {
		t.Fatalf("claude usage = %+v", got)
	}
	if math.Abs(got.USD-wantUSD) > 1e-9 {
		t.Fatalf("claude USD = %.9f, want %.9f", got.USD, wantUSD)
	}

	// Append one complete line and one partial line (no trailing \n); only the complete line counts.
	f, err := os.OpenFile(claudeMain, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	appendData := `{"type":"assistant","timestamp":"2026-04-01T10:00:10Z","message":{"id":"msg_2","model":"claude-opus-5-5","usage":{"input_tokens":20,"output_tokens":30}}}` + "\n" +
		`{"type":"assistant","timestamp":"2026-04-01T10:00:11Z","message":{"id":"msg_partial","model":"claude-opus-5-5","usage":{"input_tokens":999,"output_tokens":999}}}`
	if _, err := f.WriteString(appendData); err != nil {
		t.Fatal(err)
	}
	f.Close()

	got2, ok := m.Session("claude", claudeID)
	if !ok {
		t.Fatal("claude session after append: want ok=true")
	}
	const wantUSD2 = wantUSD + 0.00068 // opus 20 in, 30 out
	if got2.Input != 170 || got2.Output != 90 || got2.CacheRead != 210 || got2.CacheWrite != 80 || got2.Calls != 3 || got2.Model != "claude-opus-5-5" {
		t.Fatalf("claude usage after append = %+v", got2)
	}
	if math.Abs(got2.USD-wantUSD2) > 1e-9 {
		t.Fatalf("claude USD after append = %.9f, want %.9f", got2.USD, wantUSD2)
	}

	// Complete the partial line with a newline and verify it is picked up next.
	f, err = os.OpenFile(claudeMain, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	got3, ok := m.Session("claude", claudeID)
	if !ok || got3.Calls != 4 || got3.Input != 1169 || got3.Output != 1089 {
		t.Fatalf("claude usage after finishing partial line = %+v (ok=%v)", got3, ok)
	}

	// omp: assistant message with explicit cost + a model_usage line.
	ompID := "0b9e1c3a-5d2f-4e6a-8c71-2f4d9a6b3e10"
	ompDir := filepath.Join(home, ".omp", "agent", "sessions", "--tmp-repo--")
	if err := os.MkdirAll(ompDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ompMain := filepath.Join(ompDir, "2026-04-01T10-00-00Z_"+ompID+".jsonl")
	ompLines := "" +
		`{"type":"message","id":"e1","timestamp":"2026-04-01T10:00:01Z","message":{"role":"assistant","provider":"anthropic","model":"claude-sonnet-5-5","usage":{"input":300,"output":50,"cacheRead":1000,"cacheWrite":100,"cost":{"input":0.001,"output":0.002,"cacheRead":0.0003,"cacheWrite":0.0004,"total":0.0037}}}}` + "\n" +
		`{"type":"model_usage","id":"e2","timestamp":"2026-04-01T10:00:05Z","provider":"openai","model":"gpt-5.4","usage":{"input":40,"output":15,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.0013}}}` + "\n"
	if err := os.WriteFile(ompMain, []byte(ompLines), 0o600); err != nil {
		t.Fatal(err)
	}

	gotOmp, ok := m.Session("omp", ompID)
	if !ok {
		t.Fatal("omp session: want ok=true")
	}
	if gotOmp.Input != 340 || gotOmp.Output != 65 || gotOmp.CacheRead != 1000 || gotOmp.CacheWrite != 100 || gotOmp.Calls != 2 || gotOmp.Model != "openai/gpt-5.4" {
		t.Fatalf("omp usage = %+v", gotOmp)
	}
	if math.Abs(gotOmp.USD-0.005) > 1e-9 {
		t.Fatalf("omp USD = %.9f, want 0.005", gotOmp.USD)
	}
}
