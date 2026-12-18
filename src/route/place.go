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

// Place maps facts to a tier, first match wins: review goes to every reviewer outside every author's
// family; security or design to demanding; code, a mutation, or confidence below floor to
// standard; everything else to routine. A tier with no arms steps up the ladder, never down, so
// sensitive work never lands on a cheaper tier; with no arms above it the spawn fails open.
func Place(f Facts, floor float64, tiers map[string][]string, reviewers, authors []string) Placement {
	if f.Review && len(reviewers) > 0 {
		arms := Reviewers(reviewers, authors)
		return Placement{Tier: ReviewerTier, Arms: arms, Basis: reviewBasis(authors, arms)}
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
	for _, t := range ladder[slices.Index(ladder, tier):] {
		if len(tiers[t]) > 0 {
			return Placement{Tier: t, Arms: tiers[t], Basis: why}
		}
	}
	return Placement{Tier: tier, Basis: why}
}

// Reviewers returns every arm outside every author's family. With no known author, or no arm
// outside them all, it returns all arms.
func Reviewers(arms, authors []string) []string {
	if len(authors) == 0 {
		return arms
	}
	families := make([]string, len(authors))
	for i, a := range authors {
		families[i] = Family(a)
	}
	var outside []string
	for _, a := range arms {
		if !slices.Contains(families, Family(a)) {
			outside = append(outside, a)
		}
	}
	if len(outside) > 0 {
		return outside
	}
	return arms
}

// Family is a model's maker, the id's first word: agentgateway/claude-opus-5-5:high is claude.
func Family(ref string) string {
	id, _, _ := strings.Cut(ref[strings.LastIndex(ref, "/")+1:], ":")
	family, _, _ := strings.Cut(id, "-")
	return family
}

func reviewBasis(authors, arms []string) string {
	if len(authors) == 0 {
		return "review, authors unknown: " + strings.Join(arms, ", ")
	}
	return fmt.Sprintf("review of %s: %s", strings.Join(authors, ", "), strings.Join(arms, ", "))
}
