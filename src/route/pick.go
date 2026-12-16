// Package route places a subagent spawn in a tier and picks the model it runs on within that tier.
package route

import (
	"hash/fnv"
	"math"
	"math/rand/v2"
	"strings"
)

// Policy names, as printed by `paddock route pick`.
const (
	Single   = "single"
	Uniform  = "uniform"
	Thompson = "thompson"
)

// MinVerified is how many verified outcomes every arm needs before outcomes steer the pick.
const MinVerified = 30

// ExploreShare is the share of Thompson picks drawn uniformly instead.
const ExploreShare = 0.1

// Request is the stdin of `paddock route pick`. With Facts, Place chooses the tier and arms from
// Floor, Tiers, Reviewers and Authors; otherwise Tier and Arms are taken as given.
type Request struct {
	Intervention string              `json:"intervention"`
	Tier         string              `json:"tier,omitempty"`
	Arms         []string            `json:"arms,omitempty"`
	Facts        *Facts              `json:"facts,omitempty"`
	Floor        float64             `json:"floor,omitempty"`
	Tiers        map[string][]string `json:"tiers,omitempty"`
	Reviewers    []string            `json:"reviewers,omitempty"`
	Authors      []string            `json:"authors,omitempty"`
	Seed         string              `json:"seed"`
	EvalPrior    *bool               `json:"eval_prior,omitempty"`
}

// Stat is what the ledger knows about one arm.
type Stat struct {
	N        int `json:"n"`
	Verified int `json:"verified"`
	Passed   int `json:"passed"`
}

// Prior is Beta pseudo-counts from offline evals for one arm.
type Prior struct {
	Alpha float64 `json:"alpha"`
	Beta  float64 `json:"beta"`
}

// Pick is the stdout of `paddock route pick`.
type Pick struct {
	Model  string          `json:"model"`
	Policy string          `json:"policy"`
	Stats  map[string]Stat `json:"stats"`
}

// Rand returns the generator for a seed, so one seed always draws the same.
func Rand(seed string) *rand.Rand {
	h := fnv.New64a()
	h.Write([]byte(seed))
	a := h.Sum64()
	h.Write([]byte{0})
	return rand.New(rand.NewPCG(a, h.Sum64()))
}

// Choose picks one of arms. A lone arm wins outright. When priors gives every arm positive weight,
// Thompson sampling runs from the first draw on Beta(passed+alpha+1, failed+beta+1) with
// ExploreShare uniform draws. Otherwise every arm must reach MinVerified combined live verified and
// prior pseudo-counts before leaving uniform exploration. A nil stats or priors map reads as zeros.
func Choose(arms []string, stats map[string]Stat, priors map[string]Prior, rng *rand.Rand) Pick {
	seen := make(map[string]Stat, len(arms))
	for _, a := range arms {
		seen[a] = stats[a]
	}
	if len(arms) == 1 {
		return Pick{Model: arms[0], Policy: Single, Stats: seen}
	}
	allPrior := len(priors) > 0
	warm := true
	for _, a := range arms {
		p := priors[a]
		w := max(p.Alpha, 0) + max(p.Beta, 0)
		if w <= 0 {
			allPrior = false
		}
		if float64(seen[a].Verified)+w < MinVerified {
			warm = false
		}
	}
	if !allPrior && !warm {
		return Pick{Model: arms[rng.IntN(len(arms))], Policy: Uniform, Stats: seen}
	}
	if rng.Float64() < ExploreShare {
		return Pick{Model: arms[rng.IntN(len(arms))], Policy: Thompson, Stats: seen}
	}
	best, top := 0, -1.0
	for i, a := range arms {
		s := seen[a]
		p := priors[a]
		alpha := float64(s.Passed) + max(p.Alpha, 0) + 1
		b := float64(max(s.Verified-s.Passed, 0)) + max(p.Beta, 0) + 1
		if v := beta(rng, alpha, b); v > top {
			best, top = i, v
		}
	}
	return Pick{Model: arms[best], Policy: Thompson, Stats: seen}
}

// IsFixed reports whether tier names a fixed arm set, such as fixed:reviewer. Its arms are compared
// in the report, never steered by outcomes.
func IsFixed(tier string) bool { return strings.HasPrefix(tier, "fixed:") }

// ChooseIn is Choose for the tier: a fixed tier stays uniform whatever the counts or priors, so a
// reviewer that approves everything cannot win the pick.
func ChooseIn(tier string, arms []string, stats map[string]Stat, priors map[string]Prior, rng *rand.Rand) Pick {
	if !IsFixed(tier) || len(arms) == 1 {
		return Choose(arms, stats, priors, rng)
	}
	seen := make(map[string]Stat, len(arms))
	for _, a := range arms {
		seen[a] = stats[a]
	}
	return Pick{Model: arms[rng.IntN(len(arms))], Policy: Uniform, Stats: seen}
}

func beta(rng *rand.Rand, a, b float64) float64 {
	x, y := gamma(rng, a), gamma(rng, b)
	return x / (x + y)
}

// gamma draws Gamma(shape, 1) for shape >= 1 (Marsaglia and Tsang).
func gamma(rng *rand.Rand, shape float64) float64 {
	d := shape - 1.0/3
	c := 1 / math.Sqrt(9*d)
	for {
		x := rng.NormFloat64()
		v := 1 + c*x
		if v <= 0 {
			continue
		}
		v = v * v * v
		u := rng.Float64()
		if math.Log(u) < 0.5*x*x+d-d*v+d*math.Log(v) {
			return d * v
		}
	}
}
