package cost

import "testing"

func TestPriceOfClaude56(t *testing.T) {
	for model, want := range map[string]price{
		"claude-opus-5-6":                price{4, 20, 0.2, 5, 8},
		"agentgateway/claude-opus-5-6":   price{4, 20, 0.2, 5, 8},
		"claude-sonnet-5-6":              price{2, 10, 0.1, 2.5, 4},
		"agentgateway/claude-sonnet-5-6": price{2, 10, 0.1, 2.5, 4},
	} {
		if got := priceOf(model); got != want {
			t.Errorf("priceOf(%q) = %+v, want %+v", model, got, want)
		}
	}
}
