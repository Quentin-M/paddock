package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/Quentin-M/paddock/judge"
)

// DatasetRow is one decision with its outcomes, every string passed through the judge's
// credential redaction.
type DatasetRow struct {
	ID           string           `json:"id"`
	Kind         string           `json:"kind"`
	Intervention string           `json:"intervention"`
	Variant      string           `json:"variant"`
	Harness      string           `json:"harness"`
	Session      string           `json:"session"`
	TS           int64            `json:"ts"`
	Decision     json.RawMessage  `json:"decision"`
	Outcomes     []DatasetOutcome `json:"outcomes"`
}

// DatasetOutcome is one outcome entry of a decision.
type DatasetOutcome struct {
	TS      int64           `json:"ts"`
	Signals json.RawMessage `json:"signals"`
}

// Dataset writes one JSON line per decision of kind (all kinds when empty) from since, oldest
// first, with its outcomes.
func (l *Ledger) Dataset(ctx context.Context, w io.Writer, kind string, since time.Time) error {
	rows, err := l.db.QueryContext(ctx, `SELECT id, kind, intervention, variant, harness, session, ts, raw FROM decision
		WHERE (? = '' OR kind = ?) AND ts >= ? ORDER BY ts, id`, kind, kind, sinceMillis(since))
	if err != nil {
		return err
	}
	var all []DatasetRow
	for rows.Next() {
		var r DatasetRow
		var raw string
		if err := rows.Scan(&r.ID, &r.Kind, &r.Intervention, &r.Variant, &r.Harness, &r.Session, &r.TS, &raw); err != nil {
			rows.Close()
			return err
		}
		if r.Decision, err = redactJSON([]byte(raw)); err != nil {
			rows.Close()
			return err
		}
		r.Outcomes = []DatasetOutcome{}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	at := map[string]int{}
	for i, r := range all {
		at[r.ID] = i
	}
	orows, err := l.db.QueryContext(ctx, `SELECT o.decision, o.ts, o.signals FROM outcome o JOIN decision d ON d.id = o.decision
		WHERE (? = '' OR d.kind = ?) AND d.ts >= ? ORDER BY o.ts, o.rowid`, kind, kind, sinceMillis(since))
	if err != nil {
		return err
	}
	for orows.Next() {
		var id, signals string
		var o DatasetOutcome
		if err := orows.Scan(&id, &o.TS, &signals); err != nil {
			orows.Close()
			return err
		}
		if o.Signals, err = redactJSON([]byte(signals)); err != nil {
			orows.Close()
			return err
		}
		all[at[id]].Outcomes = append(all[at[id]].Outcomes, o)
	}
	if err := orows.Err(); err != nil {
		return err
	}
	orows.Close()
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, r := range all {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return nil
}

// redactJSON redacts every string in a JSON document, keys included, and keeps its structure.
func redactJSON(raw []byte) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(redactValue(v)); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}

func redactValue(v any) any {
	switch x := v.(type) {
	case string:
		return judge.Redact(x)
	case []any:
		for i := range x {
			x[i] = redactValue(x[i])
		}
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[judge.Redact(k)] = redactValue(e)
		}
		return out
	}
	return v
}
