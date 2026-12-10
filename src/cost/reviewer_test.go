package cost

import (
	"strings"
	"testing"
	"time"
)

const (
	sol61 = "gw/gpt-6.1-sol"
	sol62 = "gw/gpt-6.2-sol"
)

type reviewFixture struct {
	armFixture
}

// target is work whose evidence arrives at 10:40, after the 10:30 verdicts.
func (r *reviewFixture) target(id string, signals m) { r.targetAt(id, "10:40:00", signals) }

func (r *reviewFixture) targetAt(id, at string, signals m) {
	r.decision(id, "route/1", "gw/small", "gw/small", "routine")
	if signals != nil {
		r.outcome(id, at, signals)
	}
}

func (r *reviewFixture) retry(id, of string) {
	d := decision(id, "route", "route/1", "gw/small", "gw/small", "routine")
	d["links"] = m{"retry_of": of}
	r.lines = append(r.lines, ompCustom("c-"+id, "2026-12-09T10:15:00.000Z", "paddock.decision", d))
}

func (r *reviewFixture) review(id, arm, verdict, reviewed string, usd float64) {
	r.decision(id, "route/1", arm, arm, "fixed:reviewer")
	r.outcome(id, "10:30:00", m{"reviewer": verdict, "reviewed": reviewed, "cost_usd": usd})
}

func reviewerFixture(f *fixture) {
	var r reviewFixture
	r.target("t1", m{"exit_code": 1})
	r.target("t2", m{"exit_code": 0, "tests": tests(true, true)})
	r.target("t3", m{"manual": "accept"})
	r.target("t4", m{"exit_code": 0, "rejected_by": "t4b"})
	r.target("t5", m{"manual": "reject"})
	r.target("t6", m{"exit_code": 0, "tests": tests(true, false)})
	r.target("t7", nil)
	r.target("t9", m{"manual": "accept"})
	r.target("t10", m{"manual": "accept"})
	r.retry("t10b", "t10")
	r.target("t11", m{"exit_code": 0, "tests": tests(true, true)})
	r.target("t12", m{"exit_code": 1})
	r.target("b1", m{"exit_code": 1})
	r.target("b2", m{"exit_code": 0, "tests": tests(true, true)})
	r.target("b3", m{"manual": "accept"})
	r.target("b5", m{"exit_code": 0, "tests": tests(true, true)})

	r.review("r1", sol61, "PASS", "t1", 0.5)
	r.review("r2", sol61, "PASS", "t2", 0.5)
	r.review("r3", sol61, "PASS", "t3", 0.5)
	r.review("r4", sol61, "PASS", "t4", 0.5)
	r.review("r5", sol61, "PASS", "t5", 0.5)
	r.review("r6", sol61, "PASS", "t6", 0.5)
	r.review("r7", sol61, "PASS", "t7", 0.5)
	r.review("r8", sol61, "PASS", "", 0.5)
	r.review("r9", sol61, "CHANGES_NEEDED", "t9", 0.5)
	r.review("r10", sol61, "CHANGES_NEEDED", "t10", 0.5)
	r.review("r11", sol61, "CHANGES_NEEDED", "t11", 0.5)
	r.review("r12", sol61, "CHANGES_NEEDED", "t12", 0.5)
	r.review("r13", sol61, "PASS", "ghost", 0.5)

	r.review("x1", sol62, "CHANGES_NEEDED", "b1", 0.25)
	r.review("x2", sol62, "CHANGES_NEEDED", "b2", 0.25)
	r.review("x3", sol62, "CHANGES_NEEDED", "b3", 0.25)
	r.review("x4", sol62, "CHANGES_NEEDED", "", 0.25)
	r.review("x5", sol62, "CHANGES_NEEDED", "b5", 0.25)
	f.put(ompMain, r.lines...)
}

