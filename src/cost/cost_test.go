package cost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/memory"
)

var ctx = context.Background()

type fixture struct {
	t     *testing.T
	state string
}

// newFixture is a state dir over a scratch HOME, so the archive reads only what the test writes.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", "")
	return &fixture{t: t, state: t.TempDir()}
}

func (f *fixture) put(rel string, lines ...string) {
	f.t.Helper()
	p := memory.DiskPath(rel)
	must(f.t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(f.t, os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
}

func (f *fixture) append(rel string, raw string) {
	f.t.Helper()
	fh, err := os.OpenFile(memory.DiskPath(rel), os.O_APPEND|os.O_WRONLY, 0)
	must(f.t, err)
	_, err = fh.WriteString(raw)
	must(f.t, err)
	must(f.t, fh.Close())
}

func (f *fixture) ingest() Stats {
	f.t.Helper()
	st, err := Ingest(ctx, f.state)
	must(f.t, err)
	if len(st.Failed) > 0 {
		f.t.Fatalf("ingest failed: %v", st.Failed)
	}
	return st
}

func (f *fixture) ledger() *Ledger {
	f.t.Helper()
	l, err := Open(f.state)
	must(f.t, err)
	f.t.Cleanup(func() { l.Close() })
	return l
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func js(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

type m = map[string]any

func ompAssistant(id, ts, model string, usage m) string {
	return js(m{"type": "message", "id": id, "timestamp": ts, "message": m{"role": "assistant", "model": model, "usage": usage, "content": []any{}}})
}

func ompUsageOf(in, out, cr, cw, cw1h int, cost m) m {
	return m{"input": in, "output": out, "cacheRead": cr, "cacheWrite": cw, "cost": cost, "cttl": m{"ephemeral1h": cw1h}}
}

func ompCustom(id, ts, customType string, data m) string {
	return js(m{"type": "custom", "customType": customType, "id": id, "timestamp": ts, "data": data})
}

func decision(id, kind, intervention, variant, model, tier string) m {
	return m{"v": 1, "id": id, "kind": kind, "intervention": intervention, "variant": variant,
		"agent": m{"kind": "main", "id": "", "name": "main"},
		"input": m{"task": "fix it"}, "action": m{"model": model, "tier": tier}}
}

func outcome(decisionID, kind string, signals m) m {
	return m{"v": 1, "decision": decisionID, "kind": kind, "signals": signals}
}

func claudeAssistant(msgID, ts, model string, usage m) string {
	return js(m{"type": "assistant", "timestamp": ts, "message": m{"id": msgID, "model": model, "role": "assistant", "usage": usage}})
}

const (
	ompMain    = "omp/agent/sessions/--w--/2026-12-09T10-00-00-000Z_01aaa.jsonl"
	ompSub     = "omp/agent/sessions/--w--/2026-12-09T10-00-00-000Z_01aaa/Task1.jsonl"
	ompAdvisor = "omp/agent/sessions/--w--/2026-12-09T10-00-00-000Z_01aaa/__advisor.reviewer.jsonl"
	claudeMain = "claude/projects/-w/s1.jsonl"
	claudeSub  = "claude/projects/-w/s1/subagents/agent-x.jsonl"
)

func (f *fixture) transcripts() {
	f.put(ompMain,
		js(m{"type": "session", "id": "01aaa", "timestamp": "2026-12-09T10:00:00.000Z"}),
		ompAssistant("a1", "2026-12-09T10:00:01.000Z", "claude-opus-5-5",
			ompUsageOf(4, 314, 23199, 44396, 40000, m{"input": 0.0625, "output": 0.125, "cacheRead": 0.25, "cacheWrite": 0.5, "total": 0.9375})),
		js(m{"type": "model_usage", "id": "u1", "timestamp": "2026-12-09T10:00:02.000Z", "purpose": "title-fork", "model": "gemini-4-hydrogen",
			"usage": ompUsageOf(429, 22, 67595, 0, 0, m{"input": 0.015625, "output": 0.03125, "cacheRead": 0, "cacheWrite": 0, "total": 0.046875})}),
		js(m{"type": "message", "id": "t1", "timestamp": "2026-12-09T10:00:03.000Z", "message": m{"role": "toolResult", "content": "usage decision paddock.decision"}}),
		ompCustom("c1", "2026-12-09T10:00:04.000Z", "paddock.decision", decision("d0", "guard.cap", "guard.cap/1", "cap", "", "")),
	)
	f.put(ompSub,
		ompAssistant("s1", "2026-12-10T08:00:00.000Z", "gemini-4-neon",
			ompUsageOf(10, 20, 100, 200, 0, m{"input": 0.5, "output": 0.5, "cacheRead": 0.25, "cacheWrite": 0.25, "total": 1.5})),
	)
	f.put(ompAdvisor,
		ompAssistant("v1", "2026-12-10T09:00:00.000Z", "claude-opus-5-5",
			ompUsageOf(1, 2, 3, 4, 0, m{"input": 1, "output": 1, "cacheRead": 1, "cacheWrite": 1, "total": 4})),
	)
	f.put(claudeMain,
		claudeAssistant("msg_1", "2026-12-09T11:00:00.000Z", "claude-opus-5-5", m{"input_tokens": 100, "output_tokens": 10, "cache_read_input_tokens": 1000,
			"cache_creation_input_tokens": 5000, "cache_creation": m{"ephemeral_5m_input_tokens": 2000, "ephemeral_1h_input_tokens": 3000}}),
		claudeAssistant("msg_1", "2026-12-09T11:00:01.000Z", "claude-opus-5-5", m{"input_tokens": 100, "output_tokens": 50, "cache_read_input_tokens": 1000,
			"cache_creation_input_tokens": 5000, "cache_creation": m{"ephemeral_5m_input_tokens": 2000, "ephemeral_1h_input_tokens": 3000}}),
		claudeAssistant("msg_3", "2026-12-09T12:00:00.000Z", "claude-mystery-1", m{"input_tokens": 5, "output_tokens": 5}),
		js(m{"type": "user", "timestamp": "2026-12-09T12:00:01.000Z", "message": m{"role": "user", "content": "usage"}}),
	)
	f.put(claudeSub,
		claudeAssistant("msg_2", "2026-12-10T10:00:00.000Z", "claude-fable-5-2", m{"input_tokens": 10, "output_tokens": 20, "cache_creation_input_tokens": 1000}),
	)
}

func approx(t *testing.T, what string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

type requestRow struct {
	harness, session, kind, model                   string
	ts                                              int64
	input, output, cacheRead, write5m, write1h, ctx int64
	cost                                            float64
}

func (l *Ledger) requests(t *testing.T) map[string]requestRow {
	t.Helper()
	rows, err := l.db.Query(`SELECT key, harness, session, agent_kind, model, ts, input, output, cache_read, cache_write_5m, cache_write_1h,
		context_tokens, cost_usd FROM request`)
	must(t, err)
	defer rows.Close()
	out := map[string]requestRow{}
	for rows.Next() {
		var key string
		var r requestRow
		must(t, rows.Scan(&key, &r.harness, &r.session, &r.kind, &r.model, &r.ts, &r.input, &r.output, &r.cacheRead, &r.write5m, &r.write1h, &r.ctx, &r.cost))
		out[key] = r
	}
	must(t, rows.Err())
	return out
}

func rowCount(t *testing.T, l *Ledger, table string) int {
	t.Helper()
	n, err := count(ctx, l.db, table)
	must(t, err)
	return n
}

func ms(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		panic(err)
	}
	return t.UnixMilli()
}

func TestIngestPricesBothHarnessesOnce(t *testing.T) {
	f := newFixture(t)
	f.transcripts()
	st := f.ingest()
	if st.Requests != 7 || st.Decisions != 1 || st.Outcomes != 0 {
		t.Fatalf("first ingest = %+v, want 7 requests, 1 decision", st)
	}
	l := f.ledger()
	got := l.requests(t)
	want := map[string]requestRow{
		"omp:a1:2026-12-09T10:00:01.000Z": {"omp", "01aaa", "main", "claude-opus-5-5", ms("2026-12-09T10:00:01Z"), 4, 314, 23199, 4396, 40000, 4 + 23199 + 44396, 0.9375},
		"omp:u1:2026-12-09T10:00:02.000Z": {"omp", "01aaa", "main", "gemini-4-hydrogen", ms("2026-12-09T10:00:02Z"), 429, 22, 67595, 0, 0, 429 + 67595, 0.046875},
		"omp:s1:2026-12-10T08:00:00.000Z": {"omp", "01aaa", "sub", "gemini-4-neon", ms("2026-12-10T08:00:00Z"), 10, 20, 100, 200, 0, 310, 1.5},
		"omp:v1:2026-12-10T09:00:00.000Z": {"omp", "01aaa", "advisor", "claude-opus-5-5", ms("2026-12-10T09:00:00Z"), 1, 2, 3, 4, 0, 8, 4},
		"claude:msg_1":                    {"claude", "s1", "main", "claude-opus-5-5", ms("2026-12-09T11:00:00Z"), 100, 50, 1000, 2000, 3000, 6100, 0.0356},
		"claude:msg_3":                    {"claude", "s1", "main", "claude-mystery-1", ms("2026-12-09T12:00:00Z"), 5, 5, 0, 0, 0, 5, 0},
		"claude:msg_2":                    {"claude", "s1", "sub", "claude-fable-5-2", ms("2026-12-10T10:00:00Z"), 10, 20, 0, 1000, 0, 1010, 0.01088},
	}
	if len(got) != len(want) {
		t.Fatalf("requests = %d rows, want %d: %+v", len(got), len(want), got)
	}
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			t.Errorf("missing request %s", k)
			continue
		}
		approx(t, k+" cost", g.cost, w.cost)
		g.cost, w.cost = 0, 0
		if g != w {
			t.Errorf("%s = %+v, want %+v", k, g, w)
		}
	}

	again := f.ingest()
	if again.Requests+again.Decisions+again.Outcomes+again.Interventions != 0 || again.Bytes != 0 || again.Files != 0 {
		t.Errorf("second ingest = %+v, want nothing", again)
	}
	if n := rowCount(t, l, "request"); n != 7 {
		t.Errorf("requests after re-ingest = %d, want 7", n)
	}
}

func TestIngestReadsOnlyAppendedCompleteLines(t *testing.T) {
	f := newFixture(t)
	f.transcripts()
	f.ingest()
	l := f.ledger()
	line := claudeAssistant("msg_9", "2026-12-11T00:00:00.000Z", "claude-sonnet-5-5", m{"input_tokens": 1000, "output_tokens": 100, "cache_read_input_tokens": 10000})
	f.append(claudeMain, line[:20])
	if st := f.ingest(); st.Requests != 0 {
		t.Fatalf("half a line ingested: %+v", st)
	}
	f.append(claudeMain, line[20:]+"\n")
	st := f.ingest()
	if st.Requests != 1 || st.Files != 1 {
		t.Fatalf("appended line: %+v, want 1 request in 1 file", st)
	}
	r := l.requests(t)["claude:msg_9"]
	approx(t, "sonnet cost", r.cost, (1000*2+100*10+10000*0.1)/1e6)
	if rowCount(t, l, "request") != 8 {
		t.Errorf("request rows = %d, want 8", rowCount(t, l, "request"))
	}
}

func TestClaudeDedupeKeepsHighestOutput(t *testing.T) {
	f := newFixture(t)
	f.put(claudeMain,
		claudeAssistant("msg_1", "2026-12-09T11:00:01.000Z", "claude-opus-5-5", m{"input_tokens": 100, "output_tokens": 50}),
		claudeAssistant("msg_1", "2026-12-09T11:00:00.000Z", "claude-opus-5-5", m{"input_tokens": 100, "output_tokens": 10}),
	)
	f.ingest()
	l := f.ledger()
	got := l.requests(t)
	if len(got) != 1 || got["claude:msg_1"].output != 50 {
		t.Fatalf("requests = %+v, want one with output 50", got)
	}
	approx(t, "cost", got["claude:msg_1"].cost, (100*4+50*20)/1e6)
}

type armFixture struct{ lines []string }

func (a *armFixture) decision(id, intervention, variant, model, tier string) {
	a.lines = append(a.lines, ompCustom("c-"+id, "2026-12-09T10:10:00.000Z", "paddock.decision", decision(id, "route", intervention, variant, model, tier)))
}

func (a *armFixture) outcome(id, at string, signals m) {
	a.lines = append(a.lines, ompCustom(fmt.Sprintf("o-%s-%d", id, len(a.lines)), "2026-12-09T"+at+".000Z", "paddock.outcome", outcome(id, "route", signals)))
}

func tests(ran, passed bool) m { return m{"ran": ran, "passed": passed, "command": "go test"} }

func routeFixture(f *fixture) {
	var a armFixture
	const cheap, big = "agentgateway/gemini-4-hydrogen", "agentgateway/claude-opus-5-5"
	for _, id := range []string{"d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8", "d9", "d13"} {
		a.decision(id, "route/1", cheap, cheap, "routine")
	}
	a.decision("d10", "route/1", "other", "other", "standard")
	a.decision("d11", "route/1", big, big, "routine")
	a.decision("d12", "route/2", cheap, cheap, "routine")
	a.outcome("d1", "10:20:00", m{"exit_code": 0, "tests": tests(true, true), "cost_usd": 0.5})
	a.outcome("d2", "10:20:00", m{"exit_code": 0, "tests": tests(true, false), "cost_usd": 0.25})
	a.outcome("d3", "10:20:00", m{"exit_code": 0, "cost_usd": 0.125})
	a.outcome("d4", "10:20:00", m{"exit_code": 0, "tests": tests(true, true), "cost_usd": 0.0625})
	a.outcome("d4", "10:30:00", m{"rejected_by": "d5"})
	a.outcome("d5", "10:20:00", m{"exit_code": 0, "reviewer": "PASS", "cost_usd": 1})
	a.outcome("d5", "10:30:00", m{"manual": "reject"})
	a.outcome("d5", "10:40:00", m{"manual": "accept"})
	a.outcome("d7", "10:20:00", m{"exit_code": 0, "tests": tests(true, true), "cost_usd": 0.03125, "rejected_by": "d9"})
	a.outcome("d7", "10:30:00", m{"manual": "accept"})
	a.outcome("d8", "10:20:00", m{"exit_code": 1, "tests": tests(true, true), "cost_usd": 2})
	a.outcome("d9", "10:20:00", m{"exit_code": 0, "reviewer": "PASS", "cost_usd": 4})
	a.outcome("d13", "10:20:00", m{"retry_failure": true, "retry_error": "child died", "cost_usd": 0.0078125})
	a.outcome("d10", "10:20:00", m{"exit_code": 0, "tests": tests(true, true), "cost_usd": 8})
	a.outcome("d11", "10:20:00", m{"exit_code": 0, "tests": tests(true, true), "cost_usd": 16})
	a.outcome("d11", "10:21:00", m{"aborted": false, "retry_failure": false})
	a.outcome("d12", "10:20:00", m{"exit_code": 0, "tests": tests(true, true), "cost_usd": 32})
	f.put(ompMain, a.lines[:13]...)
	f.put(ompSub, a.lines[13:]...)
}

func TestArmStatsCountsVerifiedPassedAndCostPerModel(t *testing.T) {
	f := newFixture(t)
	routeFixture(f)
	f.ingest()
	l := f.ledger()
	got, err := l.ArmStats(ctx, "route/1", "routine")
	must(t, err)
	const cheap, big = "agentgateway/gemini-4-hydrogen", "agentgateway/claude-opus-5-5"
	want := map[string]ArmStat{
		cheap: {N: 10, Verified: 8, Passed: 3, CostUSD: 0.5 + 0.25 + 0.125 + 0.0625 + 1 + 0.03125 + 2 + 4 + 0.0078125},
		big:   {N: 1, Verified: 1, Passed: 1, CostUSD: 16},
	}
	if len(got) != len(want) {
		t.Fatalf("ArmStats = %+v, want %+v", got, want)
	}
	for model, w := range want {
		if got[model] != w {
			t.Errorf("%s = %+v, want %+v", model, got[model], w)
		}
	}
	none, err := l.ArmStats(ctx, "route/9", "routine")
	must(t, err)
	if len(none) != 0 {
		t.Errorf("unknown intervention = %+v, want none", none)
	}
}

func TestInterventionRowsFollowConfigVersions(t *testing.T) {
	f := newFixture(t)
	clock := time.UnixMilli(1_000_000)
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = time.Now })
	type entry struct{ id, kind, version, config string }
	write := func(sha string, entries ...entry) {
		var interventions []m
		for _, e := range entries {
			interventions = append(interventions, m{"id": e.id, "kind": e.kind, "version": e.version, "config": json.RawMessage(e.config)})
		}
		must(t, os.MkdirAll(filepath.Join(f.state, "cost"), 0o700))
		must(t, os.WriteFile(ConfigPath(f.state), []byte(js(m{"sha": sha, "interventions": interventions})), 0o600))
	}
	type row struct {
		ID, Version, Kind, Config, Sha string
		Started                        int64
		Ended                          *int64
	}
	rows := func() []row {
		l := f.ledger()
		rs, err := l.db.Query(`SELECT id, version, kind, config, sha, started, ended FROM intervention ORDER BY seq`)
		must(t, err)
		defer rs.Close()
		var out []row
		for rs.Next() {
			var r row
			must(t, rs.Scan(&r.ID, &r.Version, &r.Kind, &r.Config, &r.Sha, &r.Started, &r.Ended))
			out = append(out, r)
		}
		return out
	}
	check := func(step string, got, want []row) {
		t.Helper()
		if js(got) != js(want) {
			t.Fatalf("%s:\n got %s\nwant %s", step, js(got), js(want))
		}
	}
	i64 := func(v int64) *int64 { return &v }
	cap4096 := entry{"guard.cap/1", "guard.cap", "aaaaaaaaaaaa", `{"head":4096,"tail":4096}`}
	cap2048 := entry{"guard.cap/1", "guard.cap", "bbbbbbbbbbbb", `{"head":4096,"tail":2048}`}
	routing := entry{"route/1", "route", "cccccccccccc", `{"agents":["task"]}`}
	row4096 := func(ended *int64) row {
		return row{"guard.cap/1", "aaaaaaaaaaaa", "guard.cap", `{"head":4096,"tail":4096}`, "sha1", 1_000_000, ended}
	}

	write("sha1", cap4096)
	if st := f.ingest(); st.Interventions != 1 {
		t.Fatalf("first config opened %d, want 1", st.Interventions)
	}
	check("first", rows(), []row{row4096(nil)})

	clock = time.UnixMilli(2_000_000)
	write("sha2", cap4096)
	if st := f.ingest(); st.Interventions != 0 {
		t.Fatalf("a new sha alone opened %d rows, want 0", st.Interventions)
	}
	check("same version", rows(), []row{row4096(nil)})

	clock = time.UnixMilli(3_000_000)
	write("sha3", cap2048, routing)
	if st := f.ingest(); st.Interventions != 2 {
		t.Fatalf("changed config opened %d, want 2", st.Interventions)
	}
	row2048 := func(ended *int64) row {
		return row{"guard.cap/1", "bbbbbbbbbbbb", "guard.cap", `{"head":4096,"tail":2048}`, "sha3", 3_000_000, ended}
	}
	check("changed", rows(), []row{
		row4096(i64(3_000_000)),
		row2048(nil),
		{"route/1", "cccccccccccc", "route", `{"agents":["task"]}`, "sha3", 3_000_000, nil},
	})

	clock = time.UnixMilli(4_000_000)
	write("sha4", cap2048)
	f.ingest()
	check("dropped", rows(), []row{
		row4096(i64(3_000_000)),
		row2048(nil),
		{"route/1", "cccccccccccc", "route", `{"agents":["task"]}`, "sha3", 3_000_000, i64(4_000_000)},
	})

	clock = time.UnixMilli(5_000_000)
	write("sha5", cap4096)
	if st := f.ingest(); st.Interventions != 1 {
		t.Fatalf("returning to a seen version opened %d, want 1", st.Interventions)
	}
	check("reverted", rows(), []row{
		row4096(nil),
		row2048(i64(5_000_000)),
		{"route/1", "cccccccccccc", "route", `{"agents":["task"]}`, "sha3", 3_000_000, i64(4_000_000)},
	})
}

