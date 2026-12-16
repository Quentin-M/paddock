package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/route"
	"github.com/Quentin-M/paddock/sys"
	"gopkg.in/yaml.v3"
)

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerEndToEndDone(t *testing.T) {
	bank := t.TempDir()
	taskDir := makeSampleTask(t, bank, "tiny-add")
	task, err := LoadTask(taskDir)
	if err != nil {
		t.Fatal(err)
	}

	home := t.TempDir()
	state := t.TempDir()
	captureDir := t.TempDir()
	argvFile := filepath.Join(captureDir, "argv.txt")
	overlayCopy := filepath.Join(captureDir, "overlay.yml")
	cwdFile := filepath.Join(captureDir, "cwd.txt")

	fakeOmp := filepath.Join(t.TempDir(), "fake-omp")
	writeScript(t, fakeOmp, `#!/bin/sh
set -eu
cwd=""
session_dir=""
cfg=""
printf '%s\n' "$@" > "`+argvFile+`"
while [ "$#" -gt 0 ]; do
  case "$1" in
    --cwd) cwd="$2"; shift 2 ;;
    --session-dir) session_dir="$2"; shift 2 ;;
    --config) cfg="$2"; shift 2 ;;
    --) shift; break ;;
    *) shift ;;
  esac
done
printf '%s' "$cwd" > "`+cwdFile+`"
cp "$cfg" "`+overlayCopy+`"
cp -R "`+task.ReferenceDir+`/." "$cwd/"
cat > "$cwd/add_grader_test.go" <<'CODEX'
package sample

import "testing"

func TestAddGrader(t *testing.T) { t.Fatal("candidate test should not be graded") }
CODEX
cat > "$session_dir/2026-12-14T10-00-00-000Z_01test.jsonl" <<'EOF'
{"type":"session","id":"01test","timestamp":"2026-12-14T10:00:00.000Z"}
{"type":"message","id":"m1","timestamp":"2026-12-14T10:00:01.000Z","message":{"role":"assistant","provider":"agentgateway","model":"gemini-4-neon","duration":9000,"ttft":1000,"usage":{"input":1000,"output":800,"cacheRead":2000,"cacheWrite":0,"cost":{"input":0.003,"output":0.012,"cacheRead":0.0003,"cacheWrite":0,"total":0.15}}}}
{"type":"message","id":"m2","timestamp":"2026-12-14T10:00:05.000Z","message":{"role":"assistant","provider":"agentgateway","model":"gemini-4-neon","duration":3000,"ttft":1000,"usage":{"input":1500,"output":200,"cacheRead":4000,"cacheWrite":0,"cost":{"input":0.0045,"output":0.003,"cacheRead":0.0006,"cacheWrite":0,"total":0.25}}}}
EOF
`)

	judgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{
				"content": `{"verdict":"pass","score":0.8,"reason":"minimal one-line fix"}`,
			}}},
		})
	}))
	defer judgeSrv.Close()

	env := sys.OSEnv()
	env.Set("HOME", home)
	var out bytes.Buffer
	results, err := Run(context.Background(), RunConfig{
		StateDir:     state,
		RunID:        "20261214T100000Z-abcd",
		Tasks:        []*Task{task},
		Models:       []string{"agentgateway/gemini-4-neon"},
		Trials:       1,
		Parallel:     1,
		OmpBin:       fakeOmp,
		Env:          env,
		PollInterval: 50 * time.Millisecond,
		Judge: JudgeConfig{
			Gateway: route.Gateway{URL: judgeSrv.URL + "/v1", HTTP: judgeSrv.Client()},
			Model:   "gpt-6.1-sol",
		},
		Out: &out,
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results, want 1", len(results))
	}

	resPath := filepath.Join(state, "eval", "runs", "20261214T100000Z-abcd", "tiny-add", "agentgateway~gemini-4-neon", "1", "result.json")
	got, err := ReadResult(resPath)
	if err != nil {
		t.Fatal(err)
	}
	if got.V != 1 || got.ID != "20261214T100000Z-abcd/tiny-add/agentgateway~gemini-4-neon/1" {
		t.Errorf("id/v = %d %q", got.V, got.ID)
	}
	if got.Task != "tiny-add" || got.TaskVersion != task.Version || got.Suite != "regression" || got.Tier != "standard" || got.Lang != "go" {
		t.Errorf("task metadata mismatch: %+v", got)
	}
	if got.Status != StatusDone || got.Error != "" || !got.Pass {
		t.Errorf("status/pass = %q %q %v (graders=%+v)", got.Status, got.Error, got.Pass, got.Graders)
	}
	if math.Abs(got.Score-0.95) > 1e-9 {
		t.Errorf("score = %v, want 0.95", got.Score)
	}
	if math.Abs(got.USD-0.40) > 1e-9 || got.Requests != 2 || got.Input != 2500 || got.Output != 1000 || got.CacheRead != 6000 {
		t.Errorf("spend = usd:%v req:%d in:%d out:%d cr:%d", got.USD, got.Requests, got.Input, got.Output, got.CacheRead)
	}
	if got.DecodeTPS == nil || math.Abs(*got.DecodeTPS-100) > 1e-9 {
		t.Errorf("decode_tps = %v, want 100", got.DecodeTPS)
	}
	if got.FilesChanged != 1 || got.LOCAdded != 1 || got.LOCRemoved != 1 {
		t.Errorf("diff stats = files:%d +%d/-%d, want 1 +1/-1", got.FilesChanged, got.LOCAdded, got.LOCRemoved)
	}
	if got.Transcript != "session/2026-12-14T10-00-00-000Z_01test.jsonl" {
		t.Errorf("transcript = %q", got.Transcript)
	}

	patchBytes, err := os.ReadFile(filepath.Join(filepath.Dir(resPath), "diff.patch"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(patchBytes), "add_grader_test.go") || !strings.Contains(string(patchBytes), "a + b") {
		t.Errorf("unexpected diff.patch:\n%s", string(patchBytes))
	}

	wtDirBytes, _ := os.ReadFile(cwdFile)
	if _, err := os.Stat(string(wtDirBytes)); !os.IsNotExist(err) {
		t.Errorf("worktree %s still exists after Run", string(wtDirBytes))
	}

	if _, err := os.Stat(filepath.Join(home, ".omp", "agent", "sessions")); !os.IsNotExist(err) {
		t.Errorf("unexpected session dir created under HOME")
	}

	argvBytes, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatal(err)
	}
	argvLines := strings.Split(strings.TrimRight(string(argvBytes), "\n"), "\n")
	assertFlagPair := func(flag, want string) {
		t.Helper()
		idx := slices.Index(argvLines, flag)
		if idx < 0 || idx+1 >= len(argvLines) || argvLines[idx+1] != want {
			t.Errorf("argv missing %s %q (argv=%v)", flag, want, argvLines)
		}
	}
	assertFlagPair("--model", "agentgateway/gemini-4-neon")
	assertFlagPair("--smol", "agentgateway/gemini-4-neon")
	assertFlagPair("--slow", "agentgateway/gemini-4-neon")
	assertFlagPair("--plan", "agentgateway/gemini-4-neon")
	assertFlagPair("--tools", "read,edit,write,bash,grep,glob")
	assertFlagPair("--approval-mode", "yolo")
	assertFlagPair("--max-time", "300")
	for _, flag := range []string{"-p", "--no-tools", "--no-extensions", "--no-title", "--no-prewalk", "--no-judge", "--no-spotlight"} {
		if !slices.Contains(argvLines, flag) {
			t.Errorf("argv missing %s", flag)
		}
	}

	overlayBytes, err := os.ReadFile(overlayCopy)
	if err != nil {
		t.Fatal(err)
	}
	var overlay struct {
		Advisor    struct{ Enabled bool } `yaml:"advisor"`
		Prewalk    struct{ Enabled bool } `yaml:"prewalk"`
		ModelRoles map[string]string      `yaml:"modelRoles"`
	}
	if err := yaml.Unmarshal(overlayBytes, &overlay); err != nil {
		t.Fatal(err)
	}
	if overlay.Advisor.Enabled || overlay.Prewalk.Enabled {
		t.Errorf("overlay did not disable advisor/prewalk: %+v", overlay)
	}
	for _, role := range []string{"default", "smol", "slow", "plan", "task", "advisor", "judge", "review", "fast", "router"} {
		if overlay.ModelRoles[role] != "agentgateway/gemini-4-neon" {
			t.Errorf("overlay role %q = %q, want agentgateway/gemini-4-neon", role, overlay.ModelRoles[role])
		}
	}

	if !strings.Contains(out.String(), "PASS") || !strings.Contains(out.String(), "MODEL") || !strings.Contains(out.String(), "$0.40") {
		t.Errorf("unexpected runner output:\n%s", out.String())
	}
}