func TestReviewerDecisionsAreGradedByWhatHappenedToTheirTarget(t *testing.T) {
	f := newFixture(t)
	reviewerFixture(f)
	f.ingest()
	l := f.ledger()
	got, err := l.ArmStats(ctx, "route/1", reviewerTier)
	must(t, err)
	want := map[string]ArmStat{
		// misses r1 r4 r5 r6, hits r2 r3, false alarm r9; r7 r8 r10 r11 r12 r13 stay unverified
		sol61: {N: 13, Verified: 7, Passed: 2, CostUSD: 6.5},
		// blocks everything: only the accepted b3 is a false alarm, and nothing is ever a hit
		sol62: {N: 5, Verified: 1, Passed: 0, CostUSD: 1.25},
	}
	if len(got) != len(want) || got[sol61] != want[sol61] || got[sol62] != want[sol62] {
		t.Errorf("ArmStats = %+v, want %+v", got, want)
	}

	routine, err := l.ArmStats(ctx, "route/1", "routine")
	must(t, err)
	if s := routine["gw/small"]; s.N != 16 || s.Passed != 8 {
		t.Errorf("targets graded by their own outcomes: %+v", s)
	}
}

func TestEachReviewerRowGradesAlone(t *testing.T) {
	for name, tc := range map[string]struct {
		verdict string
		target  m
		retried bool
		want    ArmStat
	}{
		"PASS, target fails":                     {"PASS", m{"exit_code": 1}, false, ArmStat{N: 1, Verified: 1}},
		"PASS, target tests fail":                {"PASS", m{"exit_code": 0, "tests": tests(true, false)}, false, ArmStat{N: 1, Verified: 1}},
		"PASS, target rejected_by":               {"PASS", m{"rejected_by": "x"}, false, ArmStat{N: 1, Verified: 1}},
		"PASS, target manual reject":             {"PASS", m{"manual": "reject"}, false, ArmStat{N: 1, Verified: 1}},
		"PASS, target tests pass":                {"PASS", m{"tests": tests(true, true)}, false, ArmStat{N: 1, Verified: 1, Passed: 1}},
		"PASS, target accepted":                  {"PASS", m{"manual": "accept"}, false, ArmStat{N: 1, Verified: 1, Passed: 1}},
		"PASS, target only has a reviewer PASS":  {"PASS", m{"reviewer": "PASS"}, false, ArmStat{N: 1}},
		"CHANGES_NEEDED, accepted without retry": {"CHANGES_NEEDED", m{"manual": "accept"}, false, ArmStat{N: 1, Verified: 1}},
		"CHANGES_NEEDED, accepted after a retry": {"CHANGES_NEEDED", m{"manual": "accept"}, true, ArmStat{N: 1}},
		"CHANGES_NEEDED, target passes on tests": {"CHANGES_NEEDED", m{"tests": tests(true, true)}, false, ArmStat{N: 1}},
		"CHANGES_NEEDED, target fails":           {"CHANGES_NEEDED", m{"exit_code": 1}, false, ArmStat{N: 1}},
		"CHANGES_NEEDED, target rejected":        {"CHANGES_NEEDED", m{"manual": "reject"}, false, ArmStat{N: 1}},
	} {
		f := newFixture(t)
		var r reviewFixture
		r.target("t", tc.target)
		if tc.retried {
			r.retry("t2", "t")
		}
		r.review("r", sol61, tc.verdict, "t", 0)
		f.put(ompMain, r.lines...)
		f.ingest()
		got, err := f.ledger().ArmStats(ctx, "route/1", reviewerTier)
		must(t, err)
		if got[sol61] != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got[sol61], tc.want)
		}
	}
}

