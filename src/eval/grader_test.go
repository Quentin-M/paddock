package eval

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Quentin-M/paddock/route"
)

func TestGradeCmdAndDetailTail(t *testing.T) {
	dir := t.TempDir()
	res := GradeCmd(context.Background(), Grader{
		Name: "big",
		Kind: "cmd",
		Run:  `python3 -c 'print("A"*3000 + "TAIL_MARKER")'`,
	}, Shell{Dir: dir, Env: os.Environ()})
	if !res.Pass || res.Score != 1 || res.Unknown {
		t.Fatalf("unexpected res: %+v", res)
	}
	if len(res.Detail) > MaxDetailBytes {
		t.Fatalf("detail len = %d > %d", len(res.Detail), MaxDetailBytes)
	}
	if !strings.HasSuffix(strings.TrimSpace(res.Detail), "TAIL_MARKER") {
		t.Fatalf("detail missing tail marker: %q", res.Detail[max(0, len(res.Detail)-40):])
	}

	fail := GradeCmd(context.Background(), Grader{Name: "fail", Kind: "cmd", Run: "echo boom >&2; exit 2"}, Shell{Dir: dir, Env: os.Environ()})
	if fail.Pass || fail.Score != 0 || !strings.Contains(fail.Detail, "boom") {
		t.Fatalf("unexpected fail res: %+v", fail)
	}
}

func TestGradeBenchSerializesAcrossGoroutines(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "events.log")
	script := `echo START >> ` + logPath + `; sleep 0.15; echo END >> ` + logPath + `; echo "BenchmarkX-4 10 5.0 ns/op"`
	g := Grader{
		Name:    "perf",
		Kind:    "bench",
		Run:     script,
		Budgets: []Budget{{Bench: `^BenchmarkX$`, Max: map[string]float64{"ns/op": 10}}},
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := GradeBench(context.Background(), g, Shell{Dir: dir, Env: os.Environ()})
			if !r.Pass {
				t.Errorf("bench failed: %+v", r)
			}
		}()
	}
	wg.Wait()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(data))
	want := "START END START END"
	if got := strings.Join(lines, " "); got != want {
		t.Fatalf("bench events overlapped: got %q, want %q", got, want)
	}
}

func TestGradeJudge(t *testing.T) {
	var (
		mu      sync.Mutex
		reply   string
		status  = http.StatusOK
		lastReq map[string]any
		lastKey string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastKey = r.Header.Get("Authorization")
		_ = json.Unmarshal(body, &lastReq)
		st, rep := status, reply
		mu.Unlock()
		if st != http.StatusOK {
			w.WriteHeader(st)
			_, _ = w.Write([]byte("upstream down"))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": rep}}},
		})
	}))
	defer srv.Close()

	cfg := JudgeConfig{
		Gateway: route.Gateway{URL: srv.URL + "/v1", Key: "secret-key", HTTP: srv.Client()},
		Model:   "gpt-6.1-sol",
	}
	task := &Task{Name: "tiny-add", Lang: "go", Prompt: "Implement Add"}
	g := Grader{Name: "simplicity", Kind: "judge", Rubric: "No extra abstractions."}
	agentDiff := DiffStats{Patch: []byte("+func Add(a, b int) int { return a + b }\n"), FilesChanged: 1, LOCAdded: 1}
	refDiff := DiffStats{Patch: []byte("+func Add(a, b int) int { return a + b }\n"), FilesChanged: 1, LOCAdded: 1}

	mu.Lock()
	reply = "```json\n{\"verdict\":\"pass\",\"score\":0.95,\"reason\":\"clean and concise\"}\n```"
	mu.Unlock()
	r := GradeJudge(context.Background(), g, task, agentDiff, refDiff, cfg)
	if !r.Pass || r.Unknown || r.Score != 0.95 || r.Detail != "clean and concise" {
		t.Fatalf("pass case = %+v", r)
	}
	mu.Lock()
	if lastKey != "Bearer secret-key" || lastReq["model"] != "gpt-6.1-sol" {
		t.Fatalf("unexpected request auth=%q model=%v", lastKey, lastReq["model"])
	}
	msgs, _ := lastReq["messages"].([]any)
	userMsg, _ := msgs[1].(map[string]any)["content"].(string)
	mu.Unlock()
	if !strings.Contains(userMsg, "No extra abstractions.") || !strings.Contains(userMsg, "<agent_diff>") || !strings.Contains(userMsg, "<reference_diff>") || !strings.Contains(userMsg, "+1 / -0 lines") {
		t.Fatalf("judge prompt missing required sections:\n%s", userMsg)
	}

	mu.Lock()
	reply = `{"verdict":"fail","score":0.2,"reason":"over-engineered factory"}`
	mu.Unlock()
	r = GradeJudge(context.Background(), g, task, agentDiff, refDiff, cfg)
	if r.Pass || r.Unknown || r.Score != 0.2 || r.Detail != "over-engineered factory" {
		t.Fatalf("fail case = %+v", r)
	}

	mu.Lock()
	reply = "not valid json at all"
	mu.Unlock()
	r = GradeJudge(context.Background(), g, task, agentDiff, refDiff, cfg)
	if r.Pass || !r.Unknown || r.Score != 0 {
		t.Fatalf("unparseable case should be unknown: %+v", r)
	}

	mu.Lock()
	status = http.StatusInternalServerError
	mu.Unlock()
	r = GradeJudge(context.Background(), g, task, agentDiff, refDiff, cfg)
	if r.Pass || !r.Unknown {
		t.Fatalf("HTTP 500 case should be unknown: %+v", r)
	}

	graders := []Grader{
		{Name: "tests", Kind: "cmd", Required: true, Weight: 1},
		{Name: "simplicity", Kind: "judge", Required: false, Weight: 1},
	}
	pass, score := ComputeOutcome(StatusDone, graders, []GraderResult{
		{Name: "tests", Kind: "cmd", Pass: true, Score: 1},
		{Name: "simplicity", Kind: "judge", Unknown: true},
	})
	if !pass || score != 1 {
		t.Fatalf("ComputeOutcome with unknown judge: pass=%v score=%v, want true, 1", pass, score)
	}
}