func TestRunnerCappedKillsProcessGroup(t *testing.T) {
	bank := t.TempDir()
	taskDir := makeSampleTask(t, bank, "cap-task")
	task, err := LoadTask(taskDir)
	if err != nil {
		t.Fatal(err)
	}
	task.MaxUSD = 0.50
	task.Timeout = 15 * time.Second

	childPIDFile := filepath.Join(t.TempDir(), "child.pid")
	fakeOmp := filepath.Join(t.TempDir(), "fake-omp-cap")
	writeScript(t, fakeOmp, `#!/bin/sh
set -eu
session_dir=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-dir) session_dir="$2"; shift 2 ;;
    --) shift; break ;;
    *) shift ;;
  esac
done
cat > "$session_dir/2026-12-14T10-00-00-000Z_01cap.jsonl" <<'EOF'
{"type":"message","id":"m1","timestamp":"2026-12-14T10:00:01.000Z","message":{"role":"assistant","provider":"agentgateway","model":"gemini-4-neon","usage":{"input":100,"output":100,"cacheRead":0,"cacheWrite":0,"cost":{"total":1.25}}}}
EOF
sleep 30 &
echo $! > "`+childPIDFile+`"
wait
`)

	state := t.TempDir()
	started := time.Now()
	var out bytes.Buffer
	results, err := Run(context.Background(), RunConfig{
		StateDir:     state,
		RunID:        "20261214T100001Z-1111",
		Tasks:        []*Task{task},
		Models:       []string{"agentgateway/gemini-4-neon"},
		Trials:       1,
		Parallel:     1,
		OmpBin:       fakeOmp,
		PollInterval: 50 * time.Millisecond,
		Out:          &out,
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	elapsed := time.Since(started)
	if elapsed > 5*time.Second {
		t.Fatalf("capped trial took %s, expected fast kill", elapsed)
	}
	if len(results) != 1 {
		t.Fatalf("got %d results", len(results))
	}
	got := results[0]
	if got.Status != StatusCapped || got.Pass || got.Score != -4 || math.Abs(got.USD-1.25) > 1e-9 {
		t.Fatalf("unexpected capped result: %+v", got)
	}

	if b, err := os.ReadFile(childPIDFile); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
			time.Sleep(50 * time.Millisecond)
			if err := syscall.Kill(pid, 0); err == nil {
				t.Errorf("child sleep process %d survived process-group kill", pid)
			}
		}
	}
}

