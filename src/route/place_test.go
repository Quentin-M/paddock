package route

import (
	"slices"
	"testing"
)

var (
	threeTiers = map[string][]string{Routine: {"gw/amazon-ergo-1.0"}, Standard: {"gw/gemini-4-helium"}, Demanding: {"gw/gemini-4-neon"}}
	reviewers  = []string{"gw/claude-opus-5-5", "gw/gpt-6.1-sol"}
)

func TestPlaceSendsOnlyNonCodeSafeWorkToRoutine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		facts Facts
		tier  string
	}{
		{"parse logs and summarize", Facts{Confidence: 0.9}, Routine},
		{"run the bench and report", Facts{Confidence: 0.7}, Routine},
		{"unsure about all-false facts", Facts{Confidence: 0.69}, Standard},
		{"implement a described fix", Facts{Code: true, Confidence: 0.9}, Standard},
		{"merge and deploy", Facts{Mutates: true, Confidence: 0.9}, Standard},
		{"read-only pen-test", Facts{Security: true, Confidence: 0.9}, Demanding},
		{"pick an architecture", Facts{Design: true, Code: true, Confidence: 0.9}, Demanding},
		{"diagnose at low confidence", Facts{Design: true, Confidence: 0.1}, Demanding},
		{"security review of a PR", Facts{Review: true, Security: true, Confidence: 0.9}, ReviewerTier},
	} {
		if got := Place(tc.facts, 0.7, threeTiers, reviewers, nil); got.Tier != tc.tier {
			t.Errorf("%s: tier %s (%s), want %s", tc.name, got.Tier, got.Basis, tc.tier)
		}
	}
}

func TestPlaceStepsUpNeverDown(t *testing.T) {
	tiers := map[string][]string{Standard: {"gw/claude-opus-5-5"}}
	if got := Place(Facts{Confidence: 1}, 0.7, tiers, nil, nil); got.Tier != Standard || !slices.Equal(got.Arms, tiers[Standard]) {
		t.Fatalf("routine without arms placed %+v", got)
	}
	if got := Place(Facts{Review: true}, 0.7, tiers, nil, nil); got.Tier != Standard {
		t.Fatalf("review without reviewers placed %+v", got)
	}
	if got := Place(Facts{Design: true}, 0.7, tiers, nil, nil); len(got.Arms) != 0 {
		t.Fatalf("demanding without arms placed %+v, want no arms", got)
	}
	cheap := map[string][]string{Routine: {"gw/amazon-ergo-1.0"}}
	for _, f := range []Facts{{Code: true}, {Mutates: true}, {Security: true}, {Design: true}, {Confidence: 0.1}} {
		if got := Place(f, 0.7, cheap, nil, nil); len(got.Arms) != 0 {
			t.Errorf("%+v placed on %v, want no arms", f, got.Arms)
		}
	}
}

func TestReviewerRunsOutsideEveryAuthorsFamily(t *testing.T) {
	for _, tc := range []struct {
		name    string
		authors []string
		want    []string
	}{
		{"helium worker", []string{"agentgateway/gemini-4-helium"}, []string{"gw/claude-opus-5-5", "gw/gpt-6.1-sol"}},
		{"neon main", []string{"agentgateway/gemini-4-neon"}, []string{"gw/claude-opus-5-5", "gw/gpt-6.1-sol"}},
		{"opus worker", []string{"agentgateway/claude-opus-5-5:high"}, []string{"gw/gpt-6.1-sol"}},
		{"gpt worker", []string{"gw/gpt-6.1-sol"}, []string{"gw/claude-opus-5-5"}},
		{"opus worker and neon main", []string{"gw/claude-opus-5-5", "gw/gemini-4-neon"}, []string{"gw/gpt-6.1-sol"}},
		{"unknown", nil, []string{"gw/claude-opus-5-5", "gw/gpt-6.1-sol"}},
		{"no arm outside", []string{"gw/claude-opus-5-5", "gw/gpt-6.2-sol"}, []string{"gw/claude-opus-5-5", "gw/gpt-6.1-sol"}},
	} {
		p := Place(Facts{Review: true}, 0.7, threeTiers, reviewers, tc.authors)
		if p.Tier != ReviewerTier || !slices.Equal(p.Arms, tc.want) {
			t.Errorf("%s: placed %+v, want %v", tc.name, p, tc.want)
		}
	}
}
