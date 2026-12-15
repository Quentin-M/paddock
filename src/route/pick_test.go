package route

import (
	"reflect"
	"testing"
)

var arms = []string{"a", "b", "c"}

func warm(passed map[string]int) map[string]Stat {
	out := map[string]Stat{}
	for _, a := range arms {
		out[a] = Stat{N: 100, Verified: 100, Passed: passed[a]}
	}
	return out
}

func countWith(t *testing.T, stats map[string]Stat, priors map[string]Prior, draws int) (map[string]int, string) {
	t.Helper()
	got, policy := map[string]int{}, ""
	for i := range draws {
		p := Choose(arms, stats, priors, Rand(string(rune('A'+i%26))+string(rune(i))))
		got[p.Model]++
		policy = p.Policy
	}
	return got, policy
}

func count(t *testing.T, stats map[string]Stat, draws int) (map[string]int, string) {
	t.Helper()
	return countWith(t, stats, nil, draws)
}

func TestSingleArmWinsWithItsStats(t *testing.T) {
	got := Choose([]string{"only"}, map[string]Stat{"only": {N: 4, Verified: 2, Passed: 1}, "other": {N: 9}}, nil, Rand("s"))
	want := Pick{Model: "only", Policy: Single, Stats: map[string]Stat{"only": {N: 4, Verified: 2, Passed: 1}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestUniformUntilEveryArmHasThirtyVerified(t *testing.T) {
	stats := warm(map[string]int{"a": 100, "b": 0, "c": 0})
	stats["c"] = Stat{N: 500, Verified: MinVerified - 1, Passed: 0}
	hits, policy := count(t, stats, 3000)
	if policy != Uniform {
		t.Fatalf("policy %q, want uniform", policy)
	}
	for _, a := range arms {
		if hits[a] < 800 || hits[a] > 1200 {
			t.Fatalf("uniform draws skewed: %v", hits)
		}
	}
}

func TestThompsonAtThirtyVerifiedFavorsTheBetterArm(t *testing.T) {
	stats := map[string]Stat{
		"a": {N: 30, Verified: 30, Passed: 30},
		"b": {N: 30, Verified: 30, Passed: 3},
		"c": {N: 30, Verified: 30, Passed: 3},
	}
	hits, policy := count(t, stats, 3000)
	if policy != Thompson {
		t.Fatalf("policy %q, want thompson", policy)
	}
	if hits["a"] < 2600 {
		t.Fatalf("best arm drew %d of 3000: %v", hits["a"], hits)
	}
}

func TestThompsonKeepsATenPercentUniformFloor(t *testing.T) {
	stats := warm(map[string]int{"a": 100, "b": 0, "c": 0})
	hits, _ := count(t, stats, 6000)
	floor := hits["b"] + hits["c"]
	if floor < 6000*ExploreShare*2/3*0.7 || floor > 6000*ExploreShare*2/3*1.3 {
		t.Fatalf("losing arms drew %d, want about %d: %v", floor, int(6000*ExploreShare*2/3), hits)
	}
}

func TestSameSeedAndStatsPickTheSameArm(t *testing.T) {
	for _, stats := range []map[string]Stat{nil, warm(map[string]int{"a": 60, "b": 50, "c": 40})} {
		first := Choose(arms, stats, nil, Rand("spawn-1"))
		for range 20 {
			if again := Choose(arms, stats, nil, Rand("spawn-1")); !reflect.DeepEqual(first, again) {
				t.Fatalf("not deterministic: %+v then %+v", first, again)
			}
		}
	}
}

func TestDifferentSeedsReachEveryArm(t *testing.T) {
	hits, _ := count(t, nil, 300)
	if len(hits) != len(arms) {
		t.Fatalf("seeds reached %v", hits)
	}
}

func TestMissingStatsReadAsZeroAndAreReportedForEveryArm(t *testing.T) {
	got := Choose(arms, nil, nil, Rand("x"))
	want := map[string]Stat{"a": {}, "b": {}, "c": {}}
	if got.Policy != Uniform || !reflect.DeepEqual(got.Stats, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestFixedTierStaysUniformPastThirtyVerified(t *testing.T) {
	stats := warm(map[string]int{"a": 100, "b": 0, "c": 0})
	hits := map[string]int{}
	for i := range 3000 {
		p := ChooseIn("fixed:reviewer", arms, stats, nil, Rand(string(rune('A'+i%26))+string(rune(i))))
		if p.Policy != Uniform || !reflect.DeepEqual(p.Stats, stats) {
			t.Fatalf("policy %q stats %+v", p.Policy, p.Stats)
		}
		hits[p.Model]++
	}
	for _, a := range arms {
		if hits[a] < 800 || hits[a] > 1200 {
			t.Errorf("%s drawn %d of 3000, want about 1000", a, hits[a])
		}
	}
	if p := ChooseIn("routine", arms, stats, nil, Rand("x")); p.Policy != Thompson {
		t.Errorf("an ordinary tier past 30 verified uses %q, want thompson", p.Policy)
	}
	if p := ChooseIn("fixed:reviewer", []string{"only"}, stats, nil, Rand("x")); p.Policy != Single || p.Model != "only" {
		t.Errorf("one fixed arm: %+v", p)
	}
}

func TestPriorOnStrongArmWinsBeforeLiveData(t *testing.T) {
	two := []string{"a", "b"}
	priors := map[string]Prior{
		"a": {Alpha: 9.5, Beta: 0.5},
		"b": {Alpha: 0.5, Beta: 9.5},
	}
	hitsOn, hitsOff := map[string]int{}, map[string]int{}
	for i := range 1000 {
		seed := string(rune('A'+i%26)) + string(rune(i))
		pOn := ChooseIn("standard", two, nil, priors, Rand(seed))
		if pOn.Policy != Thompson {
			t.Fatalf("prior on policy %q, want thompson", pOn.Policy)
		}
		hitsOn[pOn.Model]++
		pOff := ChooseIn("standard", two, nil, nil, Rand(seed))
		if pOff.Policy != Uniform {
			t.Fatalf("prior off policy %q, want uniform", pOff.Policy)
		}
		hitsOff[pOff.Model]++
	}
	if hitsOn["a"] < 850 {
		t.Fatalf("strong prior arm won %d of 1000: %v", hitsOn["a"], hitsOn)
	}
	if hitsOff["a"] < 420 || hitsOff["a"] > 580 {
		t.Fatalf("prior off not uniform: %v", hitsOff)
	}
}

func TestPartialPriorKeepsUniformGateUntilCombinedMinVerified(t *testing.T) {
	two := []string{"a", "b"}
	priors := map[string]Prior{"a": {Alpha: 10, Beta: 0}}
	cold := map[string]Stat{"a": {N: 20, Verified: 20, Passed: 20}, "b": {N: 29, Verified: 29, Passed: 0}}
	hits := map[string]int{}
	for i := range 1000 {
		p := Choose(two, cold, priors, Rand(string(rune('A'+i%26))+string(rune(i))))
		if p.Policy != Uniform {
			t.Fatalf("unevaluated arm below MinVerified used %q, want uniform", p.Policy)
		}
		hits[p.Model]++
	}
	if hits["a"] < 420 || hits["a"] > 580 {
		t.Fatalf("partial prior not uniform during warmup: %v", hits)
	}
	ready := map[string]Stat{"a": {N: 20, Verified: 20, Passed: 20}, "b": {N: 30, Verified: 30, Passed: 0}}
	hits = map[string]int{}
	for i := range 1000 {
		p := Choose(two, ready, priors, Rand(string(rune('A'+i%26))+string(rune(i))))
		if p.Policy != Thompson {
			t.Fatalf("combined live+prior at MinVerified used %q, want thompson", p.Policy)
		}
		hits[p.Model]++
	}
	if hits["a"] < 850 {
		t.Fatalf("warmed arm won %d of 1000: %v", hits["a"], hits)
	}
}

func TestLiveOutcomesOverturnPriorAtMinVerified(t *testing.T) {
	two := []string{"a", "b"}
	priors := map[string]Prior{
		"a": {Alpha: 10, Beta: 0},
		"b": {Alpha: 0, Beta: 10},
	}
	live := map[string]Stat{
		"a": {N: MinVerified, Verified: MinVerified, Passed: 3},
		"b": {N: MinVerified, Verified: MinVerified, Passed: 27},
	}
	hits := map[string]int{}
	for i := range 1000 {
		p := Choose(two, live, priors, Rand(string(rune('A'+i%26))+string(rune(i))))
		if p.Policy != Thompson {
			t.Fatalf("policy %q, want thompson", p.Policy)
		}
		hits[p.Model]++
	}
	if hits["b"] < 850 {
		t.Fatalf("live winner b drew %d of 1000 (prior favored a): %v", hits["b"], hits)
	}
}

func TestFixedTierIgnoresEvalPriors(t *testing.T) {
	two := []string{"a", "b"}
	priors := map[string]Prior{
		"a": {Alpha: 10, Beta: 0},
		"b": {Alpha: 0, Beta: 10},
	}
	hits := map[string]int{}
	for i := range 1000 {
		p := ChooseIn("fixed:reviewer", two, nil, priors, Rand(string(rune('A'+i%26))+string(rune(i))))
		if p.Policy != Uniform {
			t.Fatalf("fixed tier with priors used %q, want uniform", p.Policy)
		}
		hits[p.Model]++
	}
	if hits["a"] < 420 || hits["a"] > 580 {
		t.Fatalf("fixed tier skewed by priors: %v", hits)
	}
}
