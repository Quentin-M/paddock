package cost

import "testing"

func TestCleanSuccessIsVerifiedOnceItsWindowClosesAndALoneCrashStillFails(t *testing.T) {
	f := newFixture(t)
	const model = "agentgateway/gemini-4-neon"
	var a armFixture
	a.decision("ok", "route/1", model, model, "standard")
	a.decision("crash", "route/1", model, model, "standard")
	a.outcome("ok", "10:20:00", m{"exit_code": 0, "aborted": false, "cost_usd": 0.5})
	a.outcome("crash", "10:20:00", m{"exit_code": 1, "aborted": false, "cost_usd": 0.25})
	f.put(ompMain, a.lines...)
	f.ingest()
	l := f.ledger()

	got, err := l.ArmStats(ctx, "route/1", "standard")
	must(t, err)
	if want := (ArmStat{N: 2, Verified: 1, Passed: 0, CostUSD: 0.75}); got[model] != want {
		t.Fatalf("window open: %+v, want %+v", got[model], want)
	}

	a.lines = nil
	a.outcome("ok", "10:40:00", m{"rework": "pass"})
	a.outcome("crash", "10:40:00", m{"rework": "pass"})
	f.append(ompMain, a.lines[0]+"\n"+a.lines[1]+"\n")
	f.ingest()

	got, err = l.ArmStats(ctx, "route/1", "standard")
	must(t, err)
	if want := (ArmStat{N: 2, Verified: 2, Passed: 1, CostUSD: 0.75}); got[model] != want {
		t.Fatalf("window closed: %+v, want %+v", got[model], want)
	}
	signals, err := l.mergedSignals(ctx, `d.intervention = ?`, "route/1")
	must(t, err)
	for id, want := range map[string]Result{
		"ok":    {Verified: true, Passed: true, Basis: BasisRework, CostUSD: 0.5},
		"crash": {Verified: true, Failed: true, Basis: BasisCrash, CostUSD: 0.25},
	} {
		if got := Verdict(signals[id]); got != want {
			t.Errorf("Verdict(%s) = %+v, want %+v", id, got, want)
		}
	}
}

func TestGradeBasisNamesTheSignalThatDecided(t *testing.T) {
	passTests := m{"ran": true, "passed": true}
	failTests := m{"ran": true, "passed": false}
	for name, tc := range map[string]struct {
		sig  m
		want Result
	}{
		"untested success, window open":   {m{"exit_code": 0.0}, Result{}},
		"rework fail beats passing tests": {m{"exit_code": 0.0, "tests": passTests, "rework": "fail"}, Result{Verified: true, Failed: true, Basis: BasisRework}},
		"failing parent check":            {m{"exit_code": 0.0, "tests": failTests, "rework": "pass"}, Result{Verified: true, Failed: true, Basis: BasisTests}},
		"scout redone by the parent":      {m{"exit_code": 0.0, "rediscovery": "fail"}, Result{Verified: true, Failed: true, Basis: BasisRediscovery}},
		"scout left alone":                {m{"exit_code": 0.0, "rediscovery": "pass"}, Result{Verified: true, Passed: true, Basis: BasisRediscovery}},
		"reviewer blocks a window pass":   {m{"reviewer": "CHANGES_NEEDED", "rework": "pass"}, Result{Verified: true, Basis: BasisReviewer}},
		"reviewer PASS, tests fail":       {m{"reviewer": "PASS", "tests": failTests}, Result{Verified: true, Failed: true, Basis: BasisTests}},
		"Q accepts reworked work":         {m{"manual": "accept", "rework": "fail"}, Result{Verified: true, Passed: true, Accepted: true, Confirmed: true, Basis: BasisManual}},
		"crash inside an open window":     {m{"aborted": true}, Result{Verified: true, Failed: true, Basis: BasisCrash}},
	} {
		if got := Verdict(tc.sig); got != tc.want {
			t.Errorf("%s: Verdict = %+v, want %+v", name, got, tc.want)
		}
	}
}