func TestReportBuildsExactFiguresFromTheLedger(t *testing.T) {
	f := newFixture(t)
	f.transcripts()
	f.ingest()
	l := f.ledger()

	r, err := l.Report(ctx, ByDay, time.Time{})
	must(t, err)
	var buf bytes.Buffer
	must(t, r.WriteJSON(&buf))
	var day struct {
		By   string
		Rows []SpendRow
	}
	must(t, json.Unmarshal(buf.Bytes(), &day))
	if day.By != "day" || len(day.Rows) != 2 {
		t.Fatalf("report = %s", buf.String())
	}
	d9, d10 := day.Rows[0], day.Rows[1]
	if d9.Key != "2026-12-09" || d9.Requests != 4 || d9.Input != 4+429+100+5 || d9.Output != 314+22+50+5 ||
		d9.CacheRead != 23199+67595+1000 || d9.CacheWrite5m != 4396+2000 || d9.CacheWrite1h != 40000+3000 {
		t.Errorf("12-09 tokens = %+v", d9)
	}
	approx(t, "12-09 cost", d9.CostUSD, 0.9375+0.046875+0.0356)
	approx(t, "12-09 input $", d9.CostInputUSD, 0.0625+0.015625+100*4/1e6+5*0)
	approx(t, "12-09 write $", d9.CostCacheWriteUSD, 0.5+(2000*5+3000*8)/1e6)
	if d9.ContextP50 != 6100 || d9.ContextP90 != 429+67595 {
		t.Errorf("12-09 context p50/p90 = %d/%d", d9.ContextP50, d9.ContextP90)
	}
	if d10.Key != "2026-12-10" || d10.Requests != 3 {
		t.Errorf("12-10 = %+v", d10)
	}
	approx(t, "12-10 cost", d10.CostUSD, 1.5+4+0.01088)

	for by, keys := range map[string][]string{
		ByModel: {"claude-opus-5-5", "gemini-4-neon", "gemini-4-hydrogen", "claude-fable-5-2", "claude-mystery-1"},
		ByAgent: {"omp/advisor", "omp/sub", "omp/main", "claude/main", "claude/sub"},
	} {
		r, err := l.Report(ctx, by, time.Time{})
		must(t, err)
		rows := r.Rows.([]SpendRow)
		var got []string
		for _, s := range rows {
			got = append(got, s.Key)
		}
		if strings.Join(got, ",") != strings.Join(keys, ",") {
			t.Errorf("by %s = %v, want %v", by, got, keys)
		}
	}

	r, err = l.Report(ctx, ByDay, time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC))
	must(t, err)
	if rows := r.Rows.([]SpendRow); len(rows) != 1 || rows[0].Key != "2026-12-10" || r.Since != "2026-12-10" {
		t.Errorf("since report = %+v", r)
	}
	if _, err := l.Report(ctx, "week", time.Time{}); err == nil {
		t.Error("unknown grouping accepted")
	}
}

