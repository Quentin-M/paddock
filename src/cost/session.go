package cost

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
)

// Spend summarizes the requests logged in an omp session transcript.
type Spend struct {
	USD       float64
	Requests  int
	Input     int64
	Output    int64
	CacheRead int64
	DecodeTPS *float64
	Models    []string
}

type sessionReq struct {
	model string
	t     tokens
	total float64
	tm    timing
}

// SessionSpend reads an omp JSONL session file and sums its request spend, token counts, models
// and output-weighted mean decode speed. Incomplete trailing lines are ignored so a live session
// can be polled safely.
func SessionSpend(path string) (Spend, error) {
	f, err := os.Open(path)
	if err != nil {
		return Spend{}, fmt.Errorf("session spend %s: %w", path, err)
	}
	defer f.Close()

	reqs := map[string]sessionReq{}
	var order []string
	br := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 && bytes.Contains(line, usageMark) {
			var e ompLine
			if json.Unmarshal(line, &e) == nil {
				if key, model, _, t, _, total, tm, ok := ompRequest(e); ok {
					prev, exists := reqs[key]
					if !exists {
						order = append(order, key)
						reqs[key] = sessionReq{model: model, t: t, total: total, tm: tm}
					} else if t.output > prev.t.output {
						reqs[key] = sessionReq{model: model, t: t, total: total, tm: tm}
					}
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return Spend{}, fmt.Errorf("session spend %s: %w", path, err)
		}
	}

	var sp Spend
	seenModels := map[string]bool{}
	var tpsWeighted float64
	var tpsWeight int64
	for _, key := range order {
		r := reqs[key]
		sp.USD += r.total
		sp.Requests++
		sp.Input += r.t.input
		sp.Output += r.t.output
		sp.CacheRead += r.t.cacheRead
		if r.model != "" && !seenModels[r.model] {
			seenModels[r.model] = true
			sp.Models = append(sp.Models, r.model)
		}
		if tps, ok := r.tm.decode(r.t.output); ok {
			tpsWeighted += tps * float64(r.t.output)
			tpsWeight += r.t.output
		}
	}
	slices.Sort(sp.Models)
	if tpsWeight > 0 {
		v := tpsWeighted / float64(tpsWeight)
		sp.DecodeTPS = &v
	}
	return sp, nil
}
