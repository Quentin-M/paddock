package cost

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOpenReadOnlyServesStatsFromAReadOnlyLedgerDir(t *testing.T) {
	f := newFixture(t)
	routeFixture(f)
	f.ingest()
	dir := filepath.Dir(LedgerPath(f.state))
	must(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	l, err := OpenReadOnly(f.state)
	must(t, err)
	defer l.Close()
	got, err := l.ArmStats(ctx, "route/1", "routine")
	must(t, err)
	if want := (ArmStat{N: 1, Verified: 1, Passed: 1, CostUSD: 16}); got["agentgateway/claude-opus-5-5"] != want {
		t.Errorf("big arm = %+v, want %+v", got["agentgateway/claude-opus-5-5"], want)
	}
	if cheap := got["agentgateway/gemini-4-hydrogen"]; cheap.N != 10 || cheap.Verified != 8 || cheap.Passed != 3 {
		t.Errorf("cheap arm = %+v", cheap)
	}
	entries, err := os.ReadDir(dir)
	must(t, err)
	if len(entries) != 1 || entries[0].Name() != "ledger.db" {
		t.Errorf("read-only open left %v in the ledger dir", entries)
	}
}

func TestOpenReadOnlyWithoutALedgerReadsEmptyAndCreatesNothing(t *testing.T) {
	state := t.TempDir()
	l, err := OpenReadOnly(state)
	must(t, err)
	defer l.Close()
	stats, err := l.ArmStats(ctx, "route/1", "routine")
	must(t, err)
	r, err := l.Report(ctx, ByIntervention, time.Time{})
	must(t, err)
	if len(stats) != 0 || len(r.Rows.([]VariantRow)) != 0 {
		t.Errorf("empty ledger read %+v and %+v", stats, r.Rows)
	}
	if _, err := os.Stat(filepath.Join(state, "cost")); !os.IsNotExist(err) {
		t.Errorf("read-only open created the cost dir: %v", err)
	}
}

func TestIngestRedactsCredentialsBeforeStoring(t *testing.T) {
	f := newFixture(t)
	gh := "ghp_" + strings.Repeat("a1B2", 8)
	sk := "sk-" + strings.Repeat("Zy9", 10)
	d := decision("d1", "route", "route/1", "arm", "m1", "routine")
	d["input"] = m{"task": "use " + gh, "command": "curl -H 'Authorization: Bearer abcdefghijklmnop' x"}
	d["classifier"] = m{"prompt": "key " + sk, "reply": "ok"}
	f.put(ompMain,
		ompCustom("c1", "2026-12-09T10:10:00.000Z", "paddock.decision", d),
		ompCustom("o1", "2026-12-09T10:20:00.000Z", "paddock.outcome", outcome("d1", "route", m{"exit_code": 0, "next_tool": "export API_KEY=" + sk})),
	)
	f.ingest()
	l := f.ledger()
	for _, table := range []string{"decision", "outcome"} {
		rows, err := l.db.Query(`SELECT * FROM ` + table)
		must(t, err)
		cols, _ := rows.Columns()
		var all strings.Builder
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			must(t, rows.Scan(ptrs...))
			for _, v := range vals {
				fmt.Fprint(&all, v, "\n")
			}
		}
		rows.Close()
		for _, secret := range []string{gh, sk, "abcdefghijklmnop"} {
			if strings.Contains(all.String(), secret) {
				t.Errorf("%s table stores %q", table, secret)
			}
		}
		if !strings.Contains(all.String(), "[REDACTED]") {
			t.Errorf("%s table has no redaction marker: %s", table, all.String())
		}
	}
	var task string
	must(t, l.db.QueryRow(`SELECT json_extract(input, '$.task') FROM decision`).Scan(&task))
	if task != "use [REDACTED]" {
		t.Errorf("stored task = %q", task)
	}
}

