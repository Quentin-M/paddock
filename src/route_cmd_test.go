package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRoutePlacePrintsContractJSON(t *testing.T) {
	var out bytes.Buffer
	code, err := routePlace(strings.NewReader(`{"facts":{"review":true,"confidence":1},"floor":0.7,`+
		`"tiers":{"routine":"gw/amazon-ergo-1.0"},"reviewer":"gw/gpt-6.1-sol"}`), &out)
	want := `{"model":"gw/gpt-6.1-sol","tier":"fixed:reviewer","basis":"review"}` + "\n"
	if code != 0 || err != nil || out.String() != want {
		t.Fatalf("code %d err %v out %q, want %q", code, err, out.String(), want)
	}
}

func TestRoutePlaceRejectsATierWithNoModelAndBadJSON(t *testing.T) {
	for _, in := range []string{`{"facts":{"code":true},"tiers":{}}`, `nope`} {
		var out bytes.Buffer
		if code, err := routePlace(strings.NewReader(in), &out); code != 2 || err == nil || out.Len() != 0 {
			t.Fatalf("%q: code %d err %v out %q", in, code, err, out.String())
		}
	}
}
