package eval

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

var (
	benchMu     sync.Mutex
	procsSuffix = regexp.MustCompile(`-\d+$`)
)

// BenchSample is one parsed benchmark output line.
type BenchSample struct {
	Name       string
	RawName    string
	Iterations int64
	Metrics    map[string]float64
}

// ParseBenchOutput extracts Go-shaped benchmark lines from command output.
// Expected shape: BenchmarkName/sub-18   1000   123.4 ns/op   5.0e7 ops/s   0 B/op   0 allocs/op
func ParseBenchOutput(out string) []BenchSample {
	var samples []BenchSample
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || (len(fields)-2)%2 != 0 {
			continue
		}
		if !strings.HasPrefix(fields[0], "Benchmark") {
			continue
		}
		iters, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || iters <= 0 {
			continue
		}
		metrics := make(map[string]float64, (len(fields)-2)/2)
		valid := true
		for i := 2; i+1 < len(fields); i += 2 {
			v, err := strconv.ParseFloat(fields[i], 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				valid = false
				break
			}
			unit := fields[i+1]
			if unit == "" {
				valid = false
				break
			}
			metrics[unit] = v
		}
		if !valid || len(metrics) == 0 {
			continue
		}
		samples = append(samples, BenchSample{
			Name:       stripProcs(fields[0]),
			RawName:    fields[0],
			Iterations: iters,
			Metrics:    metrics,
		})
	}
	return samples
}

func stripProcs(name string) string {
	return procsSuffix.ReplaceAllString(name, "")
}

// EvalBench checks every budget against samples, taking the best value across repeats for each
// benchmark (minimum for max bounds, maximum for min bounds). A budget is met when every bound holds
// on every benchmark it matches; score is the share of budgets met, and a budget matching none fails.
func EvalBench(budgets []Budget, samples []BenchSample) (pass bool, score float64, summary string) {
	byName := map[string][]BenchSample{}
	var names []string
	for _, s := range samples {
		if _, ok := byName[s.Name]; !ok {
			names = append(names, s.Name)
		}
		byName[s.Name] = append(byName[s.Name], s)
	}
	sort.Strings(names)

	var total, met int
	var lines []string
	for _, b := range budgets {
		total++
		re := b.re
		if re == nil {
			var err error
			re, err = regexp.Compile(b.Bench)
			if err != nil {
				lines = append(lines, fmt.Sprintf("FAIL %s: invalid regexp: %v", b.Bench, err))
				continue
			}
		}
		var matched []string
		for _, n := range names {
			if re.MatchString(n) {
				matched = append(matched, n)
			}
		}
		if len(matched) == 0 {
			lines = append(lines, fmt.Sprintf("FAIL %s: missing benchmark", b.Bench))
			continue
		}
		ok := true
		for _, bound := range []struct {
			limits map[string]float64
			upper  bool
		}{{b.Max, true}, {b.Min, false}} {
			for _, unit := range sortedKeys(bound.limits) {
				limit := bound.limits[unit]
				for _, name := range matched {
					best, found := bestMetric(byName[name], unit, bound.upper)
					switch {
					case !found:
						ok = false
						lines = append(lines, fmt.Sprintf("FAIL %s %s: missing metric", name, unit))
					case bound.upper && best > limit:
						ok = false
						lines = append(lines, fmt.Sprintf("FAIL %s %s=%g > %g", name, unit, best, limit))
					case !bound.upper && best < limit:
						ok = false
						lines = append(lines, fmt.Sprintf("FAIL %s %s=%g < %g", name, unit, best, limit))
					default:
						lines = append(lines, fmt.Sprintf("PASS %s %s=%g", name, unit, best))
					}
				}
			}
		}
		if ok {
			met++
		}
	}
	if total == 0 {
		return false, 0, strings.Join(lines, "\n")
	}
	return met == total, float64(met) / float64(total), strings.Join(lines, "\n")
}

func bestMetric(samples []BenchSample, unit string, wantMin bool) (float64, bool) {
	var best float64
	found := false
	for _, s := range samples {
		v, ok := s.Metrics[unit]
		if !ok {
			continue
		}
		if !found || (wantMin && v < best) || (!wantMin && v > best) {
			best, found = v, true
		}
	}
	return best, found
}

func sortedKeys(m map[string]float64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
