package eval

import (
	"context"
	"math"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Quentin-M/paddock/sys"
)

// ratioShells returns candidate and reference shells whose result.txt holds the given bench output.
func ratioShells(t *testing.T, candidate, reference string) (Shell, Shell) {
	t.Helper()
	c, r := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(c, "result.txt"), candidate)
	writeFile(t, filepath.Join(r, "result.txt"), reference)
	return Shell{Dir: c}, Shell{Dir: r}
}

func TestGradeRatioScoresLog2AndLatency(t *testing.T) {
	g := Grader{
		Name: "perf", Kind: "ratio", Run: "cat result.txt",
		Metrics: []RatioMetric{
			{Bench: `^BenchmarkA$`, Metric: "ops/s", Mode: "throughput", Weight: 3, re: regexp.MustCompile(`^BenchmarkA$`)},
			{Bench: `^BenchmarkB$`, Metric: "ns/op", Mode: "latency", Weight: 1, re: regexp.MustCompile(`^BenchmarkB$`)},
		},
	}
	cand, ref := ratioShells(t, "BenchmarkA 5 200 ops/s\nBenchmarkB 5 40 ns/op\n", "BenchmarkA 5 100 ops/s\nBenchmarkB 5 20 ns/op\n")
	res := GradeRatioAgainst(context.Background(), g, cand, ref)
	if !res.Pass {
		t.Fatalf("ratio grader failed: %s", res.Detail)
	}
	// 3*(log2(200/100)=1) + 1*(log2(20/40)=-1) = 2; /4 = 0.5.
	if math.Abs(res.Score-0.5) > 1e-9 {
		t.Fatalf("score = %v, want 0.5; detail=%s", res.Score, res.Detail)
	}
}

func TestGradeRatioMissingMetricFails(t *testing.T) {
	g := Grader{Name: "perf", Kind: "ratio", Run: "cat result.txt",
		Metrics: []RatioMetric{{Bench: `^BenchmarkA$`, Metric: "ops/s", Mode: "throughput", re: regexp.MustCompile(`^BenchmarkA$`)}}}
	cand, ref := ratioShells(t, "nothing\n", "BenchmarkA 5 100 ops/s\n")
	res := GradeRatioAgainst(context.Background(), g, cand, ref)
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
	if pass, score := ComputeTaskOutcome("quality", StatusDone, graders, results); !pass || score != -0.75 {
		t.Fatalf("quality pass = %v %v", pass, score)
	}
	results[0].Pass = false
	if pass, score := ComputeTaskOutcome("quality", StatusDone, graders, results); pass || score != -4 {
		t.Fatalf("quality fail = %v %v, want false -4", pass, score)
	}
	for _, st := range []string{StatusTimeout, StatusCapped, StatusError} {
		if pass, score := ComputeTaskOutcome("speed", st, graders, results); pass || score != -4 {
			t.Fatalf("speed %s = %v %v, want false -4", st, pass, score)
		}
		if pass, score := ComputeTaskOutcome("quality", st, graders, results); pass || score != -4 {
			t.Fatalf("quality %s = %v %v, want false -4", st, pass, score)
		}
	}
}

func TestGradeRatioRejectsAmbiguousBenchMatch(t *testing.T) {
	g := Grader{Name: "perf", Kind: "ratio", Run: "cat result.txt",
		Metrics: []RatioMetric{{Bench: `Benchmark`, Metric: "ops/s", Mode: "throughput", re: regexp.MustCompile(`Benchmark`)}}}
	both := "BenchmarkA 5 200 ops/s\nBenchmarkB 5 400 ops/s\n"
	cand, ref := ratioShells(t, both, both)
	res := GradeRatioAgainst(context.Background(), g, cand, ref)
	if res.Pass || !strings.Contains(res.Detail, "AMBIGUOUS") {
		t.Fatalf("ambiguous match: pass=%v detail=%s", res.Pass, res.Detail)
	}
}

func TestComputeOutcomeNonDoneIsFloorScore(t *testing.T) {
	graders := []Grader{
		{Name: "tests", Kind: "cmd", Required: true},
		{Name: "perf", Kind: "bench", Required: true},
	}
	for _, st := range []string{StatusTimeout, StatusCapped, StatusError} {
		if pass, score := ComputeOutcome(st, graders, nil); pass || score != -4 {
			t.Fatalf("%s = %v %v, want false -4", st, pass, score)
		}
	}
}

func TestGradeUsesInRunReference(t *testing.T) {
	root := t.TempDir()
	fixture := filepath.Join(root, "fixture")
	reference := filepath.Join(root, "reference")
	gradersDir := filepath.Join(root, "graders")
	writeFile(t, filepath.Join(fixture, "result.txt"), "BenchmarkA 5 100 ops/s\n")
	writeFile(t, filepath.Join(reference, "result.txt"), "BenchmarkA 5 50 ops/s\n")
	writeFile(t, filepath.Join(gradersDir, "print.sh"), "cat result.txt\n")
	wt, err := NewWorktree(fixture)
	if err != nil {
		t.Fatal(err)
	}
	defer wt.Close()
	if err := wt.Overlay(gradersDir); err != nil {
		t.Fatal(err)
	}
	task := &Task{
		Name: "ref-ratio", Lang: "bin", Scoring: "quality",
		FixtureDir: fixture, ReferenceDir: reference, GradersDir: gradersDir,
		Graders: []Grader{{
			Name: "perf", Kind: "ratio", Required: true,
			Run: "sh print.sh",
			Metrics: []RatioMetric{{
				Bench: `^BenchmarkA$`, Metric: "ops/s", re: regexp.MustCompile(`^BenchmarkA$`),
			}},
		}},
	}
	res := Grade(context.Background(), task, wt.Dir, sys.OSEnv(), nil, DiffStats{}, DiffStats{}, JudgeConfig{}, true)
	if len(res) != 1 || !res[0].Pass {
		t.Fatalf("grade result = %+v", res)
	}
	if math.Abs(res[0].Score-1) > 1e-9 {
		t.Fatalf("score = %v, want 1 (log2(200/100) from in-run reference); detail=%s", res[0].Score, res[0].Detail)
	}
}
