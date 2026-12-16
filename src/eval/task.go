// Package eval loads engineering evaluation tasks, runs headless omp trials in isolated worktrees,
// grades outcomes with code and rubric graders, and writes contract result artifacts.
package eval

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Quentin-M/paddock/sys"
	"gopkg.in/yaml.v3"
)

// Task is one evaluation task loaded from evals/<name>/task.yaml.
type Task struct {
	Name               string            `yaml:"name"`
	Suite              string            `yaml:"suite"`
	Tier               string            `yaml:"tier"`
	Lang               string            `yaml:"lang"`
	Timeout            time.Duration     `yaml:"timeout"`
	MaxUSD             float64           `yaml:"max_usd"`
	Env                map[string]string `yaml:"env"`
	GraderCache        *GraderCache      `yaml:"grader_cache"`
	ReferenceFromCache string            `yaml:"reference_from_cache"`
	Prompt             string            `yaml:"prompt"`
	Scoring            string            `yaml:"scoring"`
	Graders            []Grader          `yaml:"graders"`

	Dir          string `yaml:"-"`
	FixtureDir   string `yaml:"-"`
	ReferenceDir string `yaml:"-"`
	GradersDir   string `yaml:"-"`
	Version      string `yaml:"-"`
}

// GraderCache is a host directory copied into the grader cache only after the trial ends.
type GraderCache struct {
	Env     string   `yaml:"env"`
	Default string   `yaml:"default"`
	Include []string `yaml:"include"`
}

// Grader is one outcome check declared in task.yaml.
type Grader struct {
	Name     string        `yaml:"name"`
	Kind     string        `yaml:"kind"`
	Run      string        `yaml:"run"`
	Budgets  []Budget      `yaml:"budgets"`
	Metrics  []RatioMetric `yaml:"metrics"`
	Rubric   string        `yaml:"rubric"`
	Required bool          `yaml:"required"`
	Weight   float64       `yaml:"weight"`
}

// RatioMetric scores one benchmark metric as log2(candidate / reference), or
// log2(reference / candidate) for latency (smaller is better).
type RatioMetric struct {
	Bench     string  `yaml:"bench"`
	Metric    string  `yaml:"metric"`
	Mode      string  `yaml:"mode"`
	Reference float64 `yaml:"reference"`
	Weight    float64 `yaml:"weight"`

	re *regexp.Regexp `yaml:"-"`
}

// EffectiveWeight is Weight when positive, else the default weight of 1.
func (g Grader) EffectiveWeight() float64 {
	if g.Weight <= 0 {
		return 1
	}
	return g.Weight
}

// Budget sets max and/or min metric bounds on benchmark lines matching Bench.
type Budget struct {
	Bench string             `yaml:"bench"`
	Max   map[string]float64 `yaml:"max"`
	Min   map[string]float64 `yaml:"min"`

	re *regexp.Regexp `yaml:"-"`
}

