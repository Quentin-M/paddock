package eval

import (
	"math"
	"strings"
	"testing"
)

func TestParseBenchOutputAndEvalBench(t *testing.T) {
	raw := `goos: darwin
goarch: arm64
pkg: example/ring
BenchmarkPushPop-18                  50000000   45.2 ns/op   0 B/op   0 allocs/op
BenchmarkPushPop-18                  50000000   31.5 ns/op   0 B/op   0 allocs/op
BenchmarkMixed/threads=1000-18       10000000   90.0 ns/op   1.5e7 ops/s
BenchmarkMixed/threads=1000-18       10000000   80.0 ns/op   2.4e7 ops/s
BenchmarkZigNoSuffix                 20000      12.0 ns/op   4.0e6 ops/s
PASS
ok  	example/ring	2.345s
`
	samples := ParseBenchOutput(raw)
	if len(samples) != 5 {
		t.Fatalf("parsed %d samples, want 5: %+v", len(samples), samples)
	}
	if samples[0].Name != "BenchmarkPushPop" || samples[2].Name != "BenchmarkMixed/threads=1000" || samples[4].Name != "BenchmarkZigNoSuffix" {
		t.Fatalf("names = %q, %q, %q", samples[0].Name, samples[2].Name, samples[4].Name)
	}

	budgets := []Budget{
		{Bench: `^BenchmarkPushPop$`, Max: map[string]float64{"ns/op": 40, "allocs/op": 0, "B/op": 0}},
		{Bench: `^BenchmarkMixed/threads=1000$`, Min: map[string]float64{"ops/s": 2e7}},
		{Bench: `^BenchmarkZigNoSuffix$`, Min: map[string]float64{"ops/s": 3e6}},
	}
	pass, score, summary := EvalBench(budgets, samples)
	if !pass || math.Abs(score-1.0) > 1e-9 {
		t.Fatalf("EvalBench pass=%v score=%v want true, 1.0\n%s", pass, score, summary)
	}

	budgetsFail := []Budget{
		{Bench: `^BenchmarkPushPop$`, Max: map[string]float64{"ns/op": 20, "allocs/op": 0, "B/op": 0}},
		{Bench: `^BenchmarkMixed/threads=1000$`, Min: map[string]float64{"ops/s": 2e7}},
		{Bench: `^BenchmarkMissing$`, Max: map[string]float64{"ns/op": 50}},
	}
	pass, score, summary = EvalBench(budgetsFail, samples)
	if pass {
		t.Fatalf("expected fail, got pass:\n%s", summary)
	}
	if math.Abs(score-1.0/3) > 1e-9 {
		t.Fatalf("score = %v, want 1/3\n%s", score, summary)
	}
	if !strings.Contains(summary, "missing benchmark") || !strings.Contains(summary, "ns/op=31.5 > 20") {
		t.Fatalf("unexpected summary:\n%s", summary)
	}
}
