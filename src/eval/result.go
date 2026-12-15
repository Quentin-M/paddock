package eval

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"

	"github.com/Quentin-M/paddock/fsx"
)

const (
	StatusDone    = "done"
	StatusTimeout = "timeout"
	StatusCapped  = "capped"
	StatusError   = "error"
)

// GraderResult is one grader's verdict stored inside Result.
type GraderResult struct {
	Name       string  `json:"name"`
	Kind       string  `json:"kind"`
	Pass       bool    `json:"pass"`
	Score      float64 `json:"score"`
	Unknown    bool    `json:"unknown"`
	DurationMS int64   `json:"duration_ms"`
	Detail     string  `json:"detail"`
}

// Result is the contract result.json record for one (task, model, trial).
type Result struct {
	V            int            `json:"v"`
	ID           string         `json:"id"`
	Run          string         `json:"run"`
	Task         string         `json:"task"`
	TaskVersion  string         `json:"task_version"`
	Suite        string         `json:"suite"`
	Tier         string         `json:"tier"`
	Lang         string         `json:"lang"`
	Model        string         `json:"model"`
	Trial        int            `json:"trial"`
	Started      int64          `json:"started"`
	DurationMS   int64          `json:"duration_ms"`
	Status       string         `json:"status"`
	Error        string         `json:"error"`
	Pass         bool           `json:"pass"`
	Score        float64        `json:"score"`
	Graders      []GraderResult `json:"graders"`
	USD          float64        `json:"usd"`
	Requests     int            `json:"requests"`
	Input        int64          `json:"input"`
	Output       int64          `json:"output"`
	CacheRead    int64          `json:"cache_read"`
	DecodeTPS    *float64       `json:"decode_tps"`
	FilesChanged int            `json:"files_changed"`
	LOCAdded     int            `json:"loc_added"`
	LOCRemoved   int            `json:"loc_removed"`
	Transcript   string         `json:"transcript"`
}

// ModelSlug encodes a model id for directory names by replacing '/' with '~'.
func ModelSlug(model string) string {
	return strings.ReplaceAll(model, "/", "~")
}

// ComputeOutcome derives task pass and weighted partial-credit score from status and grader results.
func ComputeOutcome(status string, graders []Grader, results []GraderResult) (pass bool, score float64) {
	return ComputeTaskOutcome("", status, graders, results)
}

// ComputeTaskOutcome applies the task scoring mode: default weighted grader score, gate
// (1 if every required grader passes, else 0), or speed (error -4, otherwise the ratio
// grader's log2-vs-reference score).
func ComputeTaskOutcome(scoring, status string, graders []Grader, results []GraderResult) (pass bool, score float64) {
	if scoring == "speed" || scoring == "gate" {
		if status != StatusDone {
			if scoring == "speed" {
				return false, -4
			}
			return false, 0
		}
		byName := make(map[string]GraderResult, len(results))
		for _, r := range results {
			byName[r.Name] = r
		}
		gate := true
		var ratio *GraderResult
		for _, g := range graders {
			if !g.Required {
				continue
			}
			r, ok := byName[g.Name]
			if !ok || r.Unknown || !r.Pass {
				gate = false
			}
			if g.Kind == "ratio" {
				cp := r
				ratio = &cp
			}
		}
		if scoring == "gate" {
			if gate {
				return true, 1
			}
			return false, 0
		}
		if !gate || ratio == nil {
			return false, -4
		}
		return true, math.Max(-4, ratio.Score)
	}
	if status != StatusDone {
		return false, 0
	}
	byName := make(map[string]GraderResult, len(results))
	for _, r := range results {
		byName[r.Name] = r
	}
	var wSum, sSum float64
	allReq := true
	for _, g := range graders {
		r, ok := byName[g.Name]
		if !ok {
			if g.Required {
				allReq = false
			}
			continue
		}
		if r.Unknown {
			continue
		}
		if g.Required && !r.Pass {
			allReq = false
		}
		w := g.EffectiveWeight()
		wSum += w
		sSum += w * r.Score
	}
	if wSum > 0 {
		score = sSum / wSum
	}
	return allReq, score
}

// WriteResult writes r to path atomically as formatted JSON.
func WriteResult(path string, r Result) error {
	if r.Graders == nil {
		r.Graders = []GraderResult{}
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("eval write result: %w", err)
	}
	data = append(data, '\n')
	return fsx.Write(path, data)
}

// ReadResult reads and unmarshals a Result JSON file.
func ReadResult(path string) (Result, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Result{}, fmt.Errorf("eval read result %s: %w", path, err)
	}
	var r Result
	if err := json.Unmarshal(data, &r); err != nil {
		return Result{}, fmt.Errorf("eval read result %s: %w", path, err)
	}
	return r, nil
}