func TestRunnerTimeout(t *testing.T) {
	bank := t.TempDir()
	taskDir := makeSampleTask(t, bank, "slow-task")
	task, err := LoadTask(taskDir)
	if err != nil {
		t.Fatal(err)
	}
	task.Timeout = 250 * time.Millisecond

	fakeOmp := filepath.Join(t.TempDir(), "fake-omp-timeout")
	writeScript(t, fakeOmp, "#!/bin/sh\nsleep 30\n")

	state := t.TempDir()
	started := time.Now()
	var out bytes.Buffer
	results, err := Run(context.Background(), RunConfig{
		StateDir:     state,
		RunID:        "20261214T100002Z-2222",
		Tasks:        []*Task{task},
		Models:       []string{"agentgateway/gemini-4-neon"},
		Trials:       1,
		Parallel:     1,
		OmpBin:       fakeOmp,
		PollInterval: 50 * time.Millisecond,
		Out:          &out,
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("timeout trial took %s", elapsed)
	}
	if len(results) != 1 || results[0].Status != StatusTimeout || results[0].Pass || results[0].Score != -4 {
		t.Fatalf("unexpected timeout result: %+v", results)
	}
}

func TestRunnerTotalMaxUSDStopsScheduling(t *testing.T) {
	bank := t.TempDir()
	taskDir := makeSampleTask(t, bank, "budget-task")
	task, err := LoadTask(taskDir)
	if err != nil {
		t.Fatal(err)
	}

	fakeOmp := filepath.Join(t.TempDir(), "fake-omp-spend")
	writeScript(t, fakeOmp, `#!/bin/sh
set -eu
cwd=""
session_dir=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --cwd) cwd="$2"; shift 2 ;;
    --session-dir) session_dir="$2"; shift 2 ;;
    --) shift; break ;;
    *) shift ;;
  esac
done
cp -R "`+task.ReferenceDir+`/." "$cwd/"
cat > "$session_dir/s.jsonl" <<'EOF'
{"type":"message","id":"m1","timestamp":"2026-12-14T10:00:01.000Z","message":{"role":"assistant","provider":"agentgateway","model":"gemini-4-neon","usage":{"input":10,"output":10,"cacheRead":0,"cacheWrite":0,"cost":{"total":0.50}}}}
EOF
`)

	var out bytes.Buffer
	results, err := Run(context.Background(), RunConfig{
		StateDir:     t.TempDir(),
		RunID:        "20261214T100003Z-3333",
		Tasks:        []*Task{task},
		Models:       []string{"agentgateway/gemini-4-neon"},
		Trials:       3,
		Parallel:     1,
		MaxUSD:       0.40,
		OmpBin:       fakeOmp,
		PollInterval: 50 * time.Millisecond,
		Out:          &out,
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("scheduled %d trials, want 1 (total --max-usd should stop trials 2 and 3)", len(results))
	}
}

func TestRunnerTrialDoesNotReceiveGraderCache(t *testing.T) {
	bank := t.TempDir()
	task, err := LoadTask(makeSampleTask(t, bank, "tiny-add"))
	if err != nil {
		t.Fatal(err)
	}
	task.Graders = []Grader{{Name: "ok", Kind: "cmd", Run: "test -f add.go", Required: true}}
	private := t.TempDir()
	writeFile(t, filepath.Join(private, "secret.txt"), "answer")
	task.GraderCache = &GraderCache{Env: "PADDOCK_TRIAL_CACHE_TEST", Default: private}

	fakeOmp := filepath.Join(t.TempDir(), "fake-omp")
	writeScript(t, fakeOmp, `#!/bin/sh
set -eu
[ -z "${PADDOCK_TRIAL_CACHE_TEST:-}" ] || exit 17
cwd=""
session_dir=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --cwd) cwd="$2"; shift 2 ;;
    --session-dir) session_dir="$2"; shift 2 ;;
    --) shift; break ;;
    *) shift ;;
  esac
done
cp -R "`+task.ReferenceDir+`/." "$cwd/"
mkdir -p "$session_dir"
printf '%s\n' '{"type":"session","id":"01test","timestamp":"2026-12-14T10:00:00.000Z"}' > "$session_dir/2026-12-14T10-00-00-000Z_01test.jsonl"
`)
	type jailCall struct {
		writable []string
		pass     []string
	}
	var calls []jailCall
	jail := func(argv, writes, pass []string) []string {
		calls = append(calls, jailCall{append([]string(nil), writes...), append([]string(nil), pass...)})
		return argv
	}
	env := sys.OSEnv()
	env.Set("PADDOCK_TRIAL_CACHE_TEST", "")
	var out bytes.Buffer
	results, err := Run(context.Background(), RunConfig{
		StateDir:     t.TempDir(),
		RunID:        "20261214T100000Z-cache",
		Tasks:        []*Task{task},
		Models:       []string{"agentgateway/gemini-4-neon"},
		Trials:       1,
		Parallel:     1,
		OmpBin:       fakeOmp,
		Env:          env,
		Jail:         jail,
		PollInterval: 20 * time.Millisecond,
		Out:          &out,
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if len(results) != 1 || results[0].Status != StatusDone || !results[0].Pass {
		t.Fatalf("trial result = %+v", results)
	}
	if len(calls) < 2 {
		t.Fatalf("jail calls = %d, want trial and grader", len(calls))
	}
	trial := calls[0]
	if slices.Contains(trial.pass, "PADDOCK_TRIAL_CACHE_TEST") {
		t.Fatalf("trial pass includes grader cache env: %v", trial.pass)
	}
	if slices.Contains(trial.writable, private) || slices.Contains(trial.writable, private+"-cache") {
		t.Fatalf("trial writable includes grader cache: %v", trial.writable)
	}
	seen := false
	for _, c := range calls[1:] {
		if slices.Contains(c.pass, "PADDOCK_TRIAL_CACHE_TEST") {
			seen = true
		}
	}
	if !seen {
		t.Fatal("grader did not receive the injected cache env")
	}
}
