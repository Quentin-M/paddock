package warm

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Quentin-M/paddock/sys"
)

// The detached timer and quiet pass re-run the binary as `<bin> warm ...`: the test binary stands
// in for paddock.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "warm" {
		code := Runner{Env: sys.OSEnv(), Self: os.Args[0], Stdin: os.Stdin}.Run(os.Args[2:])
		os.Exit(code)
	}
	os.Exit(m.Run())
}

// fakeTerminal is cmux, herdr, hc and tmux in one script. It draws Claude Code's input box from
// $FAKE_BOX; typed text lands in the box, Enter clears it, and every call is logged to $FAKE_LOG
// (cmux bare, the others with the tool's name in front). hc send logs one line and keeps the text
// in $FAKE_DIR/sent.N; FAKE_HC_HOLD / FAKE_HC_RELEASE hold it, FAKE_HC_IGNORE_TERM makes it survive TERM.
const fakeTerminal = `#!/usr/bin/env bash
name=$(basename "$0")
[ "$1" = --json ] && shift
op=call text= logargs=$*
case $name in
  cmux) case $1 in
      read-screen) op=read ;;
      list-notifications) echo "list-notifications" >>"$FAKE_LOG"; cat "$FAKE_NOTES"; exit 0 ;;
      send) op=type text=$4 ;;
      send-key) op=enter ;;
    esac ;;
  herdr) case $2 in
      read) op=read; [ "$4 $5" = "--source detection" ] || FAKE_SCREEN_FAIL=1 ;;
      send-text) op=type text=$4 ;;
      send-keys) op=enter ;;
    esac ;;
  hc) case $1 in
      read) op=read ;;
      send) op=send; text=$3
        n=$(($(cat "$FAKE_DIR/hc-n" 2>/dev/null || echo 0) + 1)); echo "$n" >"$FAKE_DIR/hc-n"
        printf '%s' "$text" >"$FAKE_DIR/sent.$n"
        [ -z "${FAKE_HC_IGNORE_TERM:-}" ] || trap '' TERM
        : >"$FAKE_DIR/hc-started"
        if [ -n "${FAKE_HC_HOLD:-}" ]; then
          sleep "$FAKE_HC_HOLD" & echo $! >"$FAKE_DIR/hc-sleep"; wait $!
        fi
        while [ -n "${FAKE_HC_RELEASE:-}" ] && [ ! -e "$FAKE_DIR/hc-release" ]; do
          sleep 0.02 & echo $! >"$FAKE_DIR/hc-sleep"; wait $!
        done
        logargs="$1 $2 sent.$n" ;;
    esac ;;
  tmux) case $1:$4 in
      display-message:*) echo "${FAKE_TMUX_MODE:-0}"; exit 0 ;;
      capture-pane:*) op=read ;;
      send-keys:-l) op=type text=$5 ;;
      send-keys:Enter) op=enter ;;
    esac ;;
esac
case $op in
  read)
    [ -n "${FAKE_SCREEN_FAIL:-}" ] && exit 1
    n=$(($(cat "$FAKE_READS" 2>/dev/null || echo 0) + 1))
    echo "$n" >"$FAKE_READS"
    [ "$n" = "${FAKE_TYPE_ON_READ:-}" ] && printf h >>"$FAKE_BOX"
    rule=────────────────────────────────
    box=$(cat "$FAKE_BOX")
    case ${FAKE_WRAP:-} in
      word) box=$(printf '%s' "$box" | fold -s -w 30 | sed -e 's/ $//' -e '2,$s/^/  /') ;;
      hard) box=$(printf '%s' "$box" | fold -w 30 | sed '2,$s/^/  /') ;;
    esac
    printf '  ⎿  done\n\n%s\n❯ %s\n%s\n  status line\n' "$rule" "$box" "$rule"
    exit 0 ;;
  type)
    [ -n "${FAKE_USER_SPACE:-}" ] && text="${text:0:FAKE_USER_SPACE} ${text:FAKE_USER_SPACE}"
    printf '%s%s' "$text" "${FAKE_USER_TYPES:-}" >>"$FAKE_BOX" ;;
  enter) : >"$FAKE_BOX" ;;
  send) : >"$FAKE_BOX" ;;
esac
[ "$name" = cmux ] && name= || name="$name "
printf '%s%s\n' "$name" "$logargs" >>"$FAKE_LOG"
`