// LoadTask parses and validates evals/<name>/task.yaml and computes its task_version hash.
func LoadTask(dir string) (*Task, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("eval task %s: %w", dir, err)
	}
	yamlPath := filepath.Join(abs, "task.yaml")
	raw, err := os.ReadFile(yamlPath)
	if err != nil {
		return nil, fmt.Errorf("eval task %s: %w", abs, err)
	}
	var t Task
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("eval task %s: %w", yamlPath, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("eval task %s: unexpected extra YAML document", yamlPath)
	}

	base := filepath.Base(abs)
	if t.Name == "" {
		return nil, fmt.Errorf("eval task %s: name is required", yamlPath)
	}
	if t.Name != base {
		return nil, fmt.Errorf("eval task %s: name %q must match directory %q", yamlPath, t.Name, base)
	}
	if t.Suite != "regression" && t.Suite != "capability" {
		return nil, fmt.Errorf("eval task %s: suite %q must be regression or capability", t.Name, t.Suite)
	}
	if t.Tier != "routine" && t.Tier != "standard" && t.Tier != "demanding" {
		return nil, fmt.Errorf("eval task %s: tier %q must be routine, standard or demanding", t.Name, t.Tier)
	}
	if t.Lang != "go" && t.Lang != "zig" && t.Lang != "java" && t.Lang != "bin" {
		return nil, fmt.Errorf("eval task %s: lang %q must be go, zig, java or bin", t.Name, t.Lang)
	}
	if t.Timeout <= 0 {
		return nil, fmt.Errorf("eval task %s: timeout must be positive", t.Name)
	}
	if t.MaxUSD <= 0 {
		return nil, fmt.Errorf("eval task %s: max_usd must be positive", t.Name)
	}
	if strings.TrimSpace(t.Prompt) == "" {
		return nil, fmt.Errorf("eval task %s: prompt is required", t.Name)
	}
	if len(t.Graders) == 0 {
		return nil, fmt.Errorf("eval task %s: at least one grader is required", t.Name)
	}

	if t.Scoring != "" && t.Scoring != "speed" && t.Scoring != "quality" {
		return nil, fmt.Errorf("eval task %s: scoring %q: want speed or quality", t.Name, t.Scoring)
	}
	ratioGraders := 0
	benchGraders := 0
	seen := map[string]bool{}
	for i := range t.Graders {
		g := &t.Graders[i]
		if g.Name == "" {
			return nil, fmt.Errorf("eval task %s: grader[%d]: name is required", t.Name, i)
		}
		if seen[g.Name] {
			return nil, fmt.Errorf("eval task %s: duplicate grader name %q", t.Name, g.Name)
		}
		seen[g.Name] = true
		if g.Weight < 0 {
			return nil, fmt.Errorf("eval task %s: grader %q: weight must be non-negative", t.Name, g.Name)
		}
		switch g.Kind {
		case "cmd":
			if strings.TrimSpace(g.Run) == "" {
				return nil, fmt.Errorf("eval task %s: grader %q: cmd requires run", t.Name, g.Name)
			}
			if len(g.Budgets) > 0 || len(g.Metrics) > 0 || g.Rubric != "" {
				return nil, fmt.Errorf("eval task %s: grader %q: cmd forbids budgets, metrics and rubric", t.Name, g.Name)
			}
		case "bench":
			benchGraders++
			if strings.TrimSpace(g.Run) == "" {
				return nil, fmt.Errorf("eval task %s: grader %q: bench requires run", t.Name, g.Name)
			}
			if len(g.Budgets) == 0 {
				return nil, fmt.Errorf("eval task %s: grader %q: bench requires budgets", t.Name, g.Name)
			}
			if g.Rubric != "" || len(g.Metrics) > 0 {
				return nil, fmt.Errorf("eval task %s: grader %q: bench forbids metrics and rubric", t.Name, g.Name)
			}
			for j := range g.Budgets {
				b := &g.Budgets[j]
				if b.Bench == "" {
					return nil, fmt.Errorf("eval task %s: grader %q: budget[%d]: bench regexp is required", t.Name, g.Name, j)
				}
				re, err := regexp.Compile(b.Bench)
				if err != nil {
					return nil, fmt.Errorf("eval task %s: grader %q: budget[%d]: bench regexp %q: %w", t.Name, g.Name, j, b.Bench, err)
				}
				b.re = re
				if len(b.Max) == 0 && len(b.Min) == 0 {
					return nil, fmt.Errorf("eval task %s: grader %q: budget[%d]: at least one max or min bound is required", t.Name, g.Name, j)
				}
			}
		case "ratio":
			if strings.TrimSpace(g.Run) == "" {
				return nil, fmt.Errorf("eval task %s: grader %q: ratio requires run", t.Name, g.Name)
			}
			if len(g.Budgets) > 0 || g.Rubric != "" {
				return nil, fmt.Errorf("eval task %s: grader %q: ratio forbids budgets and rubric", t.Name, g.Name)
			}
			if len(g.Metrics) == 0 {
				return nil, fmt.Errorf("eval task %s: grader %q: ratio requires metrics", t.Name, g.Name)
			}
			ratioGraders++
			for j := range g.Metrics {
				m := &g.Metrics[j]
				if m.Bench == "" || m.Metric == "" || m.Reference <= 0 {
					return nil, fmt.Errorf("eval task %s: grader %q: metric[%d]: bench, metric and positive reference are required", t.Name, g.Name, j)
				}
				if m.Mode == "" {
					m.Mode = "throughput"
				}
				if m.Mode != "throughput" && m.Mode != "latency" {
					return nil, fmt.Errorf("eval task %s: grader %q: metric[%d]: mode %q", t.Name, g.Name, j, m.Mode)
				}
				re, err := regexp.Compile(m.Bench)
				if err != nil {
					return nil, fmt.Errorf("eval task %s: grader %q: metric[%d]: bench regexp %q: %w", t.Name, g.Name, j, m.Bench, err)
				}
				m.re = re
				if m.Weight < 0 {
					return nil, fmt.Errorf("eval task %s: grader %q: metric[%d]: negative weight", t.Name, g.Name, j)
				}
			}
		case "judge":
			if strings.TrimSpace(g.Rubric) == "" {
				return nil, fmt.Errorf("eval task %s: grader %q: judge requires rubric", t.Name, g.Name)
			}
			if g.Run != "" || len(g.Budgets) > 0 || len(g.Metrics) > 0 {
				return nil, fmt.Errorf("eval task %s: grader %q: judge forbids run, budgets and metrics", t.Name, g.Name)
			}
		default:
			return nil, fmt.Errorf("eval task %s: grader %q: unknown kind %q", t.Name, g.Name, g.Kind)
		}
	}
	if (t.Scoring == "speed" || t.Scoring == "quality") && ratioGraders+benchGraders != 1 {
		return nil, fmt.Errorf("eval task %s: scoring %s requires exactly one ratio or bench grader", t.Name, t.Scoring)
	}
	if t.Scoring != "speed" && t.Scoring != "quality" && ratioGraders > 0 {
		return nil, fmt.Errorf("eval task %s: ratio grader requires scoring: speed or quality", t.Name)
	}
	if t.GraderCache != nil {
		if strings.TrimSpace(t.GraderCache.Env) == "" {
			return nil, fmt.Errorf("eval task %s: grader_cache.env is required", t.Name)
		}
		for _, inc := range t.GraderCache.Include {
			if err := checkRelPath(inc); err != nil {
				return nil, fmt.Errorf("eval task %s: grader_cache.include %q: %w", t.Name, inc, err)
			}
		}
	}
	if t.ReferenceFromCache != "" {
		if t.GraderCache == nil {
			return nil, fmt.Errorf("eval task %s: reference_from_cache requires grader_cache", t.Name)
		}
		if err := checkRelPath(t.ReferenceFromCache); err != nil {
			return nil, fmt.Errorf("eval task %s: reference_from_cache %q: %w", t.Name, t.ReferenceFromCache, err)
		}
	}

	t.Dir = abs
	t.FixtureDir = filepath.Join(abs, "fixture")
	t.ReferenceDir = filepath.Join(abs, "reference")
	t.GradersDir = filepath.Join(abs, "graders")
	for _, sub := range []struct {
		label, path string
	}{
		{"fixture", t.FixtureDir},
		{"reference", t.ReferenceDir},
		{"graders", t.GradersDir},
	} {
		st, err := os.Stat(sub.path)
		if err != nil || !st.IsDir() {
			return nil, fmt.Errorf("eval task %s: missing %s/ directory", t.Name, sub.label)
		}
	}
	refFiles, err := RelFiles(t.ReferenceDir)
	if err != nil {
		return nil, fmt.Errorf("eval task %s: reference/: %w", t.Name, err)
	}
	if len(refFiles) == 0 {
		return nil, fmt.Errorf("eval task %s: reference/ has no files", t.Name)
	}

	ver, err := TaskVersion(abs)
	if err != nil {
		return nil, fmt.Errorf("eval task %s: version: %w", t.Name, err)
	}
	t.Version = ver
	return &t, nil
}

