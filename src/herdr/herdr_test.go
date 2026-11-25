package herdr

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	sid   = "22f798d3-79ed-49db-9422-21117d49de65"
	other = "71e38d6f-0512-4ff2-aac7-b7a823f855a2"
)

type fakeCore struct {
	terms map[string]Terminal
	err   error
}

func (f fakeCore) Get(addr string) (Terminal, error) {
	if f.err != nil {
		return Terminal{}, f.err
	}
	t, ok := f.terms[addr]
	if !ok {
		return Terminal{}, errors.New("no such terminal")
	}
	return t, nil
}

func (f fakeCore) List() ([]Terminal, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []Terminal
	for _, t := range f.terms {
		out = append(out, t)
	}
	return out, nil
}

// pane is terminal t7 with root shell 100 and claude 200 in the foreground.
func pane() fakeCore {
	t := Terminal{Address: "t7", Pid: 100, State: "live"}
	t.Foreground.Pid = 200
	return fakeCore{terms: map[string]Terminal{"t7": t}}
}

type world struct {
	t     *testing.T
	store Store
	dir   string // a session's cwd
	tx    string // its transcript
}

func newWorld(t *testing.T) *world {
	tmp := t.TempDir()
	w := &world{t: t, store: Store{Dir: filepath.Join(tmp, "herdr")}, dir: filepath.Join(tmp, "repo"),
		tx: filepath.Join(tmp, "projects", sid+".jsonl")}
	for _, d := range []string{w.dir, filepath.Dir(w.tx)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(w.tx, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) start(env map[string]string, core Core, body string) error {
	return Start(env, strings.NewReader(body), core, w.store)
}

func (w *world) startJSON(id, extra string) string {
	return `{"session_id":"` + id + `","transcript_path":"` + w.tx + `","cwd":"` + w.dir +
		`","hook_event_name":"SessionStart","source":"startup"` + extra + `}`
}

func endJSON(id, reason string) string {
	return `{"session_id":"` + id + `","hook_event_name":"SessionEnd","reason":"` + reason + `"}`
}

func (w *world) record() (Record, bool) {
	w.t.Helper()
	r, ok, err := w.store.Get("t7")
	if err != nil {
		w.t.Fatal(err)
	}
	return r, ok
}

var claudeEnv = map[string]string{"HC_TERMINAL_ID": "t7", "CLAUDE_PID": "200"}

func TestStartRecordsTheForegroundClaude(t *testing.T) {
	w := newWorld(t)
	if err := w.start(claudeEnv, pane(), w.startJSON(sid, "")); err != nil {
		t.Fatal(err)
	}
	r, ok := w.record()
	if !ok || r.Session != sid || r.Cwd != w.dir || r.Transcript != w.tx {
		t.Fatalf("record = %+v, %v", r, ok)
	}
	// /clear and /resume start a new session in the same pane: the record follows it.
	if err := w.start(claudeEnv, pane(), w.startJSON(other, "")); err != nil {
		t.Fatal(err)
	}
	if r, _ := w.record(); r.Session != other {
		t.Errorf("session = %s, want the newest %s", r.Session, other)
	}
}

func TestStartSkips(t *testing.T) {
	cases := map[string]struct {
		env  map[string]string
		body func(w *world) string
	}{
		"outside herdr":      {map[string]string{"CLAUDE_PID": "200"}, func(w *world) string { return w.startJSON(sid, "") }},
		"subagent":           {claudeEnv, func(w *world) string { return w.startJSON(sid, `,"agent_id":"a1"`) }},
		"headless claude -p": {map[string]string{"HC_TERMINAL_ID": "t7", "CLAUDE_PID": "300"}, func(w *world) string { return w.startJSON(sid, "") }},
		"claude pid unknown": {map[string]string{"HC_TERMINAL_ID": "t7"}, func(w *world) string { return w.startJSON(sid, "") }},
		"not a session hook": {claudeEnv, func(w *world) string { return strings.Replace(w.startJSON(sid, ""), "SessionStart", "Stop", 1) }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			if err := w.start(c.env, pane(), c.body(w)); err != nil {
				t.Fatal(err)
			}
			if r, ok := w.record(); ok {
				t.Errorf("recorded %+v", r)
			}
		})
	}
}

func TestStartRejectsHostileInput(t *testing.T) {
	cases := map[string]struct {
		env  map[string]string
		body func(w *world) string
	}{
		"terminal id with a path": {map[string]string{"HC_TERMINAL_ID": "../t7", "CLAUDE_PID": "200"}, func(w *world) string { return w.startJSON(sid, "") }},
		"session id not a uuid":   {claudeEnv, func(w *world) string { return w.startJSON("$(reboot)", "") }},
		"relative cwd":            {claudeEnv, func(w *world) string { return strings.Replace(w.startJSON(sid, ""), `"cwd":"`+w.dir, `"cwd":"repo`, 1) }},
		"not json":                {claudeEnv, func(w *world) string { return "{" }},
		"oversized":               {claudeEnv, func(w *world) string { return `{"x":"` + strings.Repeat("a", maxHookInput) + `"}` }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			if err := w.start(c.env, pane(), c.body(w)); err == nil {
				t.Error("want an error")
			}
			if _, ok := w.record(); ok {
				t.Error("recorded hostile input")
			}
		})
	}
}

