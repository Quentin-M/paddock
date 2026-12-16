package route

import (
	"fmt"
	"slices"
	"strings"
)

// Tier names, cheapest first.
const (
	Routine   = "routine"
	Standard  = "standard"
	Demanding = "demanding"
)

// ReviewerTier is the tier every review spawn is logged under.
const ReviewerTier = "fixed:reviewer"

var ladder = []string{Routine, Standard, Demanding}

// Placement is where a classified spawn runs: its tier, the arms to pick from, and why.
type Placement struct {
	Tier  string
	Arms  []string
	Basis string
}

// Place maps facts to a tier, first match wins: review goes to the reviewer outside every author's
// family; security or design to demanding; code, a mutation, or confidence below floor to
// standard; everything else to routine. A tier with no arms steps up the ladder, then down.
func Place(f Facts, floor float64, tiers map[string][]string, reviewers, authors []string) Placement {
	if f.Review && len(reviewers) > 0 {
		m := Reviewer(reviewers, authors)
		return Placement{Tier: ReviewerTier, Arms: []string{m}, Basis: reviewBasis(authors, m)}
	}
	tier, why := Routine, "no code, design, security or mutation"
	switch {
	case f.Review:
		tier, why = Standard, "review with no reviewer arms"
	case f.Security:
		tier, why = Demanding, "security"
	case f.Design:
		tier, why = Demanding, "design"
	case f.Code:
		tier, why = Standard, "code"
	case f.Mutates:
		tier, why = Standard, "mutates remote state"
	case f.Confidence < floor:
		tier, why = Standard, fmt.Sprintf("confidence %g below %g", f.Confidence, floor)
	}
	at := slices.Index(ladder, tier)
	for _, t := range append(slices.Clone(ladder[at:]), reversed(ladder[:at])...) {
		if len(tiers[t]) > 0 {
			return Placement{Tier: t, Arms: tiers[t], Basis: why}
		}
	}
	return Placement{Tier: tier, Basis: why}
}

// Reviewer is the first arm outside every author's family. With no known author, or no arm
// outside them all, it is the last arm.
func Reviewer(arms, authors []string) string {
	if len(authors) > 0 {
		families := make([]string, len(authors))
		for i, a := range authors {
			families[i] = Family(a)
		}
		for _, a := range arms {
			if !slices.Contains(families, Family(a)) {
				return a
			}
		}
	}
	return arms[len(arms)-1]
}

// Family is a model's maker, the id's first word: agentgateway/claude-opus-5-5:high is claude.
func Family(ref string) string {
	id, _, _ := strings.Cut(ref[strings.LastIndex(ref, "/")+1:], ":")
	family, _, _ := strings.Cut(id, "-")
	return family
}

func reviewBasis(authors []string, m string) string {
	if len(authors) == 0 {
		return "review, authors unknown: " + m
	}
	return fmt.Sprintf("review of %s: %s", strings.Join(authors, ", "), m)
}

func reversed(s []string) []string {
	out := slices.Clone(s)
	slices.Reverse(out)
	return out
}
