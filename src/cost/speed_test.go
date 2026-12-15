package cost

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

func timedAssistant(id, ts, model string, output int, duration, ttft float64) string {
	msg := m{"role": "assistant", "provider": "gw", "model": model, "content": []any{},
		"usage": ompUsageOf(1, output, 0, 0, 0, m{"total": 0.5})}
	if duration > 0 {
		msg["duration"], msg["ttft"] = duration, ttft
	}
	return js(m{"type": "message", "id": id, "timestamp": ts, "message": msg})
}

func speedFixture(f *fixture) {
	f.put(ompMain,
		timedAssistant("a", "2026-12-09T10:00:01.000Z", "fast", 800, 10000, 2000),
		timedAssistant("b", "2026-12-09T10:00:02.000Z", "fast", 750, 5500, 500),
		timedAssistant("c", "2026-12-09T10:00:03.000Z", "fast", 600, 4000, 1000),
		timedAssistant("d", "2026-12-09T10:00:04.000Z", "fast", 100, 1400, 1000),
		timedAssistant("e", "2026-12-09T10:00:05.000Z", "fast", 49, 10000, 1000),
		timedAssistant("f", "2026-12-09T10:00:06.000Z", "fast", 900, 0, 0),
		timedAssistant("g", "2026-12-09T10:00:07.000Z", "slow", 100, 20000, 0),
		timedAssistant("h", "2026-12-09T10:00:08.000Z", "buffered", 3000, 10000, 9400),
	)
	f.put(ompSub,
		timedAssistant("s1", "2026-12-09T10:05:00.000Z", "gemini", 300, 4000, 1000),
		timedAssistant("s2", "2026-12-09T10:05:01.000Z", "gemini", 600, 5000, 1000),
		timedAssistant("s3", "2026-12-09T10:05:02.000Z", "gemini", 900, 4000, 1000),
	)
	f.put(claudeMain, claudeAssistant("msg_1", "2026-12-09T11:00:00.000Z", "claude-opus-5-5", m{"input_tokens": 1, "output_tokens": 500}))
}

type speedRow struct {
	duration, ttft, tps sql.NullFloat64
}

func TestDecodeSpeedIsStoredOnlyForCallsLongEnoughToMeasure(t *testing.T) {
	f := newFixture(t)
	speedFixture(f)
	f.ingest()
	l := f.ledger()
	rows, err := l.db.Query(`SELECT key, duration_ms, ttft_ms, decode_tps FROM request`)
	must(t, err)
	defer rows.Close()
	got := map[string]speedRow{}
	for rows.Next() {
		var key string
		var r speedRow
		must(t, rows.Scan(&key, &r.duration, &r.ttft, &r.tps))
		got[key] = r
	}
	v := func(x float64) sql.NullFloat64 { return sql.NullFloat64{Float64: x, Valid: true} }
	none := sql.NullFloat64{}
	ts := ":2026-12-09T10:00:0"
	want := map[string]speedRow{
		"omp:a" + ts + "1.000Z": {v(10000), v(2000), v(100)},
		"omp:b" + ts + "2.000Z": {v(5500), v(500), v(150)},
		"omp:c" + ts + "3.000Z": {v(4000), v(1000), v(200)},
		"omp:d" + ts + "4.000Z": {v(1400), v(1000), none},
		"omp:e" + ts + "5.000Z": {v(10000), v(1000), none},
		"omp:f" + ts + "6.000Z": {none, none, none},
		"omp:g" + ts + "7.000Z": {v(20000), v(0), v(5)},
		"omp:h" + ts + "8.000Z": {v(10000), v(9400), none},
		"claude:msg_1":          {none, none, none},
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %+v, want %+v", k, got[k], w)
		}
	}
}

func TestReportGivesTTFTAndDecodePercentilesPerModelAndAgent(t *testing.T) {
	f := newFixture(t)
	speedFixture(f)
	f.ingest()
	l := f.ledger()
	f64 := func(x float64) *float64 { return &x }
	type speed struct {
		Key            string
		TTFT, P50, P10 *float64
		TimedN         int
	}
	read := func(by string) map[string]speed {
		r, err := l.Report(ctx, by, time.Time{})
		must(t, err)
		out := map[string]speed{}
		for _, s := range r.Rows.([]SpendRow) {
			out[s.Key] = speed{s.Key, s.TTFTP50, s.DecodeP50, s.DecodeP10, s.TimedN}
		}
		return out
	}
	eq := func(a, b *float64) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }
	check := func(by, key string, want speed) {
		t.Helper()
		got, ok := read(by)[key]
		if !ok || got.TimedN != want.TimedN || !eq(got.TTFT, want.TTFT) || !eq(got.P50, want.P50) || !eq(got.P10, want.P10) {
			t.Errorf("by %s %s = %+v, want %+v", by, key, got, want)
		}
	}
	// fast: decode 100, 150, 200 -> p50 150, p10 100; ttft 2000 500 1000 1000 1000 -> p50 1000
	check(ByModel, "gw/fast", speed{TTFT: f64(1000), P50: f64(150), P10: f64(100), TimedN: 3})
	check(ByModel, "gw/slow", speed{TTFT: f64(0), P50: f64(5), P10: f64(5), TimedN: 1})
	// gemini: 100, 150, 300 tok/s
	check(ByModel, "gw/gemini", speed{TTFT: f64(1000), P50: f64(150), P10: f64(100), TimedN: 3})
	check(ByModel, "claude-opus-5-5", speed{})
	// omp main: fast (3 timed) + slow (1): 5 100 150 200 -> p50 100, p10 5
	check(ByAgent, "omp/main", speed{TTFT: f64(1000), P50: f64(100), P10: f64(5), TimedN: 4})
	check(ByAgent, "omp/sub", speed{TTFT: f64(1000), P50: f64(150), P10: f64(100), TimedN: 3})

	r, err := l.Report(ctx, ByModel, time.Time{})
	must(t, err)
	var out strings.Builder
	must(t, r.WriteText(&out))
	for _, col := range []string{"TTFT-P50", "DECODE-P50", "DECODE-P10", "N-TIMED"} {
		if !strings.Contains(out.String(), col) {
			t.Errorf("model table lacks %s:\n%s", col, out.String())
		}
	}
	day, err := l.Report(ctx, ByDay, time.Time{})
	must(t, err)
	out.Reset()
	must(t, day.WriteText(&out))
	if strings.Contains(out.String(), "DECODE") {
		t.Errorf("day table has decode columns:\n%s", out.String())
	}
}

func TestSubagentDecodeP50IsPerModelOverSubagentRequests(t *testing.T) {
	f := newFixture(t)
	speedFixture(f)
	f.ingest()
	got, err := f.ledger().SubagentDecodeP50(ctx)
	must(t, err)
	if len(got) != 1 || got["gw/gemini"] != 150 {
		t.Errorf("SubagentDecodeP50 = %v, want only gw/gemini at 150", got)
	}
}