func TestStartFailsWhenCoreFails(t *testing.T) {
	w := newWorld(t)
	err := w.start(claudeEnv, fakeCore{err: errors.New("socket gone")}, w.startJSON(sid, ""))
	if err == nil || !strings.Contains(err.Error(), "socket gone") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnd(t *testing.T) {
	cases := map[string]struct {
		body string
		kept bool
	}{
		"/exit, ctrl+c, ctrl+d": {endJSON(sid, "prompt_input_exit"), false},
		"logout":                {endJSON(sid, "logout"), false},
		"signal: reboot, crash": {endJSON(sid, "other"), true},
		"an older session ends": {endJSON(other, "prompt_input_exit"), true},
		"subagent":              {strings.Replace(endJSON(sid, "prompt_input_exit"), "{", `{"agent_id":"a1",`, 1), true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			if err := w.start(claudeEnv, pane(), w.startJSON(sid, "")); err != nil {
				t.Fatal(err)
			}
			if err := End(claudeEnv, strings.NewReader(c.body), w.store); err != nil {
				t.Fatal(err)
			}
			if _, ok := w.record(); ok != c.kept {
				t.Errorf("kept = %v, want %v", ok, c.kept)
			}
		})
	}
}

func TestResume(t *testing.T) {
	w := newWorld(t)
	if err := w.start(claudeEnv, pane(), w.startJSON(sid, "")); err != nil {
		t.Fatal(err)
	}
	gone := Record{Session: other, Cwd: w.dir, Transcript: w.tx}
	if err := w.store.Put("t9", gone); err != nil { // a pane closed while claude ran in it
		t.Fatal(err)
	}
	r, ok, err := Resume(map[string]string{"HC_TERMINAL_ID": "t7"}, pane(), w.store, 100)
	if err != nil || !ok || r.Session != sid || r.Cwd != w.dir {
		t.Fatalf("Resume = %+v, %v, %v", r, ok, err)
	}
	if _, ok, _ := w.store.Get("t9"); ok {
		t.Error("record of a terminal the core no longer has survived")
	}
}

