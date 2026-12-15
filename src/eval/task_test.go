package eval

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func makeSampleTask(t *testing.T, bank, name string) string {
	t.Helper()
	dir := filepath.Join(bank, name)
	writeFile(t, filepath.Join(dir, "task.yaml"), `name: `+name+`
suite: regression
tier: standard
lang: go
timeout: 5m
max_usd: 2.5
env:
  FOO: bar
prompt: |
  Implement Add(a, b int) int in add.go.
graders:
  - name: tests
    kind: cmd
    run: go test -count=1 ./...
    required: true
  - name: perf
    kind: bench
    run: go test -run '^$' -bench . -benchmem -count=2 ./...
    budgets:
      - bench: ^BenchmarkAdd$
        max: {ns/op: 100, allocs/op: 0}
    required: true
    weight: 2
  - name: simplicity
    kind: judge
    rubric: Keep it minimal.
    required: false
`)
	writeFile(t, filepath.Join(dir, "fixture", "go.mod"), "module sample\n\ngo 1.26\n")
	writeFile(t, filepath.Join(dir, "fixture", "add.go"), "package sample\n\nfunc Add(a, b int) int { return 0 }\n")
	writeFile(t, filepath.Join(dir, "reference", "add.go"), "package sample\n\nfunc Add(a, b int) int { return a + b }\n")
	writeFile(t, filepath.Join(dir, "graders", "add_grader_test.go"), `package sample

import "testing"

func TestAddGrader(t *testing.T) {
	if got := Add(2, 3); got != 5 {
		t.Fatalf("Add(2, 3) = %d, want 5", got)
	}
}

func BenchmarkAdd(b *testing.B) {
	var s int
	for b.Loop() {
		s += Add(1, 2)
	}
	_ = s
}
`)
	return dir
}

func TestLoadTaskValidAndVersion(t *testing.T) {
	bank := t.TempDir()
	dir := makeSampleTask(t, bank, "tiny-add")

	task, err := LoadTask(dir)
	if err != nil {
		t.Fatal(err)
	}
	if task.Name != "tiny-add" || task.Suite != "regression" || task.Tier != "standard" || task.Lang != "go" {
		t.Fatalf("unexpected header: %+v", task)
	}
	if task.MaxUSD != 2.5 || task.Env["FOO"] != "bar" || len(task.Graders) != 3 {
		t.Fatalf("unexpected fields: %+v", task)
	}
	if task.Graders[0].EffectiveWeight() != 1 || task.Graders[1].EffectiveWeight() != 2 {
		t.Fatalf("weights = %v, %v", task.Graders[0].EffectiveWeight(), task.Graders[1].EffectiveWeight())
	}
	if len(task.Version) != 12 {
		t.Fatalf("version %q not 12 hex chars", task.Version)
	}

	task2, err := LoadTask(dir)
	if err != nil {
		t.Fatal(err)
	}
	if task2.Version != task.Version {
		t.Fatalf("version not deterministic: %s != %s", task2.Version, task.Version)
	}

	prev := task.Version
	for _, target := range []string{
		filepath.Join(dir, "fixture", "add.go"),
		filepath.Join(dir, "reference", "add.go"),
		filepath.Join(dir, "graders", "add_grader_test.go"),
	} {
		data, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, target, string(data)+"\n// touch\n")
		next, err := LoadTask(dir)
		if err != nil {
			t.Fatal(err)
		}
		if next.Version == prev {
			t.Fatalf("mutating %s did not change version (%s)", target, prev)
		}
		prev = next.Version
	}
}

func TestLoadTaskRejectsInvalid(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, dir string)
		substr string
	}{
		{
			name: "unknown field",
			mutate: func(t *testing.T, dir string) {
				p := filepath.Join(dir, "task.yaml")
				b, _ := os.ReadFile(p)
				writeFile(t, p, string(b)+"\nextra_bogus: 1\n")
			},
			substr: "extra_bogus",
		},
		{
			name: "bad lang",
			mutate: func(t *testing.T, dir string) {
				p := filepath.Join(dir, "task.yaml")
				b, _ := os.ReadFile(p)
				writeFile(t, p, strings.Replace(string(b), "lang: go", "lang: python", 1))
			},
			substr: "lang",
		},
		{
			name: "missing reference",
			mutate: func(t *testing.T, dir string) {
				_ = os.RemoveAll(filepath.Join(dir, "reference"))
			},
			substr: "reference",
		},
		{
			name: "missing graders",
			mutate: func(t *testing.T, dir string) {
				_ = os.RemoveAll(filepath.Join(dir, "graders"))
			},
			substr: "graders",
		},
		{
			name: "name mismatch",
			mutate: func(t *testing.T, dir string) {
				p := filepath.Join(dir, "task.yaml")
				b, _ := os.ReadFile(p)
				writeFile(t, p, strings.Replace(string(b), "name: bad-task", "name: other", 1))
			},
			substr: "match directory",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bank := t.TempDir()
			dir := makeSampleTask(t, bank, "bad-task")
			tc.mutate(t, dir)
			_, err := LoadTask(dir)
			if err == nil || !strings.Contains(err.Error(), tc.substr) {
				t.Fatalf("LoadTask err = %v, want substring %q", err, tc.substr)
			}
		})
	}
}

func TestDiscoverFiltersByGlobAndSuite(t *testing.T) {
	bank := t.TempDir()
	makeSampleTask(t, bank, "alpha-go")
	dirB := makeSampleTask(t, bank, "beta-zig")
	p := filepath.Join(dirB, "task.yaml")
	b, _ := os.ReadFile(p)
	writeFile(t, p, strings.Replace(strings.Replace(string(b), "suite: regression", "suite: capability", 1), "lang: go", "lang: zig", 1))

	all, err := Discover(bank, "", "")
	if err != nil || len(all) != 2 {
		t.Fatalf("Discover all = %d, err=%v", len(all), err)
	}
	onlyBeta, err := Discover(bank, "beta-*", "")
	if err != nil || len(onlyBeta) != 1 || onlyBeta[0].Name != "beta-zig" {
		t.Fatalf("Discover glob = %v, err=%v", onlyBeta, err)
	}
	onlyCap, err := Discover(bank, "", "capability")
	if err != nil || len(onlyCap) != 1 || onlyCap[0].Name != "beta-zig" {
		t.Fatalf("Discover suite = %v, err=%v", onlyCap, err)
	}
}
