package eval

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Quentin-M/paddock/sys"
)

func TestValidateSynthetic(t *testing.T) {
	bank := t.TempDir()
	dir := makeSampleTask(t, bank, "valid-task")
	task, err := LoadTask(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(task); err != nil {
		t.Fatalf("expected valid task to pass Validate: %v", err)
	}

	dirPass := makeSampleTask(t, bank, "passing-fixture")
	writeFile(t, filepath.Join(dirPass, "fixture", "add.go"), "package sample\n\nfunc Add(a, b int) int { return a + b }\n")
	taskPass, err := LoadTask(dirPass)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(taskPass); err == nil || !strings.Contains(err.Error(), "bare fixture passed") {
		t.Fatalf("expected bare fixture failure, got: %v", err)
	}

	dirBroken := makeSampleTask(t, bank, "broken-ref")
	writeFile(t, filepath.Join(dirBroken, "reference", "add.go"), "package sample\n\nfunc Add(a, b int) int { return a - b }\n")
	taskBroken, err := LoadTask(dirBroken)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(taskBroken); err == nil || !strings.Contains(err.Error(), "reference failed") {
		t.Fatalf("expected broken reference failure, got: %v", err)
	}
}

func TestValidateBank(t *testing.T) {
	bankDir, err := filepath.Abs(filepath.Join("..", "..", "evals"))
	if err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(bankDir); err != nil || !st.IsDir() {
		t.Skipf("evals/ bank directory not present at %s", bankDir)
	}
	tasks, err := Discover(bankDir, "", "")
	if err != nil {
		t.Fatalf("Discover %s: %v", bankDir, err)
	}
	if len(tasks) == 0 {
		t.Skipf("no tasks present yet in %s", bankDir)
	}
	baseEnv := sys.OSEnv()
	for _, task := range tasks {
		t.Run(task.Name, func(t *testing.T) {
			if reason := checkToolchain(task, baseEnv); reason != "" {
				t.Skip(reason)
			}
			if reason := checkPrivateTaskCache(task, baseEnv); reason != "" {
				t.Skip(reason)
			}
			if err := Validate(task); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func checkPrivateTaskCache(task *Task, baseEnv sys.Env) string {
	if task.GraderCache == nil {
		return ""
	}
	root, err := taskGraderCache(task, baseEnv)
	if err != nil {
		return err.Error()
	}
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return "private grader cache not present: " + root
	}
	if task.ReferenceFromCache != "" {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(task.ReferenceFromCache))); err != nil {
			return "private reference cache not present: " + root
		}
	}
	return ""
}

func TestInstallReferenceCache(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "reference", "firmware.bin"), "patched")
	task := &Task{
		Name: "ref-cache", ReferenceFromCache: "reference/firmware.bin",
		GraderCache: &GraderCache{Env: "PADDOCK_TEST_REF_CACHE"},
	}
	base := sys.OSEnv()
	base.Set("PADDOCK_TEST_REF_CACHE", root)
	dst := t.TempDir()
	if err := installReferenceCache(task, dst, base); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "firmware.bin"))
	if err != nil || string(got) != "patched" {
		t.Fatalf("installed reference = %q, %v", got, err)
	}
	base.Set("PADDOCK_TEST_REF_CACHE", t.TempDir())
	if err := installReferenceCache(task, dst, base); err == nil || !strings.Contains(err.Error(), "reference cache") {
		t.Fatalf("missing reference error = %v", err)
	}
	for _, bad := range []string{"../outside", "/etc/passwd", "reference/../../outside"} {
		task.ReferenceFromCache = bad
		base.Set("PADDOCK_TEST_REF_CACHE", root)
		if err := installReferenceCache(task, dst, base); err == nil || !strings.Contains(err.Error(), "reference") {
			t.Fatalf("unsafe reference path %q error = %v", bad, err)
		}
	}
}

func checkToolchain(task *Task, baseEnv sys.Env) string {
	env := buildTaskEnv(baseEnv, task.Env)
	check := func(name string, args ...string) error {
		cmd := exec.Command(name, args...)
		cmd.Env = env
		return cmd.Run()
	}
	switch task.Lang {
	case "go":
		if err := check("go", "version"); err != nil {
			return "go toolchain unavailable: " + err.Error()
		}
	case "zig":
		if err := check("zig", "version"); err != nil {
			return "zig toolchain unavailable: " + err.Error()
		}
	case "java":
		if err := check("javac", "-version"); err != nil {
			return "javac toolchain unavailable: " + err.Error()
		}
		if err := check("java", "-version"); err != nil {
			return "java toolchain unavailable: " + err.Error()
		}
	}
	return ""
}
