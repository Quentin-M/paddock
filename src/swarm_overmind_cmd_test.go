package main

import (
	"reflect"
	"testing"

	"github.com/Quentin-M/paddock/swarm"
)

func TestParseHubSend(t *testing.T) {
	got, stdin, err := parseHubSend([]string{"--to", "sam:a,sam:b", "--kind=verdict", "--sha", "abc", "--body", "Approved both"})
	want := swarm.HubSendPayload{To: []string{"sam:a", "sam:b"}, Kind: "verdict", Refs: map[string]string{"sha": "abc"}, Body: "Approved both"}
	if err != nil || stdin || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v stdin=%v err=%v, want %+v", got, stdin, err, want)
	}
	for _, args := range [][]string{{"--help"}, {"--bdy", "x"}, {"--to"}, {"--ref", "nokey", "x"}} {
		if p, _, err := parseHubSend(args); err == nil {
			t.Errorf("parseHubSend(%q) = %+v, want an error", args, p)
		}
	}
	for want, args := range map[string][]string{
		"--force is wrong": {"--force is wrong"},
		"--force":          {"--", "--force"},
		"two words":        {"two", "words"},
	} {
		if p, _, err := parseHubSend(args); err != nil || p.Body != want {
			t.Errorf("parseHubSend(%q) body = %q, %v; want %q", args, p.Body, err, want)
		}
	}
}

func TestHubSender(t *testing.T) {
	ups := []swarm.Uplink{
		{LocalRoom: "r1", Hub: "team", QueenID: "q:r1"},
		{LocalRoom: "r2", Hub: "team", QueenID: "q:r2"},
		{LocalRoom: "r3", Hub: "solo", QueenID: "q:r3"},
	}
	for _, tc := range []struct{ hub, room, want string }{
		{"team", "r2", "q:r2"},
		{"team", "new", "q:new"},
		{"team", "", ""},
		{"solo", "", "q:r3"},
	} {
		if got := hubSender(ups, tc.hub, tc.room, "q:{{room}}"); got != tc.want {
			t.Errorf("hubSender(%s, %q) = %q, want %q", tc.hub, tc.room, got, tc.want)
		}
	}
}
