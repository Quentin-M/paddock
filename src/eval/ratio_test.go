package eval

import (
	"context"
	"math"
	"regexp"
	"testing"
)

func TestGradeRatioScoresLog2AndLatency(t *testing.T) {
	re := regexp.MustCompile(`^BenchmarkA$`)
	reLat := regexp.MustCompile(`^BenchmarkB$`)
	g := Grader{
		Name: "perf", Kind: "ratio", Run: `printf 'BenchmarkA 5 10 ns/op 200 ops/s\nBenchmarkB 5 40 ns/op 0 ops/s\n'`,
		Metrics: []RatioMetric{
			{Bench: `^BenchmarkA$`, Metric: "ops/s", Reference: 100, Weight: 3, re: re},
			{Bench: `^BenchmarkB$`, Metric: "ns/op", Mode: "latency", Reference: 20, Weight: 1, re: reLat},
		},
	}
	res := GradeRatio(context.Background(), g, Shell{Dir: t.TempDir()})
	if !res.Pass {
		t.Fatalf("ratio grader failed: %s", res.Detail)
	}
	// 3*(log2(200/100)=1) + 1*(log2(20/40)=-1) = 2; /4 = 0.5.
	if math.Abs(res.Score-0.5) > 1e-9 {
		t.Fatalf("score = %v, want 0.5; detail=%s", res.Score, res.Detail)
	}
}

func TestGradeRatioMissingMetricFails(t *testing.T) {
	g := Grader{Name: "perf", Kind: "ratio", Run: `echo nothing`,
		Metrics: []RatioMetric{{Bench: `^BenchmarkA$`, Metric: "ops/s", Reference: 100, re: regexp.MustCompile(`^BenchmarkA$`)}}}
	res := GradeRatio(context.Background(), g, Shell{Dir: t.TempDir()})
	if res.Pass || res.Score != -4 {
		t.Fatalf("missing metric: pass=%v score=%v", res.Pass, res.Score)
	}
}

func TestComputeTaskOutcomeModes(t *testing.T) {
	graders := []Grader{
		{Name: "tests", Kind: "cmd", Required: true},
		{Name: "perf", Kind: "ratio", Required: true},
	}
	results := []GraderResult{
		{Name: "tests", Kind: "cmd", Pass: true, Score: 1},
		{Name: "perf", Kind: "ratio", Pass: true, Score: -0.75},
	}
	if pass, score := ComputeTaskOutcome("speed", StatusDone, graders, results); !pass || score != -0.75 {
		t.Fatalf("speed good = %v %v", pass, score)
	}
	results[0].Pass = false
	if pass, score := ComputeTaskOutcome("speed", StatusDone, graders, results); pass || score != -4 {
		t.Fatalf("speed gate fail = %v %v, want false -4", pass, score)
	}
	results[0].Pass = true
	if pass, score := ComputeTaskOutcome("gate", StatusDone, graders, results); !pass || score != 1 {
		t.Fatalf("gate pass = %v %v", pass, score)
	}
	results[0].Pass = false
	if pass, score := ComputeTaskOutcome("gate", StatusDone, graders, results); pass || score != 0 {
		t.Fatalf("gate fail = %v %v", pass, score)
	}
}
