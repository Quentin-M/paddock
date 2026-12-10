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

func count(t *testing.T, stats map[string]Stat, draws int) (map[string]int, string) {
	t.Helper()
	got, policy := map[string]int{}, ""
	for i := range draws {
		p := Choose(arms, stats, Rand(string(rune('A'+i%26))+string(rune(i))))
		got[p.Model]++
		policy = p.Policy
	}
	return got, policy
}

func TestSingleArmWinsWithItsStats(t *testing.T) {
	got := Choose([]string{"only"}, map[string]Stat{"only": {N: 4, Verified: 2, Passed: 1}, "other": {N: 9}}, Rand("s"))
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
		first := Choose(arms, stats, Rand("spawn-1"))
		for range 20 {
			if again := Choose(arms, stats, Rand("spawn-1")); !reflect.DeepEqual(first, again) {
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
	got := Choose(arms, nil, Rand("x"))
	want := map[string]Stat{"a": {}, "b": {}, "c": {}}
	if got.Policy != Uniform || !reflect.DeepEqual(got.Stats, want) {
		t.Fatalf("got %+v", got)
	}
}