func TestReportShowsReviewersThatBlockEverything(t *testing.T) {
	f := newFixture(t)
	reviewerFixture(f)
	f.ingest()
	r, err := f.ledger().Report(ctx, ByIntervention, time.Time{})
	must(t, err)
	rows := map[string]VariantRow{}
	for _, v := range r.Rows.([]VariantRow) {
		if v.Tier == reviewerTier {
			rows[v.Variant] = v
		}
	}
	a, b := rows[sol61], rows[sol62]
	if a.N != 13 || a.Verified != 7 || a.Passed != 2 || a.Reviews != 13 || a.ChangesNeeded != 4 {
		t.Errorf("6.1 row = %+v", a)
	}
	approx(t, "6.1 changes-needed rate", *a.ChangesNeededRate, 4.0/13)
	approx(t, "6.1 $/review", *a.USDPerReview, 0.5)
	approx(t, "6.1 pass rate", *a.PassRate, 2.0/7)
	if b.N != 5 || b.Verified != 1 || b.Passed != 0 || b.Reviews != 5 || b.ChangesNeeded != 5 {
		t.Errorf("6.2 row = %+v", b)
	}
	approx(t, "6.2 changes-needed rate", *b.ChangesNeededRate, 1)
	approx(t, "6.2 $/review", *b.USDPerReview, 0.25)
	approx(t, "6.2 pass rate", *b.PassRate, 0)
	if b.USDPerPass != nil {
		t.Errorf("a reviewer with no hit has $/pass %v", *b.USDPerPass)
	}
	var out strings.Builder
	must(t, r.WriteText(&out))
	if !strings.Contains(out.String(), "5/5 (100.0%)") || !strings.Contains(out.String(), "4/13 (30.8%)") {
		t.Errorf("text report hides the block rate:\n%s", out.String())
	}
}

func TestAlwaysPassReviewerGetsNoHitsFromTestsThatRanBeforeTheReview(t *testing.T) {
	f := newFixture(t)
	var r reviewFixture
	for _, id := range []string{"p1", "p2", "p3"} {
		r.targetAt(id, "10:20:00", m{"exit_code": 0, "tests": tests(true, true)})
		r.review("r-"+id, sol61, "PASS", id, 0.5)
	}
	r.targetAt("p4", "10:20:00", m{"exit_code": 1})
	r.review("r-p4", sol61, "PASS", "p4", 0.5)
	r.targetAt("p5", "10:20:00", m{"manual": "accept"})
	r.review("r-p5", sol61, "PASS", "p5", 0.5)
	f.put(ompMain, r.lines...)
	f.ingest()
	got, err := f.ledger().ArmStats(ctx, "route/1", reviewerTier)
	must(t, err)
	if want := (ArmStat{N: 5, CostUSD: 2.5}); got[sol61] != want {
		t.Errorf("always-PASS reviewer = %+v, want %+v: evidence before the verdict proves nothing", got[sol61], want)
	}
}

func TestReviewerGradesOnEvidenceAfterItsVerdict(t *testing.T) {
	f := newFixture(t)
	var r reviewFixture
	r.targetAt("h", "10:20:00", m{"exit_code": 0, "tests": tests(true, true)})
	r.outcome("h", "10:50:00", m{"manual": "accept"})
	r.review("r-h", sol61, "PASS", "h", 0)
	r.targetAt("m", "10:20:00", m{"exit_code": 0, "tests": tests(true, true)})
	r.outcome("m", "10:50:00", m{"manual": "reject"})
	r.review("r-m", sol61, "PASS", "m", 0)
	r.targetAt("e", "10:20:00", m{"exit_code": 1})
	r.outcome("e", "10:50:00", m{"exit_code": 0, "tests": tests(true, true)})
	r.review("r-e", sol61, "PASS", "e", 0)
	r.targetAt("l", "10:20:00", m{"exit_code": 0})
	r.outcome("l", "10:50:00", m{"tests": tests(true, true)})
	r.review("r-l", sol61, "PASS", "l", 0)
	f.put(ompMain, r.lines...)
	f.ingest()
	got, err := f.ledger().ArmStats(ctx, "route/1", reviewerTier)
	must(t, err)
	// h hit (accepted later), m miss (rejected later), e unverified (failed before, sticky),
	// l hit (tests passed after the verdict)
	if want := (ArmStat{N: 4, Verified: 3, Passed: 2}); got[sol61] != want {
		t.Errorf("ArmStats = %+v, want %+v", got[sol61], want)
	}
}
