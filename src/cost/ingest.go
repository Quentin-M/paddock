package cost

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"strings"
	"time"

	"github.com/Quentin-M/paddock/memory"
)

// Stats counts one Ingest: what the archive took in, and the rows the ledger gained.
type Stats struct {
	Archive       memory.ArchiveStats
	Files         int   // transcript files with new lines
	Bytes         int64 // transcript bytes read
	Requests      int
	Decisions     int
	Outcomes      int
	Interventions int // rows opened
	EvalTrials    int
	Failed        []string
}

var now = time.Now

// Ingest archives what is new on disk, then reads the new lines of every archived transcript into
// the ledger, and registers the interventions in config.json. Reading is incremental: a second
// run over the same archive adds nothing.
func Ingest(ctx context.Context, state string) (Stats, error) {
	var st Stats
	writable := memory.Writable(state)
	arc, err := memory.OpenArchive(state, !writable)
	if err != nil {
		return st, fmt.Errorf("cost ingest: %w", err)
	}
	defer arc.Close()
	if writable {
		if st.Archive, err = arc.Sync(ctx); err != nil {
			return st, fmt.Errorf("cost ingest: %w", err)
		}
		st.Failed = append(st.Failed, st.Archive.Failed...)
	}
	l, err := Open(state)
	if err != nil {
		return st, err
	}
	defer l.Close()
	var retired map[string]bool
	if st.Interventions, retired, err = l.registerInterventions(ctx, state); err != nil {
		return st, err
	}
	files, err := archivedFiles(ctx, memory.ArchivePath(state))
	if err != nil {
		return st, err
	}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		d, err := l.ingestFile(ctx, arc, f, retired)
		if err != nil {
			st.Failed = append(st.Failed, fmt.Sprintf("%s: %v", f.rel, err))
			continue
		}
		if d.bytes > 0 {
			st.Files++
		}
		st.Bytes += d.bytes
		st.Requests += d.requests
		st.Decisions += d.decisions
		st.Outcomes += d.outcomes
	}
	d, err := l.ingestSwarm(ctx, state, retired)
	if err != nil {
		st.Failed = append(st.Failed, fmt.Sprintf("%s: %v", swarmJournal, err))
	}
	st.Bytes += d.bytes
	st.Decisions += d.decisions
	st.Outcomes += d.outcomes
	evalN, evalFailed, err := l.IngestEval(ctx, state)
	if err != nil {
		st.Failed = append(st.Failed, fmt.Sprintf("eval: %v", err))
	}
	st.EvalTrials += evalN
	st.Failed = append(st.Failed, evalFailed...)
	return st, nil
}

// archivedFile is the current revision of one transcript in the archive.
type archivedFile struct {
	harness, session, rel string
	rev                   int
	main                  bool
	size                  int64
}