func TestReportByInterventionComparesVariantsAndGuardRefetches(t *testing.T) {
	f := newFixture(t)
	routeFixture(f)
	var a armFixture
	for _, id := range []string{"g1", "g2", "g3"} {
		a.lines = append(a.lines, ompCustom("c-"+id, "2026-12-09T10:10:00.000Z", "paddock.decision", decision(id, "guard.digest", "guard.digest/1", "digest", "", "")))
	}
	a.outcome("g1", "10:20:00", m{"refetch": true})
	a.outcome("g2", "10:20:00", m{"refetch": false})
	f.append(ompMain, strings.Join(a.lines[:3], "\n")+"\n")
	f.append(ompSub, strings.Join(a.lines[3:], "\n")+"\n")
	f.ingest()
	l := f.ledger()
	r, err := l.Report(ctx, ByIntervention, time.Time{})
	must(t, err)
	var buf bytes.Buffer
	must(t, r.WriteJSON(&buf))
	var got struct{ Rows []VariantRow }
	must(t, json.Unmarshal(buf.Bytes(), &got))
	const cheap, big = "agentgateway/gemini-4-hydrogen", "agentgateway/claude-opus-5-5"
	byKey := map[string]VariantRow{}
	for _, v := range got.Rows {
		byKey[v.Intervention+"|"+v.Variant] = v
	}
	if len(byKey) != 5 {
		t.Fatalf("variants = %d, want 5: %s", len(byKey), buf.String())
	}
	c := byKey["route/1|"+cheap]
	if c.N != 10 || c.Verified != 8 || c.Passed != 3 {
		t.Errorf("cheap counts = %+v", c)
	}
	approx(t, "cheap pass rate", *c.PassRate, 3.0/8)
	approx(t, "cheap $", c.CostUSD, 7.9765625)
	approx(t, "cheap $/pass", *c.USDPerPass, 7.9765625/3)
	approx(t, "cheap wilson low", *c.WilsonLow, 0.1611723377606735)
	approx(t, "cheap wilson high", *c.WilsonHigh, 0.6520085615952673)
	b := byKey["route/1|"+big]
	if b.N != 1 || b.Verified != 1 || b.Passed != 1 || *b.PassRate != 1 || *b.USDPerPass != 16 {
		t.Errorf("big = %+v", b)
	}
	approx(t, "big wilson low", *b.WilsonLow, 0.2698659487840541)
	if b.RefetchRate != nil {
		t.Errorf("route row has a refetch rate: %+v", b)
	}
	dg := byKey["guard.digest/1|digest"]
	if dg.N != 3 || dg.Outcomes != 2 || dg.Refetches != 1 || *dg.RefetchRate != 0.5 || dg.PassRate != nil || dg.USDPerPass != nil {
		t.Errorf("digest row = %+v", dg)
	}
	if o := byKey["route/1|other"]; o.N != 1 || o.Passed != 1 {
		t.Errorf("other variant = %+v", o)
	}
}