func TestResumeSkips(t *testing.T) {
	env := map[string]string{"HC_TERMINAL_ID": "t7"}
	cases := map[string]struct {
		ppid  int
		core  func() fakeCore
		setup func(w *world)
	}{
		"nested shell, not the root": {ppid: 555},
		"agent-started terminal": {ppid: 100, core: func() fakeCore {
			c := pane()
			t := c.terms["t7"]
			t.Parent = "t3"
			c.terms["t7"] = t
			return c
		}},
		"session never got a message": {ppid: 100, setup: func(w *world) { os.Remove(w.tx) }},
		"cwd deleted":                 {ppid: 100, setup: func(w *world) { os.RemoveAll(w.dir) }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			if err := w.start(claudeEnv, pane(), w.startJSON(sid, "")); err != nil {
				t.Fatal(err)
			}
			if c.setup != nil {
				c.setup(w)
			}
			core := pane()
			if c.core != nil {
				core = c.core()
			}
			if r, ok, err := Resume(env, core, w.store, c.ppid); err != nil || ok {
				t.Errorf("Resume = %+v, %v, %v; want a skip", r, ok, err)
			}
		})
	}
}

func TestResumeWithoutRecordAsksNothing(t *testing.T) {
	w := newWorld(t)
	core := fakeCore{err: errors.New("core must not be asked")}
	if _, ok, err := Resume(map[string]string{"HC_TERMINAL_ID": "t7"}, core, w.store, 100); err != nil || ok {
		t.Fatalf("ok = %v, err = %v", ok, err)
	}
}

func TestStoreRejectsTamperedRecord(t *testing.T) {
	w := newWorld(t)
	if err := os.MkdirAll(w.store.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bad := `{"session":"x; rm -rf ~","cwd":"/","transcript":"/etc/passwd"}`
	if err := os.WriteFile(filepath.Join(w.store.Dir, "t7.json"), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Resume(map[string]string{"HC_TERMINAL_ID": "t7"}, pane(), w.store, 100); err == nil {
		t.Error("want an error for a tampered record")
	}
}

// A sandboxed claude cannot reach herdr-core: the launcher outside records it, as the pane's
// foreground program, and drops the record after a deliberate exit.
func TestTrackRecordsTheLauncherAndDropsOnExit(t *testing.T) {
	w := newWorld(t)
	env := map[string]string{"HC_TERMINAL_ID": "t7"}
	r := Record{Session: sid, Cwd: w.dir, Transcript: w.tx}
	done, err := Track(env, pane(), w.store, r, 200)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := w.record(); !ok || got != r {
		t.Fatalf("record = %+v, %v", got, ok)
	}
	done()
	if _, ok := w.record(); ok {
		t.Error("record kept after a deliberate exit")
	}
}

func TestTrackSkips(t *testing.T) {
	r := func(w *world) Record { return Record{Session: sid, Cwd: w.dir, Transcript: w.tx} }
	for name, c := range map[string]struct {
		env  map[string]string
		pid  int
		bad  bool
		fail bool
	}{
		"outside herdr":      {env: map[string]string{}, pid: 200},
		"not the foreground": {env: map[string]string{"HC_TERMINAL_ID": "t7"}, pid: 999},
		"bad session id":     {env: map[string]string{"HC_TERMINAL_ID": "t7"}, pid: 200, bad: true, fail: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			rec := r(w)
			if c.bad {
				rec.Session = "not-a-uuid"
			}
			done, err := Track(c.env, pane(), w.store, rec, c.pid)
			if (err != nil) != c.fail {
				t.Fatalf("err = %v", err)
			}
			done()
			if _, ok := w.record(); ok {
				t.Error("recorded")
			}
		})
	}
	// a newer session in the pane is not dropped by an older launcher's exit
	w := newWorld(t)
	env := map[string]string{"HC_TERMINAL_ID": "t7"}
	done, _ := Track(env, pane(), w.store, r(w), 200)
	newer := r(w)
	newer.Session = other
	if err := w.store.Put("t7", newer); err != nil {
		t.Fatal(err)
	}
	done()
	if got, ok := w.record(); !ok || got.Session != other {
		t.Errorf("record = %+v, %v; want the newer session kept", got, ok)
	}
}