// archivedFiles lists the transcripts (.jsonl) of both harnesses. It reads archive.db beside the
// Archive, which has no listing of side files.
func archivedFiles(ctx context.Context, archivePath string) ([]archivedFile, error) {
	db, err := sql.Open("sqlite", "file:"+archivePath+"?mode=ro&_pragma=busy_timeout(30000)&_pragma=query_only(1)")
	if err != nil {
		return nil, fmt.Errorf("cost ingest: %w", err)
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT harness, session, rel, rev, main, size FROM file f
		WHERE rel LIKE '%.jsonl' AND rev = (SELECT max(rev) FROM file WHERE rel = f.rel) ORDER BY rel`)
	if err != nil {
		return nil, fmt.Errorf("cost ingest: %w", err)
	}
	defer rows.Close()
	var out []archivedFile
	for rows.Next() {
		var f archivedFile
		if err := rows.Scan(&f.harness, &f.session, &f.rel, &f.rev, &f.main, &f.size); err != nil {
			return nil, fmt.Errorf("cost ingest: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// agentKind classifies a transcript by its archive path. An omp subagent's file sits in a directory
// named for the parent session; an advisor's is __advisor.<role>.jsonl. Claude Code keeps its
// subagents under <session>/subagents/.
func agentKind(f archivedFile) string {
	switch {
	case f.main:
		return "main"
	case strings.HasPrefix(path.Base(f.rel), "__advisor."):
		return "advisor"
	}
	return "sub"
}

type delta struct {
	bytes                         int64
	requests, decisions, outcomes int
}

func (l *Ledger) ingestFile(ctx context.Context, arc *memory.Archive, f archivedFile, retired map[string]bool) (delta, error) {
	var d delta
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return d, err
	}
	defer tx.Rollback()
	var rev int
	var off int64
	err = tx.QueryRowContext(ctx, `SELECT rev, off FROM cursor WHERE rel = ?`, f.rel).Scan(&rev, &off)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return d, err
	}
	if rev != f.rev {
		off = 0
	}
	if off >= f.size {
		return d, nil
	}
	start := off
	before := [3]int{}
	for i, t := range []string{"request", "decision", "outcome"} {
		if before[i], err = count(ctx, tx, t); err != nil {
			return d, err
		}
	}
	rc, err := arc.ReadRange(ctx, f.rel, off, f.size)
	if err != nil {
		return d, err
	}
	defer rc.Close()
	parse := parseOmp
	if f.harness == "claude" {
		parse = parseClaude
	}
	kind := agentKind(f)
	br := bufio.NewReaderSize(rc, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if err == io.EOF {
			break
		}
		if err != nil {
			return d, err
		}
		off += int64(len(line))
		if err := parse(ctx, tx, f, kind, line, retired); err != nil {
			return d, fmt.Errorf("offset %d: %w", off-int64(len(line)), err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO cursor(rel, rev, off) VALUES(?,?,?)
		ON CONFLICT(rel) DO UPDATE SET rev = excluded.rev, off = excluded.off`, f.rel, f.rev, off); err != nil {
		return d, err
	}
	after := [3]int{}
	for i, t := range []string{"request", "decision", "outcome"} {
		if after[i], err = count(ctx, tx, t); err != nil {
			return d, err
		}
	}
	d.requests, d.decisions, d.outcomes = after[0]-before[0], after[1]-before[1], after[2]-before[2]
	d.bytes = off - start
	return d, tx.Commit()
}

type parser func(ctx context.Context, tx *sql.Tx, f archivedFile, kind string, line []byte, retired map[string]bool) error

