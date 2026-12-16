package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Quentin-M/paddock/cost"
	"github.com/Quentin-M/paddock/memory"
)

func TestRoutePickReadsStatsFromAReadOnlyLedger(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	state := t.TempDir()
	session := memory.DiskPath("omp/agent/sessions/--w--/2026-12-09T10-00-00-000Z_01aaa.jsonl")
	if err := os.MkdirAll(filepath.Dir(session), 0o755); err != nil {
		t.Fatal(err)
	}
	entry := func(id, customType string, data map[string]any) string {
		b, _ := json.Marshal(map[string]any{"type": "custom", "customType": customType, "id": id, "timestamp": "2026-12-09T10:10:00.000Z", "data": data})
		return string(b)
	}
	decision := func(id string) string {
		return entry("c-"+id, "paddock.decision", map[string]any{"v": 1, "id": id, "kind": "route", "intervention": "route/1", "variant": "gw/a",
			"agent": map[string]any{"kind": "main"}, "input": map[string]any{}, "action": map[string]any{"model": "gw/a", "tier": "routine"}})
	}
	lines := []string{
		decision("d1"), decision("d2"),
		entry("o1", "paddock.outcome", map[string]any{"v": 1, "decision": "d1", "kind": "route",
			"signals": map[string]any{"exit_code": 0, "tests": map[string]any{"ran": true, "passed": true}}}),
	}
	if err := os.WriteFile(session, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := cost.Ingest(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(state, "cost")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })

	code, out, err := pickWith(t, `{"intervention":"route/1","tier":"routine","arms":["gw/a"],"seed":"s"}`, ledgerStats(state))
	want := `{"model":"gw/a","tier":"routine","policy":"single","stats":{"gw/a":{"n":2,"verified":1,"passed":1}}}` + "\n"
	if code != 0 || err != nil || out != want {
		t.Fatalf("code %d err %v out %q, want %q", code, err, out, want)
	}
}