func checkRelPath(p string) error {
	if p == "" {
		return errors.New("empty path")
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return errors.New("must be a slash-free relative path")
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(p)))
	if clean != p || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return errors.New("must be a clean relative path without ..")
	}
	return nil
}

// TaskVersion returns the 12-hex-character sha256 prefix over task.yaml, fixture/, reference/
// and graders/ sorted by relative path and file bytes.
func TaskVersion(dir string) (string, error) {
	paths := []string{"task.yaml"}
	for _, sub := range []string{"fixture", "reference", "graders"} {
		files, err := RelFiles(filepath.Join(dir, sub))
		if err != nil {
			return "", err
		}
		for _, f := range files {
			paths = append(paths, sub+"/"+f)
		}
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, rel := range paths {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write([]byte(strconv.Itoa(len(data))))
		h.Write([]byte{0})
		h.Write(data)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:12], nil
}

// BankDir locates the evals/ task bank under HARNESS_ROOT or the enclosing repository root.
func BankDir(env sys.Env) (string, error) {
	if r := env.Get("HARNESS_ROOT"); r != "" {
		return filepath.Join(r, "evals"), nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("eval bank: %w", err)
	}
	for dir := cwd; ; dir = filepath.Dir(dir) {
		cand := filepath.Join(dir, "evals")
		if st, err := os.Stat(cand); err == nil && st.IsDir() {
			return cand, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}
	return "", errors.New("eval bank: evals/ directory not found (set HARNESS_ROOT)")
}

// Discover loads tasks from bankDir matching pattern (optional glob or comma-separated globs)
// and suite (optional regression or capability).
func Discover(bankDir, pattern, suite string) ([]*Task, error) {
	if suite != "" && suite != "regression" && suite != "capability" {
		return nil, fmt.Errorf("eval discover: unknown suite %q (want regression or capability)", suite)
	}
	var globs []string
	for _, p := range strings.Split(pattern, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			if _, err := filepath.Match(p, ""); err != nil {
				return nil, fmt.Errorf("eval discover: bad glob %q: %w", p, err)
			}
			globs = append(globs, p)
		}
	}
	ents, err := os.ReadDir(bankDir)
	if err != nil {
		return nil, fmt.Errorf("eval discover %s: %w", bankDir, err)
	}
	var tasks []*Task
	for _, e := range ents {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(bankDir, e.Name())
		if _, err := os.Stat(filepath.Join(dir, "task.yaml")); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if len(globs) > 0 && !matchesAny(e.Name(), globs) {
			continue
		}
		t, err := LoadTask(dir)
		if err != nil {
			return nil, err
		}
		if suite != "" && t.Suite != suite {
			continue
		}
		tasks = append(tasks, t)
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Name < tasks[j].Name })
	return tasks, nil
}

func matchesAny(name string, globs []string) bool {
	for _, g := range globs {
		if ok, _ := filepath.Match(g, name); ok {
			return true
		}
	}
	return false
}
