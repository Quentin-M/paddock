package warm

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/sys"
)

const rule = "────────────────────────────────"

func screen(box ...string) string {
	return "  ⎿  done\n\n" + rule + "\n" + strings.Join(box, "\n") + "\n" + rule + "\n  status line\n"
}

func TestParseBox(t *testing.T) {
	for _, c := range []struct {
		name, screen string
		want         []string
		ok           bool
	}{
		{"empty box", screen("❯ "), []string{""}, true},
		{"draft", screen("❯ half a thought   "), []string{"half a thought"}, true},
		{"nbsp after the marker", screen("❯\u00a0hi"), []string{"hi"}, true},
		{"wrapped lines lose their indent", screen("❯ one two", "  three"), []string{"one two", "three"}, true},
		{"a marker typed later in the box stays", screen("❯ one", "  ❯two"), []string{"one", "❯two"}, true},
		{"the box is the lowest pair that opens with the marker",
			rule + "\n❯ old\n" + rule + "\nmessage\n" + rule + "\n❯ new\n" + rule + "\n", []string{"new"}, true},
		{"rules around something else are no box", rule + "\nPermission dialog\n" + rule + "\n", nil, false},
		{"no rules", "❯ hi\n", nil, false},
		{"one rule", rule + "\n❯ hi\n", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := parseBox(c.screen)
			if ok != c.ok || fmt.Sprint(got) != fmt.Sprint(c.want) {
				t.Errorf("parseBox = %q, %v; want %q, %v", got, ok, c.want, c.ok)
			}
		})
	}
}

func TestHasDraft(t *testing.T) {
	if hasDraft([]string{"", " ", "\t"}) || !hasDraft([]string{"", "h"}) {
		t.Error("hasDraft")
	}
}

func TestBoxHoldsOnlyWhatWrappingProduces(t *testing.T) {
	const ping = "[cache-warmer] Keep-alive ping to hold the prompt cache. Reply with only: ok"
	for _, c := range []struct {
		name string
		box  []string
		want bool
	}{
		{"one line", []string{ping}, true},
		{"wrapped at spaces, the space dropped", []string{"[cache-warmer] Keep-alive ping to", "hold the prompt cache. Reply", "with only: ok"}, true},
		{"split mid-word", []string{"[cache-warmer] Keep-al", "ive ping to hold the prompt cache. Reply with only: ok"}, true},
		{"a character added at the end", []string{ping + "h"}, false},
		{"a character added in the middle", []string{"[cache-warmer] Keep-alive pingh to hold the prompt cache. Reply with only: ok"}, false},
		{"a space added", []string{"[cache-warmer] Keep-alive ping  to hold the prompt cache. Reply with only: ok"}, false},
		{"a space typed into a word", []string{"[cache-wa rmer] Keep-alive ping to hold the prompt cache. Reply with only: ok"}, false},
		{"a marker typed after it", []string{ping + "❯"}, false},
		{"a piece missing", []string{"[cache-warmer] Keep-alive ping to", "with only: ok"}, false},
		{"text left over", []string{"[cache-warmer] Keep-alive ping to"}, false},
		{"an empty line between", []string{"[cache-warmer] Keep-alive ping to", "", "hold the prompt cache. Reply with only: ok"}, false},
		{"nothing", nil, false},
		{"longer than the ping", []string{ping + " and more"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := boxHolds(c.box, ping); got != c.want {
				t.Errorf("boxHolds(%q) = %v, want %v", c.box, got, c.want)
			}
		})
	}
}

func TestDetectPicksTheInnermostTerminal(t *testing.T) {
	for _, c := range []struct {
		name string
		env  sys.Env
		want term
		ok   bool
	}{
		{"hc", sys.Env{"HC_TERMINAL_ID": "t7"}, term{muxHC, "t7"}, true},
		{"hc inside cmux", sys.Env{"HC_TERMINAL_ID": "t7", "CMUX_SURFACE_ID": "S"}, term{muxHC, "t7"}, true},
		{"tmux inside hc", sys.Env{"TERM_PROGRAM": "tmux", "TMUX_PANE": "%3", "HC_TERMINAL_ID": "t7"}, term{muxTmux, "%3"}, true},
		{"tmux in cmux", sys.Env{"TERM_PROGRAM": "tmux", "TMUX_PANE": "%3", "CMUX_SURFACE_ID": "S", "HERDR_PANE_ID": "p"}, term{muxTmux, "%3"}, true},
		{"herdr in cmux", sys.Env{"TERM_PROGRAM": "herdr", "HERDR_PANE_ID": "w0:p1", "CMUX_SURFACE_ID": "S"}, term{muxHerdr, "w0:p1"}, true},
		{"cmux", sys.Env{"CMUX_SURFACE_ID": "S"}, term{muxCmux, "S"}, true},
		{"tmux without a pane does not fall through to cmux", sys.Env{"TERM_PROGRAM": "tmux", "CMUX_SURFACE_ID": "S"}, term{}, false},
		{"none", sys.Env{"TERM_PROGRAM": "iTerm.app"}, term{}, false},
		{"a pane that reads as a flag", sys.Env{"CMUX_SURFACE_ID": "-x"}, term{}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := detect(c.env)
			if ok != c.ok || (ok && got != c.want) {
				t.Errorf("detect = %v, %v; want %v, %v", got, ok, c.want, c.ok)
			}
		})
	}
}

