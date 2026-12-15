package cost

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// EvalRunsDir is where `paddock eval run` stores per-run trial results under state.
func EvalRunsDir(state string) string { return filepath.Join(state, "eval", "runs") }

// EvalPriorPath is where `paddock eval prior --write` stores per-tier Beta priors under state.
func EvalPriorPath(state string) string { return filepath.Join(state, "eval", "prior.json") }

type evalResultFile struct {
	V            int             `json:"v"`
	ID           string          `json:"id"`
	Run          string          `json:"run"`
	Task         string          `json:"task"`
	TaskVersion  string          `json:"task_version"`
	Suite        string          `json:"suite"`
	Tier         string          `json:"tier"`
	Lang         string          `json:"lang"`
	Model        string          `json:"model"`
	Trial        int             `json:"trial"`
	Started      int64           `json:"started"`
	DurationMS   int64           `json:"duration_ms"`
	Status       string          `json:"status"`
	Error        string          `json:"error"`
	Pass         bool            `json:"pass"`
	Score        float64         `json:"score"`
	Graders      json.RawMessage `json:"graders"`
	USD          float64         `json:"usd"`
	Requests     int             `json:"requests"`
	Input        int64           `json:"input"`
	Output       int64           `json:"output"`
	CacheRead    int64           `json:"cache_read"`
	DecodeTPS    *float64        `json:"decode_tps"`
	FilesChanged int             `json:"files_changed"`
	LocAdded     int             `json:"loc_added"`
	LocRemoved   int             `json:"loc_removed"`
	Transcript   string          `json:"transcript"`
}

// IngestEval scans every result.json under <state>/eval/runs into eval_trial, returning the number
// of rows inserted or replaced and any per-file errors. Unchanged files are skipped.
func (l *Ledger) IngestEval(ctx context.Context, state string) (int, []string, error) {
	return l.ingestEvalDir(ctx, EvalRunsDir(state), false)
}

// IngestEvalRun scans every result.json of one run under <state>/eval/runs/<run> into eval_trial.
func (l *Ledger) IngestEvalRun(ctx context.Context, state, run string) error {
	if run == "" {
		return errors.New("eval ingest: empty run id")
	}
	_, _, err := l.ingestEvalDir(ctx, filepath.Join(EvalRunsDir(state), run), true)
	return err
}

func (l *Ledger) ingestEvalDir(ctx context.Context, root string, failFast bool) (int, []string, error) {
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		return 0, nil, nil
	} else if err != nil {
		return 0, nil, fmt.Errorf("eval ingest %s: %w", root, err)
	}
	var paths []string
	var failed []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if failFast {
				return fmt.Errorf("eval ingest %s: %w", p, err)
			}
			failed = append(failed, fmt.Sprintf("%s: %v", p, err))
			return nil
		}
		if !d.IsDir() && d.Name() == "result.json" {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return 0, failed, err
	}
	if len(paths) == 0 {
		return 0, failed, nil
	}
	slices.Sort(paths)
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, failed, fmt.Errorf("eval ingest: %w", err)
	}
	defer tx.Rollback()
	changed := 0
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return 0, failed, err
		}
		updated, err := ingestEvalFile(ctx, tx, p)
		if err != nil {
			if failFast {
				return 0, failed, err
			}
			failed = append(failed, fmt.Sprintf("%s: %v", p, err))
			continue
		}
		if updated {
			changed++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, failed, fmt.Errorf("eval ingest commit: %w", err)
	}
	return changed, failed, nil
}

func ingestEvalFile(ctx context.Context, tx *sql.Tx, filePath string) (bool, error) {
	rawBytes, err := os.ReadFile(filePath)
	if err != nil {
		return false, fmt.Errorf("eval ingest %s: %w", filePath, err)
	}
	var r evalResultFile
	if err := json.Unmarshal(rawBytes, &r); err != nil {
		return false, fmt.Errorf("eval ingest %s: %w", filePath, err)
	}
	if r.ID == "" {
		return false, fmt.Errorf("eval ingest %s: missing id", filePath)
	}
	rawStr := string(rawBytes)
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT raw FROM eval_trial WHERE id = ?`, r.ID).Scan(&existing)
	if err == nil && existing == rawStr {
		return false, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("eval ingest %s: %w", filePath, err)
	}
	graders := "[]"
	if trimmed := bytes.TrimSpace(r.Graders); len(trimmed) > 0 && string(trimmed) != "null" {
		var compact bytes.Buffer
		if err := json.Compact(&compact, trimmed); err != nil {
			return false, fmt.Errorf("eval ingest %s: graders: %w", filePath, err)
		}
		graders = compact.String()
	}
	passInt := 0
	if r.Pass {
		passInt = 1
	}
	var tps sql.NullFloat64
	if r.DecodeTPS != nil {
		tps = sql.NullFloat64{Float64: *r.DecodeTPS, Valid: true}
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO eval_trial(
		id, v, run, task, task_version, suite, tier, lang, model, trial, started, duration_ms,
		status, error, pass, score, graders, usd, requests, input, output, cache_read, decode_tps,
		files_changed, loc_added, loc_removed, transcript, raw
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.V, r.Run, r.Task, r.TaskVersion, r.Suite, r.Tier, r.Lang, r.Model, r.Trial,
		r.Started, r.DurationMS, r.Status, r.Error, passInt, r.Score, graders, r.USD, r.Requests,
		r.Input, r.Output, r.CacheRead, tps, r.FilesChanged, r.LocAdded, r.LocRemoved, r.Transcript, rawStr,
	)
	if err != nil {
		return false, fmt.Errorf("eval ingest %s: %w", filePath, err)
	}
	return true, nil
}
