// Package route places a subagent spawn in a tier; each tier runs one model.
package route

import (
	"fmt"
	"slices"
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

// Request is the stdin of `paddock route place`.
type Request struct {
	Facts    Facts             `json:"facts"`
	Floor    float64           `json:"floor"`
	Tiers    map[string]string `json:"tiers"`
	Reviewer string            `json:"reviewer"`
}

// Placement is where a classified spawn runs, and why. It is the stdout of `paddock route place`.
type Placement struct {
	Model string `json:"model"`
	Tier  string `json:"tier"`
	Basis string `json:"basis"`
}

// Place maps facts to a tier, first match wins: review goes to the reviewer; security, and design that is
// critical, changes shared state or is classified below floor, to demanding; other design, a mutation,
// critical code, code whose approach is open or confidence below floor to standard; everything else,
// settled code included, to routine. A tier with no model steps up the ladder, never down, so sensitive work never lands on a
// cheaper tier; with none above it the Model is empty and the spawn fails open.
func Place(f Facts, floor float64, tiers map[string]string, reviewer string) Placement {
	if f.Review && reviewer != "" {
		return Placement{Model: reviewer, Tier: ReviewerTier, Basis: "review"}
	}
	tier, why := Routine, "no design, security, mutation, critical or open code"
	switch {
	case f.Review:
		tier, why = Standard, "review with no reviewer model"
	case f.Security:
		tier, why = Demanding, "security"
	case f.Design && (f.Critical || f.Mutates || f.Confidence < floor):
		tier, why = Demanding, "risky design"
	case f.Design:
		tier, why = Standard, "design"
	case f.Mutates:
		tier, why = Standard, "mutates shared state"
	case f.Critical:
		tier, why = Standard, "critical code"
	case f.Code && f.Open:
		tier, why = Standard, "code with an open approach"
	case f.Confidence < floor:
		tier, why = Standard, fmt.Sprintf("confidence %g below %g", f.Confidence, floor)
	}
	for _, t := range ladder[slices.Index(ladder, tier):] {
		if tiers[t] != "" {
			return Placement{Model: tiers[t], Tier: t, Basis: why}
		}
	}
	return Placement{Tier: tier, Basis: why}
}