func unixMilli(ts string) int64 {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// timing is how long one request took, in milliseconds; a zero duration means the harness logged none.
type timing struct {
	duration, ttft float64
}

const (
	// minDecodeMS and minDecodeTokens are the shortest decode that says anything about speed.
	minDecodeMS     = 500
	minDecodeTokens = 50
	// minDecodeShare is the least share of a call the tokens must stream over: a gateway that
	// buffers the reply delivers most of it at once, which reads as thousands of tokens a second.
	minDecodeShare = 0.25
)

// decode is the output tokens per second after the first token, and false when the call was too
// short or its reply arrived buffered.
func (t timing) decode(output int64) (float64, bool) {
	ms := t.duration - t.ttft
	if t.duration == 0 || ms < minDecodeMS || ms < minDecodeShare*t.duration || output < minDecodeTokens {
		return 0, false
	}
	return float64(output) / (ms / 1000), true
}

func insertRequest(ctx context.Context, tx *sql.Tx, key string, f archivedFile, kind, model string, ts int64, t tokens, s spend, total float64, tm timing) error {
	var duration, ttft, tps any
	if tm.duration > 0 {
		duration, ttft = int64(math.Round(tm.duration)), int64(math.Round(tm.ttft))
	}
	if v, ok := tm.decode(t.output); ok {
		tps = v
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO request(key, harness, session, agent_kind, model, ts, input, output, cache_read,
		cache_write_5m, cache_write_1h, cost_usd, cost_input, cost_output, cost_cache_read, cost_cache_write, context_tokens,
		duration_ms, ttft_ms, decode_tps)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(key) DO UPDATE SET input = excluded.input, output = excluded.output, cache_read = excluded.cache_read,
		  cache_write_5m = excluded.cache_write_5m, cache_write_1h = excluded.cache_write_1h, cost_usd = excluded.cost_usd,
		  cost_input = excluded.cost_input, cost_output = excluded.cost_output, cost_cache_read = excluded.cost_cache_read,
		  cost_cache_write = excluded.cost_cache_write, context_tokens = excluded.context_tokens,
		  duration_ms = excluded.duration_ms, ttft_ms = excluded.ttft_ms, decode_tps = excluded.decode_tps
		WHERE excluded.output > request.output`,
		key, f.harness, f.session, kind, model, ts, t.input, t.output, t.cacheRead, t.cacheWrite5m, t.cacheWrite1h,
		total, s.input, s.output, s.cacheRead, s.cacheWrite, t.context(), duration, ttft, tps)
	return err
}

type ompUsage struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
	Cost       struct {
		Input      float64 `json:"input"`
		Output     float64 `json:"output"`
		CacheRead  float64 `json:"cacheRead"`
		CacheWrite float64 `json:"cacheWrite"`
		Total      float64 `json:"total"`
	} `json:"cost"`
	Cttl struct {
		Ephemeral1h int64 `json:"ephemeral1h"`
	} `json:"cttl"`
}

type ompLine struct {
	Type       string          `json:"type"`
	ID         string          `json:"id"`
	Timestamp  string          `json:"timestamp"`
	CustomType string          `json:"customType"`
	Data       json.RawMessage `json:"data"`
	Provider   string          `json:"provider"`
	Model      string          `json:"model"`
	Usage      *ompUsage       `json:"usage"`
	Duration   float64         `json:"duration"`
	TTFT       float64         `json:"ttft"`
	Message    *struct {
		Role     string    `json:"role"`
		Provider string    `json:"provider"`
		Model    string    `json:"model"`
		Usage    *ompUsage `json:"usage"`
		Duration float64   `json:"duration"`
		TTFT     float64   `json:"ttft"`
	} `json:"message"`
}

var (
	usageMark    = []byte(`"usage"`)
	decisionMark = []byte(decisionType)
	outcomeMark  = []byte(outcomeType)
)

const (
	decisionType = "paddock.decision"
	outcomeType  = "paddock.outcome"
)

func parseOmp(ctx context.Context, tx *sql.Tx, f archivedFile, kind string, line []byte, retired map[string]bool) error {
	custom := bytes.Contains(line, decisionMark) || bytes.Contains(line, outcomeMark)
	if !custom && !bytes.Contains(line, usageMark) {
		return nil
	}
	var e ompLine
	if json.Unmarshal(line, &e) != nil {
		return nil
	}
	if e.Type == "custom" && custom {
		return ingestCustom(ctx, tx, f, e, retired)
	}
	if key, model, ts, t, s, total, tm, ok := ompRequest(e); ok {
		return insertRequest(ctx, tx, key, f, kind, model, ts, t, s, total, tm)
	}
	return nil
}

func qualified(provider, model string) string {
	if provider == "" || model == "" {
		return model
	}
	return provider + "/" + model
}

func ompRequest(e ompLine) (key, model string, ts int64, t tokens, s spend, total float64, tm timing, ok bool) {
	var u *ompUsage
	switch {
	case e.Type == "message" && e.Message != nil && e.Message.Role == "assistant" && e.Message.Usage != nil:
		model, u, tm = qualified(e.Message.Provider, e.Message.Model), e.Message.Usage, timing{e.Message.Duration, e.Message.TTFT}
	case e.Type == "model_usage" && e.Usage != nil:
		model, u, tm = qualified(e.Provider, e.Model), e.Usage, timing{e.Duration, e.TTFT}
	default:
		return
	}
	t = tokens{input: u.Input, output: u.Output, cacheRead: u.CacheRead,
		cacheWrite5m: u.CacheWrite - u.Cttl.Ephemeral1h, cacheWrite1h: u.Cttl.Ephemeral1h}
	if t.cacheWrite5m < 0 {
		t.cacheWrite5m, t.cacheWrite1h = u.CacheWrite, 0
	}
	if t == (tokens{}) && u.Cost.Total == 0 {
		return
	}
	s = spend{input: u.Cost.Input, output: u.Cost.Output, cacheRead: u.Cost.CacheRead, cacheWrite: u.Cost.CacheWrite}
	total = u.Cost.Total
	if total == 0 && t != (tokens{}) {
		s = priceOf(model).spend(t)
		total = s.total()
	}
	return "omp:" + e.ID + ":" + e.Timestamp, model, unixMilli(e.Timestamp), t, s, total, tm, true
}

type claudeUsage struct {
	Input         int64 `json:"input_tokens"`
	Output        int64 `json:"output_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	Creation      struct {
		Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
		Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

type claudeLine struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Message   *struct {
		ID    string       `json:"id"`
		Model string       `json:"model"`
		Usage *claudeUsage `json:"usage"`
	} `json:"message"`
}

func claudeRequest(line []byte) (key, model string, ts int64, t tokens, s spend, total float64, ok bool) {
	if !bytes.Contains(line, usageMark) {
		return
	}
	var e claudeLine
	if json.Unmarshal(line, &e) != nil || e.Type != "assistant" || e.Message == nil || e.Message.Usage == nil || e.Message.ID == "" {
		return
	}
	u := e.Message.Usage
	t = tokens{input: u.Input, output: u.Output, cacheRead: u.CacheRead,
		cacheWrite5m: u.Creation.Ephemeral5m, cacheWrite1h: u.Creation.Ephemeral1h}
	if t.cacheWrite5m+t.cacheWrite1h == 0 {
		t.cacheWrite5m = u.CacheCreation
	}
	if t == (tokens{}) {
		return
	}
	s = priceOf(e.Message.Model).spend(t)
	return "claude:" + e.Message.ID, e.Message.Model, unixMilli(e.Timestamp), t, s, s.total(), true
}

func parseClaude(ctx context.Context, tx *sql.Tx, f archivedFile, kind string, line []byte, _ map[string]bool) error {
	key, model, ts, t, s, total, ok := claudeRequest(line)
	if !ok {
		return nil
	}
	return insertRequest(ctx, tx, key, f, kind, model, ts, t, s, total, timing{})
}

type decisionData struct {
	V            int    `json:"v"`
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Intervention string `json:"intervention"`
	Version      string `json:"version"`
	Variant      string `json:"variant"`
	Agent        struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"agent"`
	Input      json.RawMessage `json:"input"`
	Action     json.RawMessage `json:"action"`
	Classifier json.RawMessage `json:"classifier"`
	Links      json.RawMessage `json:"links"`
}

type outcomeData struct {
	Decision string          `json:"decision"`
	Kind     string          `json:"kind"`
	Signals  json.RawMessage `json:"signals"`
}

func ingestCustom(ctx context.Context, tx *sql.Tx, f archivedFile, e ompLine, retired map[string]bool) error {
	if e.CustomType != decisionType && e.CustomType != outcomeType {
		return nil
	}
	ts := unixMilli(e.Timestamp)
	data, err := redactJSON(e.Data)
	if err != nil {
		return nil
	}
	switch e.CustomType {
	case decisionType:
		var d decisionData
		if json.Unmarshal(data, &d) != nil || d.ID == "" {
			return nil
		}
		if retired[d.Intervention] {
			return nil
		}
		var action struct {
			Tier  string `json:"tier"`
			Model string `json:"model"`
		}
		_ = json.Unmarshal(d.Action, &action)
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO decision(id, v, kind, intervention, version, variant, harness, session, file, ts,
			agent_kind, agent_id, agent_name, tier, model, input, action, classifier, links, raw)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			d.ID, d.V, d.Kind, d.Intervention, d.Version, d.Variant, f.harness, f.session, f.rel, ts,
			d.Agent.Kind, d.Agent.ID, d.Agent.Name, action.Tier, action.Model,
			jsonText(d.Input, "{}"), jsonText(d.Action, "{}"), jsonText(d.Classifier, "{}"), jsonText(d.Links, "{}"), string(data))
		return err
	case outcomeType:
		var o outcomeData
		if json.Unmarshal(data, &o) != nil || o.Decision == "" {
			return nil
		}
		if len(retired) > 0 {
			_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO outcome(key, decision, kind, signals, ts)
				SELECT ?,?,?,?,? WHERE EXISTS (SELECT 1 FROM decision WHERE id = ?)`,
				e.ID+":"+e.Timestamp, o.Decision, o.Kind, jsonText(o.Signals, "{}"), ts, o.Decision)
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO outcome(key, decision, kind, signals, ts) VALUES(?,?,?,?,?)`,
			e.ID+":"+e.Timestamp, o.Decision, o.Kind, jsonText(o.Signals, "{}"), ts)
		return err
	}
	return nil
}

func jsonText(raw json.RawMessage, empty string) string {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return empty
	}
	return string(raw)
}

type configFile struct {
	Sha           string   `json:"sha"`
	Retired       []string `json:"retired"`
	Interventions []struct {
		ID      string          `json:"id"`
		Kind    string          `json:"kind"`
		Version string          `json:"version"`
		Config  json.RawMessage `json:"config"`
	} `json:"interventions"`
}

// registerInterventions reads config.json. Each listed (id, version) is current: a version the
// ledger has not seen gets a row, one it saw before is reopened, and every other version of that id
// ends. An absent id ends its open row while keeping its data. An id listed in retired is deleted
// from intervention, decision and outcome. A missing file deletes nothing and skips nothing.
func (l *Ledger) registerInterventions(ctx context.Context, state string) (int, map[string]bool, error) {
	raw, err := os.ReadFile(ConfigPath(state))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, fmt.Errorf("cost config: %w", err)
	}
	var cfg configFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return 0, nil, fmt.Errorf("cost config %s: %w", ConfigPath(state), err)
	}
	retired := make(map[string]bool, len(cfg.Retired))
	for _, id := range cfg.Retired {
		if id != "" {
			retired[id] = true
		}
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	open := map[string]string{}
	rows, err := tx.QueryContext(ctx, `SELECT id, version FROM intervention WHERE ended IS NULL`)
	if err != nil {
		return 0, nil, err
	}
	for rows.Next() {
		var id, version string
		if err := rows.Scan(&id, &version); err != nil {
			rows.Close()
			return 0, nil, err
		}
		open[id] = version
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, nil, err
	}
	rows.Close()
	at := now().UnixMilli()
	opened := 0
	listed := map[string]bool{}
	for _, iv := range cfg.Interventions {
		if iv.ID == "" || retired[iv.ID] {
			continue
		}
		listed[iv.ID] = true
		if v, ok := open[iv.ID]; ok && v == iv.Version {
			continue
		}
		canon, err := canonicalJSON(iv.Config)
		if err != nil {
			return 0, nil, fmt.Errorf("cost config %s: %w", iv.ID, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE intervention SET ended = ? WHERE id = ? AND ended IS NULL`, at, iv.ID); err != nil {
			return 0, nil, err
		}
		res, err := tx.ExecContext(ctx, `UPDATE intervention SET ended = NULL WHERE id = ? AND version = ?`, iv.ID, iv.Version)
		if err != nil {
			return 0, nil, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO intervention(id, version, kind, config, sha, started) VALUES(?,?,?,?,?,?)`,
				iv.ID, iv.Version, iv.Kind, canon, cfg.Sha, at); err != nil {
				return 0, nil, err
			}
		}
		opened++
	}
	for id := range open {
		if !listed[id] && !retired[id] {
			if _, err := tx.ExecContext(ctx, `UPDATE intervention SET ended = ? WHERE id = ? AND ended IS NULL`, at, id); err != nil {
				return 0, nil, err
			}
		}
	}
	for id := range retired {
		if _, err := tx.ExecContext(ctx, `DELETE FROM outcome WHERE decision IN (SELECT id FROM decision WHERE intervention = ?)`, id); err != nil {
			return 0, nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM decision WHERE intervention = ?`, id); err != nil {
			return 0, nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM intervention WHERE id = ?`, id); err != nil {
			return 0, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return opened, retired, nil
}

// canonicalJSON re-encodes raw with sorted keys, so key order never counts as a change.
func canonicalJSON(raw json.RawMessage) (string, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return "null", nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return "", err
	}
	b, err := json.Marshal(v)
	return string(b), err
}