func TestVerdictCountsFailuresAndManualLabels(t *testing.T) {
	passTests := m{"ran": true, "passed": true}
	for name, tc := range map[string]struct {
		sig  m
		want Result
	}{
		"nothing":                  {m{"exit_code": 0.0}, Result{}},
		"manual accept alone":      {m{"manual": "accept"}, Result{Verified: true, Passed: true}},
		"manual accept hard fail":  {m{"manual": "accept", "exit_code": 1.0}, Result{Verified: true}},
		"manual accept rejected":   {m{"manual": "accept", "rejected_by": "d2", "exit_code": 0.0}, Result{Verified: true, Passed: true}},
		"manual reject":            {m{"manual": "reject", "tests": passTests}, Result{Verified: true}},
		"yield aborted":            {m{"yield_status": "aborted", "tests": passTests}, Result{Verified: true}},
		"yield success with tests": {m{"yield_status": "success", "exit_code": 0.0, "tests": passTests}, Result{Verified: true, Passed: true}},
		"reviewer changes":         {m{"reviewer": "CHANGES_NEEDED", "exit_code": 0.0}, Result{Verified: true}},
		"aborted":                  {m{"aborted": true}, Result{Verified: true}},
	} {
		got := Verdict(tc.sig)
		if got = (Result{Verified: got.Verified, Passed: got.Passed}); got != tc.want {
			t.Errorf("%s: Verdict = %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestMergedOutcomesKeepEveryFailure(t *testing.T) {
	f := newFixture(t)
	var a armFixture
	for _, id := range []string{"c1", "c2", "c3", "c4"} {
		a.decision(id, "route/1", "m", "m", "routine")
	}
	a.outcome("c1", "10:20:00", m{"exit_code": 1, "tests": tests(true, true)})
	a.outcome("c1", "10:30:00", m{"exit_code": 0, "aborted": false, "retry_failure": false})
	a.outcome("c2", "10:20:00", m{"aborted": true})
	a.outcome("c2", "10:30:00", m{"exit_code": 0, "aborted": false, "tests": tests(true, true)})
	a.outcome("c3", "10:20:00", m{"retry_failure": true})
	a.outcome("c3", "10:30:00", m{"exit_code": 0, "retry_failure": false, "reviewer": "PASS"})
	a.outcome("c4", "10:20:00", m{"yield_status": "aborted"})
	a.outcome("c4", "10:30:00", m{"yield_status": "success", "exit_code": 0, "tests": tests(true, true)})
	f.put(ompMain, a.lines...)
	f.ingest()
	got, err := f.ledger().ArmStats(ctx, "route/1", "routine")
	must(t, err)
	if want := (ArmStat{N: 4, Verified: 4, Passed: 0}); got["m"] != want {
		t.Errorf("ArmStats = %+v, want %+v", got["m"], want)
	}
}

func TestOmpPricesFromTheTableWhenItLoggedZeroAndKeepsTheProvider(t *testing.T) {
	f := newFixture(t)
	line := func(id, provider, model string, in, out, cr int, total float64) string {
		return js(m{"type": "message", "id": id, "timestamp": "2026-12-09T10:00:01.000Z", "message": m{"role": "assistant", "provider": provider, "model": model,
			"usage": m{"input": in, "output": out, "cacheRead": cr, "cacheWrite": 0, "cost": m{"total": total}}}})
	}
	f.put(ompMain,
		line("n1", "agentgateway", "gemini-4-neon", 1000, 100, 10000, 0),
		line("e1", "agentgateway", "amazon-ergo-1.0", 1000000, 100000, 1000000, 0),
		line("l1", "agentgateway", "gpt-6-luna", 1000000, 1000000, 1000000, 0),
		line("k1", "agentgateway", "mystery-9", 1000, 100, 0, 0),
		line("p1", "", "gemini-4-hydrogen", 1000000, 0, 0, 0.75),
	)
	f.ingest()
	got := f.ledger().requests(t)
	want := map[string]struct {
		model string
		cost  float64
	}{
		"omp:n1:2026-12-09T10:00:01.000Z": {"agentgateway/gemini-4-neon", (1000*3 + 100*15 + 10000*0.15) / 1e6},
		"omp:e1:2026-12-09T10:00:01.000Z": {"agentgateway/amazon-ergo-1.0", 1 + 0.3 + 0.1},
		"omp:l1:2026-12-09T10:00:01.000Z": {"agentgateway/gpt-6-luna", 0.1 + 0.5 + 0.01},
		"omp:k1:2026-12-09T10:00:01.000Z": {"agentgateway/mystery-9", 0},
		"omp:p1:2026-12-09T10:00:01.000Z": {"gemini-4-hydrogen", 0.75},
	}
	for k, w := range want {
		if got[k].model != w.model {
			t.Errorf("%s model = %q, want %q", k, got[k].model, w.model)
		}
		approx(t, k+" cost", got[k].cost, w.cost)
	}
}

func TestDecisionsJoinTheirConfigVersionExactly(t *testing.T) {
	f := newFixture(t)
	clock := time.UnixMilli(ms("2026-12-09T10:00:00Z"))
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = time.Now })
	const v1, v2, model = "111111111111", "222222222222", "gw/a"
	writeConfig := func(sha, version string, floor int) {
		must(t, os.MkdirAll(filepath.Join(f.state, "cost"), 0o700))
		cfg := js(m{"sha": sha, "interventions": []m{{"id": "route/1", "kind": "route", "version": version, "config": m{"floor": floor}}}})
		must(t, os.WriteFile(ConfigPath(f.state), []byte(cfg), 0o600))
	}
	line := func(id, version, at string, signals m) []string {
		d := decision(id, "route", "route/1", model, model, "routine")
		if version != "" {
			d["version"] = version
		}
		out := []string{ompCustom("c-"+id, "2026-12-09T"+at+".000Z", "paddock.decision", d)}
		if signals != nil {
			out = append(out, ompCustom("o-"+id, "2026-12-09T"+at+".500Z", "paddock.outcome", outcome(id, "route", signals)))
		}
		return out
	}
	pass := func(usd float64) m { return m{"exit_code": 0, "tests": tests(true, true), "cost_usd": usd} }
	var first []string
	first = append(first, line("d0", "", "08:00:00", pass(4))...)
	first = append(first, line("d1", v1, "09:00:00", pass(1))...)
	first = append(first, line("d2", v1, "10:10:00", m{"exit_code": 1, "cost_usd": 2})...)
	f.put(ompMain, first...)
	writeConfig("sha1", v1, 7)
	f.ingest()

	clock = time.UnixMilli(ms("2026-12-09T10:30:00Z"))
	writeConfig("sha2", v2, 8)
	var second []string
	second = append(second, line("d3", v2, "10:20:00", pass(1))...)
	fail := decision("d4", "route", "route/1", "", "", "")
	fail["version"], fail["action"] = v2, m{"model": "", "fail_open": true, "reason": "timeout"}
	second = append(second, ompCustom("c-d4", "2026-12-09T10:21:00.000Z", "paddock.decision", fail))
	second = append(second, line("d5", v1, "10:35:00", pass(8))...)
	f.append(ompMain, strings.Join(second, "\n")+"\n")
	f.ingest()

	l := f.ledger()
	got, err := l.ArmStats(ctx, "route/1", "routine")
	must(t, err)
	if want := (ArmStat{N: 1, Verified: 1, Passed: 1, CostUSD: 1}); len(got) != 1 || got[model] != want {
		t.Errorf("ArmStats = %+v, want only %+v: the decision made before the ingest that saw v2, not the late v1 one", got, want)
	}

	r, err := l.Report(ctx, ByIntervention, time.Time{})
	must(t, err)
	type short struct {
		Version             string
		Started, Ended      int64
		Tier, Variant       string
		FailOpen            bool
		N, Verified, Passed int
		CostUSD             float64
	}
	var gotRows []short
	for _, v := range r.Rows.([]VariantRow) {
		s := short{Version: v.Version, Tier: v.Tier, Variant: v.Variant, FailOpen: v.FailOpen, N: v.N, Verified: v.Verified, Passed: v.Passed, CostUSD: v.CostUSD}
		if v.Started != nil {
			s.Started = *v.Started
		}
		if v.Ended != nil {
			s.Ended = *v.Ended
		}
		gotRows = append(gotRows, s)
	}
	t0, t1 := ms("2026-12-09T10:00:00Z"), ms("2026-12-09T10:30:00Z")
	wantRows := []short{
		{Version: v2, Started: t1, FailOpen: true, N: 1},
		{Version: "", Tier: "routine", Variant: model, N: 1, Verified: 1, Passed: 1, CostUSD: 4},
		{Version: v1, Started: t0, Ended: t1, Tier: "routine", Variant: model, N: 3, Verified: 3, Passed: 2, CostUSD: 11},
		{Version: v2, Started: t1, Tier: "routine", Variant: model, N: 1, Verified: 1, Passed: 1, CostUSD: 1},
	}
	if js(gotRows) != js(wantRows) {
		t.Errorf("rows:\n got %s\nwant %s", js(gotRows), js(wantRows))
	}
}

func TestMainModelVariantTakesSpendFromTheSessionsRequests(t *testing.T) {
	f := newFixture(t)
	d := decision("mm1", "main.model", "main.model/1", "claude-opus-5-5", "", "")
	d["action"] = m{"model": "claude-opus-5-5"}
	f.put(ompMain,
		ompCustom("c1", "2026-12-09T10:00:00.000Z", "paddock.decision", d),
		ompCustom("o1", "2026-12-09T10:30:00.000Z", "paddock.outcome", outcome("mm1", "main.model", m{"exit_code": 0, "tests": tests(true, true), "cost_usd": 99})),
		ompAssistant("a1", "2026-12-09T10:00:01.000Z", "claude-opus-5-5", ompUsageOf(1, 1, 1, 0, 0, m{"total": 0.5})),
	)
	f.put(ompSub, ompAssistant("s1", "2026-12-09T10:05:00.000Z", "gemini-4-neon", ompUsageOf(1, 1, 1, 0, 0, m{"total": 1.5})))
	f.put(claudeMain, claudeAssistant("msg_1", "2026-12-09T11:00:00.000Z", "claude-opus-5-5", m{"input_tokens": 100, "output_tokens": 10}))
	f.ingest()
	r, err := f.ledger().Report(ctx, ByIntervention, time.Time{})
	must(t, err)
	rows := r.Rows.([]VariantRow)
	if len(rows) != 1 || rows[0].Variant != "claude-opus-5-5" || rows[0].N != 1 || rows[0].Passed != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	approx(t, "main.model $", rows[0].CostUSD, 2)
	approx(t, "main.model $/pass", *rows[0].USDPerPass, 2)
}

func TestRetiredInterventionIsDeletedAndSkippedWhileAbsentIdKeepsData(t *testing.T) {
	f := newFixture(t)
	clock := time.UnixMilli(1_000_000)
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = time.Now })
	type entry struct{ id, kind, version string }
	writeConfig := func(retired []string, entries ...entry) {
		var interventions []m
		for _, e := range entries {
			interventions = append(interventions, m{"id": e.id, "kind": e.kind, "version": e.version, "config": m{"v": e.version}})
		}
		must(t, os.MkdirAll(filepath.Join(f.state, "cost"), 0o700))
		must(t, os.WriteFile(ConfigPath(f.state), []byte(js(m{"sha": "sha", "interventions": interventions, "retired": retired})), 0o600))
	}
	live := entry{"route/1", "route", "111111111111"}
	absent := entry{"guard.brief/1", "guard.brief", "222222222222"}
	oldV1 := entry{"guard.old/1", "guard.old", "aaaaaaaaaaaa"}
	oldV2 := entry{"guard.old/1", "guard.old", "bbbbbbbbbbbb"}

	dLive := decision("d-live-1", "route", "route/1", "gw/a", "gw/a", "routine")
	dLive["version"] = live.version
	dAbsent := decision("d-absent-1", "guard.brief", "guard.brief/1", "brief", "", "")
	dAbsent["version"] = absent.version
	dOld1 := decision("d-old-1", "guard.old", "guard.old/1", "old", "", "")
	dOld1["version"] = oldV1.version
	dOld2 := decision("d-old-2", "guard.old", "guard.old/1", "old", "", "")
	dOld2["version"] = oldV2.version
	dRetOnly := decision("d-retonly", "guard.retonly", "guard.retonly/1", "r", "", "")

	// Seed an id without an intervention row so retiring it exercises decision/outcome-only deletion.
	f.put(ompMain,
		ompAssistant("a1", "2026-12-09T10:00:01.000Z", "claude-opus-5-5", ompUsageOf(10, 5, 0, 0, 0, m{"total": 0.25})),
		ompCustom("c-retonly", "2026-12-09T10:00:02.000Z", "paddock.decision", dRetOnly),
		ompCustom("o-retonly", "2026-12-09T10:00:03.000Z", "paddock.outcome", outcome("d-retonly", "guard.retonly", m{"refetch": true})),
	)
	f.ingest()

	writeConfig(nil, live, absent, oldV1)
	f.append(ompMain, strings.Join([]string{
		ompCustom("c-live-1", "2026-12-09T10:10:00.000Z", "paddock.decision", dLive),
		ompCustom("c-absent-1", "2026-12-09T10:10:01.000Z", "paddock.decision", dAbsent),
		ompCustom("c-old-1", "2026-12-09T10:10:02.000Z", "paddock.decision", dOld1),
	}, "\n")+"\n")
	f.put(ompSub,
		ompCustom("o-live-1", "2026-12-09T10:11:00.000Z", "paddock.outcome", outcome("d-live-1", "route", m{"exit_code": 0, "tests": tests(true, true), "cost_usd": 1})),
		ompCustom("o-absent-1", "2026-12-09T10:11:01.000Z", "paddock.outcome", outcome("d-absent-1", "guard.brief", m{"refetch": false})),
		ompCustom("o-old-1", "2026-12-09T10:11:02.000Z", "paddock.outcome", outcome("d-old-1", "guard.old", m{"refetch": false})),
	)
	f.ingest()

	// Advance guard.old/1 to a second version so it has both an ended and an open intervention row.
	clock = time.UnixMilli(2_000_000)
	writeConfig(nil, live, absent, oldV2)
	f.append(ompMain, ompCustom("c-old-2", "2026-12-09T10:20:00.000Z", "paddock.decision", dOld2)+"\n")
	f.append(ompSub, ompCustom("o-old-2", "2026-12-09T10:21:00.000Z", "paddock.outcome", outcome("d-old-2", "guard.old", m{"refetch": true}))+"\n")
	f.ingest()

	l := f.ledger()
	if got := [3]int{rowCount(t, l, "intervention"), rowCount(t, l, "decision"), rowCount(t, l, "outcome")}; got != [3]int{4, 5, 5} {
		t.Fatalf("before retire [iv d o] = %v, want [4 5 5]", got)
	}

	// Retire guard.old/1 and guard.retonly/1; merely drop guard.brief/1 from interventions (NOT retired).
	clock = time.UnixMilli(3_000_000)
	writeConfig([]string{"guard.old/1", "guard.retonly/1"}, live)
	dLive2 := decision("d-live-2", "route", "route/1", "gw/a", "gw/a", "routine")
	dLive2["version"] = live.version
	dAbsent2 := decision("d-absent-2", "guard.brief", "guard.brief/1", "brief", "", "")
	dAbsent2["version"] = absent.version
	dOld3 := decision("d-old-3", "guard.old", "guard.old/1", "old", "", "")
	dOld3["version"] = oldV2.version
	f.append(ompMain, strings.Join([]string{
		ompCustom("c-live-2", "2026-12-09T10:30:00.000Z", "paddock.decision", dLive2),
		ompCustom("c-absent-2", "2026-12-09T10:30:01.000Z", "paddock.decision", dAbsent2),
		ompCustom("c-old-3", "2026-12-09T10:30:02.000Z", "paddock.decision", dOld3),
	}, "\n")+"\n")
	f.append(ompSub, strings.Join([]string{
		ompCustom("o-live-2", "2026-12-09T10:31:00.000Z", "paddock.outcome", outcome("d-live-2", "route", m{"exit_code": 0, "tests": tests(true, true), "cost_usd": 2})),
		ompCustom("o-absent-2", "2026-12-09T10:31:01.000Z", "paddock.outcome", outcome("d-absent-2", "guard.brief", m{"refetch": false})),
		ompCustom("o-old-3", "2026-12-09T10:31:02.000Z", "paddock.outcome", outcome("d-old-3", "guard.old", m{"refetch": true})),
		ompCustom("o-ghost", "2026-12-09T10:31:03.000Z", "paddock.outcome", outcome("d-never", "route", m{"exit_code": 0})),
	}, "\n")+"\n")
	st := f.ingest()
	if st.Decisions != 2 || st.Outcomes != 2 {
		t.Fatalf("after retire ingest = %+v, want 2 decisions (live + absent) and 2 outcomes", st)
	}

	verify := func(step string, wantIV int) {
		t.Helper()
		l := f.ledger()
		if got := [4]int{rowCount(t, l, "intervention"), rowCount(t, l, "decision"), rowCount(t, l, "outcome"), rowCount(t, l, "request")}; got != [4]int{wantIV, 4, 4, 1} {
			t.Fatalf("%s counts [iv d o req] = %v, want [%d 4 4 1]", step, got, wantIV)
		}
		var retired int
		must(t, l.db.QueryRow(`SELECT count(*) FROM decision WHERE intervention IN ('guard.old/1', 'guard.retonly/1')`).Scan(&retired))
		if retired != 0 {
			t.Fatalf("%s left %d retired decisions", step, retired)
		}
		var absentDecisions int
		must(t, l.db.QueryRow(`SELECT count(*) FROM decision WHERE intervention = 'guard.brief/1'`).Scan(&absentDecisions))
		if absentDecisions != 2 {
			t.Fatalf("%s absent id decisions = %d, want 2", step, absentDecisions)
		}
		got, err := l.ArmStats(ctx, "route/1", "routine")
		must(t, err)
		if want := (ArmStat{N: 2, Verified: 2, Passed: 2, CostUSD: 3}); got["gw/a"] != want {
			t.Fatalf("%s live ArmStats = %+v, want %+v", step, got["gw/a"], want)
		}
	}
	// guard.brief/1 is merely absent: its open intervention row ended at clock=3_000_000, data kept.
	var absentEnded *int64
	must(t, l.db.QueryRow(`SELECT ended FROM intervention WHERE id = 'guard.brief/1'`).Scan(&absentEnded))
	if absentEnded == nil || *absentEnded != 3_000_000 {
		t.Fatalf("absent id ended = %v, want 3000000", absentEnded)
	}
	verify("after retire", 2)

	// Incremental re-ingest adds nothing.
	if again := f.ingest(); again.Decisions+again.Outcomes+again.Interventions != 0 {
		t.Fatalf("incremental re-ingest = %+v, want 0", again)
	}
	verify("after incremental re-ingest", 2)

	// Full rebuild from the same transcripts keeps retired ids gone and preserves both live and absent decisions.
	must(t, os.Remove(LedgerPath(f.state)))
	f.ingest()
	verify("after full rebuild", 1)
}