func TestDatasetRedactsCredentialsAndJoinsOutcomes(t *testing.T) {
	f := newFixture(t)
	secret := "ghp_" + strings.Repeat("a1B2", 8)
	d := decision("d1", "route", "route/1", "arm", "m1", "routine")
	d["input"] = m{"task": "deploy with token " + secret, "command": "curl -H 'Authorization: Bearer abcdefghijklmnop' https://x"}
	d["classifier"] = m{"reply": `{"tier":"routine"}`, "latency_ms": 12}
	f.put(ompMain,
		ompCustom("c1", "2026-12-09T10:10:00.000Z", "paddock.decision", d),
		ompCustom("c2", "2026-12-09T10:10:01.000Z", "paddock.decision", decision("d2", "guard.cap", "guard.cap/1", "cap", "", "")),
		ompCustom("o1", "2026-12-09T10:20:00.000Z", "paddock.outcome", outcome("d1", "route", m{"exit_code": 0, "note": secret})),
	)
	f.ingest()
	l := f.ledger()
	var buf bytes.Buffer
	must(t, l.Dataset(ctx, &buf, "route", time.Time{}))
	if strings.Contains(buf.String(), secret) || strings.Contains(buf.String(), "abcdefghijklmnop") {
		t.Fatalf("credential in dataset: %s", buf.String())
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("dataset = %d lines, want 1 route decision: %s", len(lines), buf.String())
	}
	var row struct {
		ID       string
		Variant  string
		Session  string
		Decision struct {
			Input      m
			Classifier m
		}
		Outcomes []struct{ Signals m }
	}
	must(t, json.Unmarshal([]byte(lines[0]), &row))
	if row.ID != "d1" || row.Variant != "arm" || row.Session != "01aaa" {
		t.Errorf("row = %+v", row)
	}
	if row.Decision.Input["task"] != "deploy with token [REDACTED]" ||
		row.Decision.Input["command"] != "curl -H 'Authorization: Bearer [REDACTED]' https://x" {
		t.Errorf("redacted input = %+v", row.Decision.Input)
	}
	if row.Decision.Classifier["reply"] != `{"tier":"routine"}` || row.Decision.Classifier["latency_ms"] != 12.0 {
		t.Errorf("classifier = %+v", row.Decision.Classifier)
	}
	if len(row.Outcomes) != 1 || row.Outcomes[0].Signals["note"] != "[REDACTED]" || row.Outcomes[0].Signals["exit_code"] != 0.0 {
		t.Errorf("outcomes = %+v", row.Outcomes)
	}
}

func TestIngestRestartsARewrittenTranscriptWithoutDoubleCounting(t *testing.T) {
	f := newFixture(t)
	msg1 := claudeAssistant("msg_1", "2026-12-09T11:00:00.000Z", "claude-opus-5-5", m{"input_tokens": 100, "output_tokens": 10})
	msg0 := claudeAssistant("msg_0", "2026-12-09T10:00:00.000Z", "claude-opus-5-5", m{"input_tokens": 7, "output_tokens": 3})
	f.put(claudeMain, msg1)
	f.ingest()
	f.put(claudeMain, msg0, msg1)
	st := f.ingest()
	l := f.ledger()
	got := l.requests(t)
	if st.Requests != 1 || len(got) != 2 || got["claude:msg_0"].output != 3 || got["claude:msg_1"].output != 10 {
		t.Errorf("after rewrite: %+v, requests %+v, want msg_0 added and msg_1 once", st, got)
	}
}
