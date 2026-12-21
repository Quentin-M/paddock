package cost

import "strings"

// price is dollars per million tokens.
type price struct {
	input, output, cacheRead, cacheWrite5m, cacheWrite1h float64
}

// prices are list prices by model family, matched on the bare model id. Claude Code logs no cost,
// so every call is priced here; omp logs its own, and is priced here only when it logged 0 for
// tokens it billed. A model not listed costs 0 and is still recorded.
var prices = []struct {
	family string
	price  price
}{
	{"fable-5-2", price{8, 40, 0.2, 10, 16}},
	{"opus-5-6", price{4, 20, 0.2, 5, 8}},
	{"sonnet-5-6", price{2, 10, 0.1, 2.5, 4}},
	{"opus-5-5", price{4, 20, 0.2, 5, 8}},
	{"sonnet-5-5", price{2, 10, 0.1, 2.5, 4}},
	{"haiku-5-5", price{0.1, 0.5, 0.01, 0.125, 0.2}},
	{"amazon-ergo-1.0", price{input: 1, output: 3, cacheRead: 0.1}},
	{"gpt-6.1-sol", price{input: 2, output: 10, cacheRead: 0.2}},
	{"gpt-6.2-sol", price{input: 2, output: 10, cacheRead: 0.2}},
	{"gpt-6.1-terra", price{input: 1, output: 5, cacheRead: 0.1}},
	{"gpt-6-luna", price{input: 0.1, output: 0.5, cacheRead: 0.01}},
	{"gemini-4-neon", price{input: 3, output: 15, cacheRead: 0.15}},
	{"gemini-helium", price{input: 1.5, output: 7.5, cacheRead: 0.075}},
	{"gemini-4-hydrogen", price{input: 1.5, output: 7.5, cacheRead: 0.075}},
	{"gemini-4-carbon", price{input: 4, output: 20, cacheRead: 0.2}},
}

func priceOf(model string) price {
	bare := model[strings.LastIndex(model, "/")+1:]
	for _, p := range prices {
		if strings.Contains(bare, p.family) {
			return p.price
		}
	}
	return price{}
}

// tokens are the five billed counts of one request.
type tokens struct {
	input, output, cacheRead, cacheWrite5m, cacheWrite1h int64
}

// context is what the model read on the way in.
func (t tokens) context() int64 { return t.input + t.cacheRead + t.cacheWrite5m + t.cacheWrite1h }

// spend is the dollars of one request by token type.
type spend struct {
	input, output, cacheRead, cacheWrite float64
}

func (s spend) total() float64 { return s.input + s.output + s.cacheRead + s.cacheWrite }

func (p price) spend(t tokens) spend {
	const million = 1e6
	return spend{
		input:      float64(t.input) * p.input / million,
		output:     float64(t.output) * p.output / million,
		cacheRead:  float64(t.cacheRead) * p.cacheRead / million,
		cacheWrite: (float64(t.cacheWrite5m)*p.cacheWrite5m + float64(t.cacheWrite1h)*p.cacheWrite1h) / million,
	}
}
