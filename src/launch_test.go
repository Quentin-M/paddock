package main

import "testing"

func TestShouldPinSessionID(t *testing.T) {
	cases := []struct {
		argv []string
		want bool
	}{
		{[]string{"claude"}, true},
		{[]string{"claude", "--model", "opus"}, true},
		{[]string{"claude", "--resume"}, false},
		{[]string{"claude", "-r"}, false},
		{[]string{"claude", "--resume=abc-123"}, false},
		{[]string{"claude", "--resume", "abc-123"}, false},
		{[]string{"claude", "--resume", "abc-123", "--fork-session"}, false},
		{[]string{"claude", "--resume", "--model", "opus"}, false},
		{[]string{"claude", "--fork-session"}, false},
		{[]string{"claude", "--continue"}, false},
		{[]string{"claude", "-c"}, false},
		{[]string{"claude", "--session-id", "x"}, false},
		{[]string{"claude", "--session-id=x"}, false},
		{[]string{"claude", "--", "--resume"}, true},
	}
	for _, c := range cases {
		if got := shouldPinSessionID(c.argv); got != c.want {
			t.Errorf("shouldPinSessionID(%v) = %v, want %v", c.argv, got, c.want)
		}
	}
}