const sid = "S1"

// rig is one session in a temp dir: fake terminals on PATH, a stand-in Claude Code process, and
// every timing knob cut to a fraction of a second.
type rig struct {
	t                *testing.T
	dir, state, tr   string
	env              sys.Env
	claude           *exec.Cmd
	flush, delay, st time.Duration
}

func newRig(t *testing.T) *rig {
	t.Helper()
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(dir, "fake-terminal")
	if err := os.WriteFile(fake, []byte(fakeTerminal), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"cmux", "herdr", "hc", "tmux"} {
		if err := os.Symlink(fake, filepath.Join(bin, n)); err != nil {
			t.Fatal(err)
		}
	}
	r := &rig{t: t, dir: dir, state: filepath.Join(dir, "state"), tr: filepath.Join(dir, "transcript.jsonl"),
		flush: 100 * time.Millisecond, delay: 400 * time.Millisecond, st: 100 * time.Millisecond}
	r.env = sys.Env{
		"PATH": bin + ":" + os.Getenv("PATH"), "HOME": dir, "CMUX_SURFACE_ID": "SURF-1",
		"FAKE_DIR": dir, "FAKE_LOG": filepath.Join(dir, "calls.log"), "FAKE_BOX": filepath.Join(dir, "box.txt"),
		"FAKE_READS": filepath.Join(dir, "reads"), "FAKE_NOTES": filepath.Join(dir, "notes.json"),
		"PADDOCK_WARM_FLUSH": "0.1", "PADDOCK_WARM_DELAY": "0.4", "PADDOCK_WARM_SETTLE": "0.1",
		"PADDOCK_WARM_POLL": "0.05", "PADDOCK_WARM_HOLD": "5", "PADDOCK_WARM_QUIET": "0.1",
	}
	r.writeFile(r.env["FAKE_NOTES"], "[]")
	r.writeFile(r.env["FAKE_BOX"], "")
	r.writeFile(r.env["FAKE_LOG"], "")
	r.claude = exec.Command("sleep", "600")
	if err := r.claude.Start(); err != nil {
		t.Fatal(err)
	}
	r.env["CLAUDE_PID"] = strconv.Itoa(r.claude.Process.Pid)
	t.Cleanup(func() {
		r.killClaude()
		for _, f := range r.glob(filepath.Join(r.sdir(), "timer.*")) {
			if pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(f), "timer.")); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	return r
}

func (r *rig) sdir() string { return filepath.Join(r.state, "warm", sid) }

func (r *rig) glob(pat string) []string {
	m, _ := filepath.Glob(pat)
	return m
}

func (r *rig) writeFile(path, s string) {
	r.t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) readFile(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func (r *rig) killClaude() {
	if r.claude.ProcessState == nil {
		_ = r.claude.Process.Kill()
		_ = r.claude.Wait() // a zombie still shows in ps
	}
}

// set and unset change the environment every later hook and timer sees.
func (r *rig) set(kv ...string) {
	for i := 0; i < len(kv); i += 2 {
		r.env[kv[i]] = kv[i+1]
	}
}
func (r *rig) unset(keys ...string) {
	for _, k := range keys {
		delete(r.env, k)
	}
}

// transcript is one assistant record with a cache write of that TTL ("1h", "5m", "") and context.
func (r *rig) transcript(ttl string, tokens int) {
	var h, m int
	switch ttl {
	case "1h":
		h = 500
	case "5m":
		m = 500
	}
	r.writeFile(r.tr, fmt.Sprintf(`{"type":"assistant","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":%d,"cache_creation_input_tokens":500,"cache_creation":{"ephemeral_1h_input_tokens":%d,"ephemeral_5m_input_tokens":%d}}}}`+"\n",
		tokens, h, m))
}

func (r *rig) appendTranscript(lines ...string) {
	f, err := os.OpenFile(r.tr, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		r.t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		fmt.Fprintln(f, l)
	}
}

func stamp() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

// runner is a hook invocation with the given payload on stdin.
func (r *rig) runner(stdin []byte) Runner {
	return Runner{Env: r.env, State: r.state, Self: os.Args[0], Stdin: bytes.NewReader(stdin)}
}

func (r *rig) hook(sub, prompt string) int {
	b, _ := json.Marshal(map[string]string{"session_id": sid, "transcript_path": r.tr, "prompt": prompt, "cwd": "/"})
	return r.runner(b).Run([]string{sub})
}

func (r *rig) stop()              { r.t.Helper(); r.expectExit(r.hook("stop", "")) }
func (r *rig) prompt(text string) { r.t.Helper(); r.expectExit(r.hook("prompt", text)) }
func (r *rig) end()               { r.t.Helper(); r.expectExit(r.hook("end", "")) }
func (r *rig) expectExit(code int) {
	r.t.Helper()
	if code != 0 {
		r.t.Fatalf("hook exited %d, want 0", code)
	}
}

func (r *rig) log() string   { return r.readFile(filepath.Join(r.state, "warm", "warmer.log")) }
func (r *rig) calls() string { return r.readFile(r.env["FAKE_LOG"]) }
func (r *rig) pings() string { return strings.TrimSpace(r.readFile(filepath.Join(r.sdir(), "pings"))) }

var (
	sendRE  = regexp.MustCompile(`(?m)^(send |herdr pane send-text |hc send |tmux send-keys -t \S+ -l )`)
	enterRE = regexp.MustCompile(`(?m)^(send-key |herdr pane send-keys |hc send |tmux send-keys -t \S+ Enter)`)
)

func (r *rig) sends() int  { return len(sendRE.FindAllString(r.calls(), -1)) }
func (r *rig) enters() int { return len(enterRE.FindAllString(r.calls(), -1)) }

// hcTexts are the texts hc send was given, in order.
func (r *rig) hcTexts() []string {
	var out []string
	for i := 1; ; i++ {
		b, err := os.ReadFile(filepath.Join(r.dir, "sent."+strconv.Itoa(i)))
		if err != nil {
			return out
		}
		out = append(out, string(b))
	}
}

// waitFor polls cond for up to 10 s.
func (r *rig) waitFor(desc string, cond func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for %s\n--- log\n%s--- calls\n%s", desc, r.log(), r.calls())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *rig) waitLog(sub string) {
	r.t.Helper()
	r.waitFor("log "+sub, func() bool { return strings.Contains(r.log(), sub) })
}

func (r *rig) waitLogN(sub string, n int) {
	r.t.Helper()
	r.waitFor(fmt.Sprintf("%d x log %s", n, sub), func() bool { return strings.Count(r.log(), sub) >= n })
}

func (r *rig) waitFile(name string) {
	r.t.Helper()
	r.waitFor(name, func() bool { _, err := os.Stat(filepath.Join(r.dir, name)); return err == nil })
}

// window outlasts one arm and fire cycle: after it, a timer that was going to send has sent.
func (r *rig) window() { time.Sleep(r.flush + r.delay + 2*r.st + 700*time.Millisecond) }

func (r *rig) mustHave(sub string) {
	r.t.Helper()
	if !strings.Contains(r.log(), sub) {
		r.t.Errorf("log lacks %q\n--- log\n%s--- calls\n%s", sub, r.log(), r.calls())
	}
}

func (r *rig) mustNotHave(sub string) {
	r.t.Helper()
	if strings.Contains(r.log(), sub) {
		r.t.Errorf("log has %q\n--- log\n%s--- calls\n%s", sub, r.log(), r.calls())
	}
}

func (r *rig) mustSend(n int) {
	r.t.Helper()
	if got := r.sends(); got != n {
		r.t.Errorf("%d sends, want %d\n--- log\n%s--- calls\n%s", got, n, r.log(), r.calls())
	}
}

func (r *rig) mustEnter(n int) {
	r.t.Helper()
	if got := r.enters(); got != n {
		r.t.Errorf("%d Enters, want %d\n--- log\n%s--- calls\n%s", got, n, r.log(), r.calls())
	}
}

// alive is whether pid still runs.
func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func (r *rig) pidFile(name string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(r.readFile(filepath.Join(r.dir, name))))
	return n
}