func TestMissingOrUnreadableConfigDeletesNothing(t *testing.T) {
	f := newFixture(t)
	must(t, os.MkdirAll(filepath.Join(f.state, "cost"), 0o700))
	cfg := js(m{"sha": "sha1", "interventions": []m{
		{"id": "route/1", "kind": "route", "version": "111111111111", "config": m{}},
		{"id": "guard.cap/1", "kind": "guard.cap", "version": "222222222222", "config": m{}},
	}})
	must(t, os.WriteFile(ConfigPath(f.state), []byte(cfg), 0o600))
	f.put(ompMain,
		ompCustom("c1", "2026-12-09T10:10:00.000Z", "paddock.decision", decision("d1", "route", "route/1", "gw/a", "gw/a", "routine")),
		ompCustom("o1", "2026-12-09T10:11:00.000Z", "paddock.outcome", outcome("d1", "route", m{"exit_code": 0})),
		ompCustom("c2", "2026-12-09T10:10:01.000Z", "paddock.decision", decision("d2", "guard.cap", "guard.cap/1", "cap", "", "")),
		ompCustom("o2", "2026-12-09T10:11:01.000Z", "paddock.outcome", outcome("d2", "guard.cap", m{"refetch": false})),
	)
	f.ingest()

	// Missing config.json: deletes nothing and still ingests any intervention.
	must(t, os.Remove(ConfigPath(f.state)))
	f.append(ompMain, strings.Join([]string{
		ompCustom("c3", "2026-12-09T10:20:00.000Z", "paddock.decision", decision("d3", "other", "other/1", "v", "", "")),
		ompCustom("o3", "2026-12-09T10:21:00.000Z", "paddock.outcome", outcome("d3", "other", m{"exit_code": 0})),
	}, "\n")+"\n")
	f.ingest()
	l := f.ledger()
	if got := [3]int{rowCount(t, l, "intervention"), rowCount(t, l, "decision"), rowCount(t, l, "outcome")}; got != [3]int{2, 3, 3} {
		t.Fatalf("missing config counts [iv d o] = %v, want [2 3 3]", got)
	}

	// Corrupt JSON: returns error and deletes nothing.
	must(t, os.WriteFile(ConfigPath(f.state), []byte("{corrupt"), 0o600))
	if _, err := Ingest(ctx, f.state); err == nil {
		t.Fatal("corrupt config.json succeeded")
	}
	if got := [3]int{rowCount(t, l, "intervention"), rowCount(t, l, "decision"), rowCount(t, l, "outcome")}; got != [3]int{2, 3, 3} {
		t.Fatalf("corrupt config counts [iv d o] = %v, want [2 3 3]", got)
	}

	// Read error (directory at config.json path): returns error and deletes nothing.
	must(t, os.Remove(ConfigPath(f.state)))
	must(t, os.Mkdir(ConfigPath(f.state), 0o700))
	if _, err := Ingest(ctx, f.state); err == nil {
		t.Fatal("directory at config.json succeeded")
	}
	if got := [3]int{rowCount(t, l, "intervention"), rowCount(t, l, "decision"), rowCount(t, l, "outcome")}; got != [3]int{2, 3, 3} {
		t.Fatalf("read error counts [iv d o] = %v, want [2 3 3]", got)
	}
}
