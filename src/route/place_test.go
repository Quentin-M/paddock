package route

import "testing"

var threeTiers = map[string]string{Routine: "gw/amazon-ergo-1.0", Standard: "gw/gemini-helium", Demanding: "gw/gemini-4-neon"}

const reviewer = "gw/gpt-6.1-sol"

func TestPlaceSendsOnlySafeAndSpecifiedWorkToRoutine(t *testing.T) {
	for _, tc := range []struct {
		name  string
		facts Facts
		tier  string
	}{
		{"parse logs and summarize", Facts{Confidence: 0.9}, Routine},
		{"run the bench and report", Facts{Confidence: 0.7}, Routine},
		{"unsure about all-false facts", Facts{Confidence: 0.69}, Standard},
		{"implement a feature from its goal", Facts{Code: true, Confidence: 0.9}, Standard},
		{"make the exact edits the brief lists", Facts{Code: true, Specified: true, Confidence: 0.9}, Routine},
		{"unsure whether the edits are exact", Facts{Code: true, Specified: true, Confidence: 0.89}, Standard},
		{"make the listed edits, then push", Facts{Code: true, Specified: true, Mutates: true, Confidence: 0.9}, Standard},
		{"exact fix to the balance ledger", Facts{Code: true, Specified: true, Critical: true, Confidence: 0.9}, Standard},
		{"exact fix to a race", Facts{Code: true, Specified: true, Design: true, Confidence: 0.9}, Demanding},
		{"exact fix to an auth check", Facts{Code: true, Specified: true, Security: true, Confidence: 0.9}, Demanding},
		{"merge and deploy", Facts{Mutates: true, Confidence: 0.9}, Standard},
		{"read-only pen-test", Facts{Security: true, Confidence: 0.9}, Demanding},
		{"pick an architecture", Facts{Design: true, Code: true, Confidence: 0.9}, Demanding},
		{"diagnose at low confidence", Facts{Design: true, Confidence: 0.1}, Demanding},
		{"security review of a PR", Facts{Review: true, Security: true, Confidence: 0.9}, ReviewerTier},
	} {
		if got := Place(tc.facts, 0.7, threeTiers, reviewer); got.Tier != tc.tier {
			t.Errorf("%s: tier %s (%s), want %s", tc.name, got.Tier, got.Basis, tc.tier)
		}
	}
}

func TestPlaceStepsUpNeverDown(t *testing.T) {
	tiers := map[string]string{Standard: "gw/claude-opus-5-5"}
	if got := Place(Facts{Confidence: 1}, 0.7, tiers, ""); got.Tier != Standard || got.Model != tiers[Standard] {
		t.Fatalf("routine without a model placed %+v", got)
	}
	if got := Place(Facts{Review: true}, 0.7, tiers, ""); got.Tier != Standard {
		t.Fatalf("review without a reviewer placed %+v", got)
	}
	if got := Place(Facts{Design: true}, 0.7, tiers, ""); got.Model != "" {
		t.Fatalf("demanding without a model placed %+v, want none", got)
	}
	cheap := map[string]string{Routine: "gw/amazon-ergo-1.0"}
	for _, f := range []Facts{{Code: true}, {Mutates: true}, {Security: true}, {Design: true}, {Confidence: 0.1}} {
		if got := Place(f, 0.7, cheap, ""); got.Model != "" {
			t.Errorf("%+v placed on %s, want none", f, got.Model)
		}
	}
}
