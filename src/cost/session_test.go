package cost

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSessionSpend(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	lines := []string{
		js(m{"type": "session", "id": "s1", "timestamp": "2026-12-14T10:00:00.000Z"}),
		js(m{
			"type": "message", "id": "m1", "timestamp": "2026-12-14T10:00:01.000Z",
			"message": m{
				"role": "assistant", "provider": "agentgateway", "model": "gemini-4-neon",
				"duration": 10000.0, "ttft": 2000.0,
				"usage": ompUsageOf(1000, 800, 5000, 0, 0, m{"input": 0.003, "output": 0.012, "cacheRead": 0.00075, "total": 0.01575}),
			},
		}),
		js(m{
			"type": "message", "id": "m2", "timestamp": "2026-12-14T10:00:05.000Z",
			"message": m{
				"role": "assistant", "provider": "agentgateway", "model": "gemini-4-neon",
				"duration": 2000.0, "ttft": 1000.0,
				"usage": ompUsageOf(2000, 200, 10000, 0, 0, m{"input": 0.006, "output": 0.003, "cacheRead": 0.0015, "total": 0.0105}),
			},
		}),
		js(m{
			"type": "message", "id": "m3", "timestamp": "2026-12-14T10:00:08.000Z",
			"message": m{
				"role": "assistant", "provider": "agentgateway", "model": "gemini-4-neon",
				"duration": 600.0, "ttft": 500.0,
				"usage": ompUsageOf(500, 20, 1000, 0, 0, m{"total": 0}),
			},
		}),
		`{"type":"message","id":"partial"`,
	}
	must(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o644))

	sp, err := SessionSpend(path)
	must(t, err)

	wantUSD := 0.01575 + 0.0105 + 0.00195
	approx(t, "USD", sp.USD, wantUSD)
	if sp.Requests != 3 {
		t.Errorf("Requests = %d, want 3", sp.Requests)
	}
	if sp.Input != 3500 || sp.Output != 1020 || sp.CacheRead != 16000 {
		t.Errorf("tokens = (%d, %d, %d), want (3500, 1020, 16000)", sp.Input, sp.Output, sp.CacheRead)
	}
	if !slices.Equal(sp.Models, []string{"agentgateway/gemini-4-neon"}) {
		t.Errorf("Models = %v, want [agentgateway/gemini-4-neon]", sp.Models)
	}
	if sp.DecodeTPS == nil {
		t.Fatal("DecodeTPS = nil, want 120")
	}
	approx(t, "DecodeTPS", *sp.DecodeTPS, 120)
}

func TestSessionSpendNoTimedDecodeAndDedup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	lines := []string{
		ompAssistant("a1", "2026-12-14T10:00:01.000Z", "claude-opus-5-5",
			ompUsageOf(10, 20, 100, 0, 0, m{"total": 0.10})),
		ompAssistant("a1", "2026-12-14T10:00:01.000Z", "claude-opus-5-5",
			ompUsageOf(10, 40, 100, 0, 0, m{"total": 0.25})),
		js(m{"type": "model_usage", "id": "u1", "timestamp": "2026-12-14T10:00:02.000Z",
			"provider": "agentgateway", "model": "gemini-4-hydrogen",
			"usage": ompUsageOf(50, 10, 0, 0, 0, m{"total": 0.05})}),
	}
	must(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644))

	sp, err := SessionSpend(path)
	must(t, err)
	approx(t, "USD", sp.USD, 0.30)
	if sp.Requests != 2 || sp.Output != 50 {
		t.Errorf("Requests=%d Output=%d, want 2, 50", sp.Requests, sp.Output)
	}
	if sp.DecodeTPS != nil {
		t.Errorf("DecodeTPS = %v, want nil", *sp.DecodeTPS)
	}
	if !slices.Equal(sp.Models, []string{"agentgateway/gemini-4-hydrogen", "claude-opus-5-5"}) {
		t.Errorf("Models = %v", sp.Models)
	}
}