func TestConfigKnobs(t *testing.T) {
	d := configFrom(sys.Env{})
	if d.Pings != 3 || d.MinTokens != 50_000 || d.HasDelay || d.Flush != 2*time.Second || d.Settle != time.Second ||
		d.Hold != 5*time.Second || d.Poll != 200*time.Millisecond || d.Quiet != time.Second {
		t.Errorf("defaults = %+v", d)
	}
	for _, bad := range []string{"inf", "-inf", "nan", "0", "-1", "soon", ""} {
		if got := configFrom(sys.Env{"PADDOCK_WARM_HOLD": bad}).Hold; got != 5*time.Second {
			t.Errorf("HOLD=%q gave %v, want the 5 s default: an unbounded hold would let a send land in a later turn", bad, got)
		}
	}
	c := configFrom(sys.Env{"PADDOCK_WARM_HOLD": "1.5", "PADDOCK_WARM_DELAY": "0", "PADDOCK_WARM_PINGS": "2",
		"PADDOCK_WARM_FLUSH": "0.25", "PADDOCK_WARM_SETTLE": "0", "PADDOCK_WARM_MIN_TOKENS": "10"})
	if c.Hold != 1500*time.Millisecond || !c.HasDelay || c.Delay != 0 || c.Pings != 2 || c.Flush != 250*time.Millisecond ||
		c.Settle != 0 || c.MinTokens != 10 {
		t.Errorf("config = %+v", c)
	}
}

func TestTranscriptReaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	write := func(lines ...string) {
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	asst := func(side bool, in, read, create, h, m int, ts string) string {
		return fmt.Sprintf(`{"type":"assistant","isSidechain":%v,"timestamp":%q,"message":{"usage":{"input_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"cache_creation":{"ephemeral_1h_input_tokens":%d,"ephemeral_5m_input_tokens":%d}}}}`,
			side, ts, in, read, create, h, m)
	}
	write(asst(false, 1, 100, 10, 10, 0, "2026-12-07T10:00:00.000Z"), // 1h write
		asst(true, 1, 999999, 0, 0, 5, "2026-12-07T10:01:00.000Z"), // a subagent's: not the main thread
		asst(false, 5, 200, 0, 0, 0, "2026-12-07T10:02:00.000Z"),   // a read, no write: keeps the TTL above
		`{"type":"assistant","message":{"usage":{}}}`,              // synthetic: no tokens
		`{"type":"system","subtype":"away_summary","timestamp":"2026-12-07T11:00:00.000Z"}`,
		`{"type":"user","timestamp":"2026-12-07T10:03:00.000Z","message":{"content":"hi"}}`,
		`{"type":"ai-title","aiTitle":"x"}`, `not json`, ``)
	recs := tail(path)
	if got := cacheTTL(recs); got != 3600 {
		t.Errorf("TTL = %d, want 3600 from the newest main-thread cache write", got)
	}
	if got := contextTokens(recs); got != 205 {
		t.Errorf("tokens = %d, want 205: the newest main-thread request with usage", got)
	}
	if got := lastActivity(path); !got.Equal(time.Date(2026, 12, 7, 10, 3, 0, 0, time.UTC)) {
		t.Errorf("last activity = %v, want the user record, not the recap or metadata", got)
	}
	write(asst(false, 1, 100, 10, 0, 7, "2026-12-07T10:00:00Z"))
	if got := cacheTTL(tail(path)); got != 300 {
		t.Errorf("TTL = %d, want 300", got)
	}
	write(`{"type":"assistant","message":{"usage":{"input_tokens":90000}}}`)
	if got := cacheTTL(tail(path)); got != 0 {
		t.Errorf("TTL = %d, want none without a cache write", got)
	}
	if got := tail(filepath.Join(t.TempDir(), "missing")); got != nil {
		t.Errorf("tail of a missing file = %v", got)
	}
}

// A transcript past the read window starts mid-line; that fragment is dropped, not misread.
func TestTailOfALongTranscriptSkipsTheCutLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	big := `{"type":"user","timestamp":"2026-12-07T09:00:00Z","message":{"content":"` + strings.Repeat("x", tailBytes) + `"}}`
	last := `{"type":"assistant","timestamp":"2026-12-07T10:00:00Z","message":{"usage":{"input_tokens":7,"cache_creation":{"ephemeral_1h_input_tokens":1}}}}`
	if err := os.WriteFile(path, []byte(big+"\n"+big+"\n"+last+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	recs := tail(path)
	if len(recs) != 1 || cacheTTL(recs) != 3600 || contextTokens(recs) != 7 {
		t.Errorf("tail = %d records", len(recs))
	}
}
