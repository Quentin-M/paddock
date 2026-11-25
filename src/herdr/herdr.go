// Package herdr remembers which Claude session runs in each herdr-core terminal, so a terminal
// the core recovers as a bare shell after a reboot resumes its session. The core never re-runs a
// lost terminal's program and keeps no session id (herdrdev/herdr-app#974, herdr-core#15).
//
//	SessionStart ─▶ Start   record {session, cwd, transcript} under the terminal id
//	SessionEnd   ─▶ End     drop it on a deliberate exit; a signal (reboot) keeps it
//	root zsh     ─▶ Resume  the recovered shell gets the session to `claude --resume`
package herdr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/Quentin-M/paddock/fsx"
)

// Record is what a recovered terminal needs to resume its session.
type Record struct {
	Session    string `json:"session"`
	Cwd        string `json:"cwd"`
	Transcript string `json:"transcript"`
}

// Terminal is the part of `hc get --json` the resume checks read.
type Terminal struct {
	Address    string `json:"address"`
	Pid        int    `json:"pid"`
	State      string `json:"state"`
	Parent     string `json:"parent"` // the agent terminal that started it; "" for a pane
	Foreground struct {
		Pid int `json:"pid"`
	} `json:"foreground"`
}

// Core is the herdr-core terminal API.
type Core interface {
	Get(addr string) (Terminal, error)
	List() ([]Terminal, error)
}

var (
	terminalID = regexp.MustCompile(`^t[0-9a-z]{1,16}$`)
	sessionID  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

const maxHookInput = 1 << 20

type hookInput struct {
	SessionID  string `json:"session_id"`
	Transcript string `json:"transcript_path"`
	Cwd        string `json:"cwd"`
	Event      string `json:"hook_event_name"`
	Reason     string `json:"reason"`
	AgentID    string `json:"agent_id"`
}

func readHook(in io.Reader) (hookInput, error) {
	b, err := io.ReadAll(io.LimitReader(in, maxHookInput+1))
	if err != nil {
		return hookInput{}, fmt.Errorf("herdr: read hook input: %w", err)
	}
	if len(b) > maxHookInput {
		return hookInput{}, fmt.Errorf("herdr: hook input over %d bytes", maxHookInput)
	}
	var h hookInput
	if err := json.Unmarshal(b, &h); err != nil {
		return hookInput{}, fmt.Errorf("herdr: hook input: %w", err)
	}
	return h, nil
}

// terminal is the herdr-core terminal this process runs in; "" outside herdr-core.
func terminal(env map[string]string) (string, error) {
	addr := env["HC_TERMINAL_ID"]
	if addr == "" || terminalID.MatchString(addr) {
		return addr, nil
	}
	return "", fmt.Errorf("herdr: HC_TERMINAL_ID %q is not a terminal id", addr)
}

func (r Record) validate() error {
	if !sessionID.MatchString(r.Session) {
		return fmt.Errorf("herdr: session %q is not a claude session id", r.Session)
	}
	for _, p := range []string{r.Cwd, r.Transcript} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Errorf("herdr: %q is not a clean absolute path", p)
		}
	}
	return nil
}

// Start records the session a SessionStart hook reports, when the claude firing it is the
// terminal's foreground program. That skips subagents and a headless `claude -p` run inside the
// pane, which would otherwise take over the pane's record.
func Start(env map[string]string, in io.Reader, core Core, store Store) error {
	addr, err := terminal(env)
	if err != nil || addr == "" {
		return err
	}
	h, err := readHook(in)
	if err != nil {
		return err
	}
	if h.Event != "SessionStart" || h.AgentID != "" {
		return nil
	}
	r := Record{Session: h.SessionID, Cwd: h.Cwd, Transcript: h.Transcript}
	if err := r.validate(); err != nil {
		return err
	}
	pid, err := strconv.Atoi(env["CLAUDE_PID"])
	if err != nil {
		return nil // a claude that does not say which process it is cannot prove it owns the pane
	}
	t, err := core.Get(addr)
	if err != nil {
		return err
	}
	if t.Foreground.Pid != pid {
		return nil
	}
	return store.Put(addr, r)
}

// Track records a session the launcher starts itself, when the launcher (pid) is the terminal's
// foreground program. A sandboxed claude needs it: its hooks cannot reach herdr-core, whose socket
// would let it drive every other terminal. done drops the record after a deliberate exit; a
// signal (reboot) ends the launcher before it runs, so the record stays.
func Track(env map[string]string, core Core, store Store, r Record, pid int) (done func(), err error) {
	done = func() {}
	addr, err := terminal(env)
	if err != nil || addr == "" {
		return done, err
	}
	if err := r.validate(); err != nil {
		return done, err
	}
	t, err := core.Get(addr)
	if err != nil || t.Foreground.Pid != pid {
		return done, err
	}
	if err := store.Put(addr, r); err != nil {
		return done, err
	}
	return func() {
		if have, ok, _ := store.Get(addr); ok && have.Session == r.Session {
			store.Remove(addr)
		}
	}, nil
}

// End drops the record when the user ended the session. Reason "other" is a signal: the reboot,
// logout or crash the record exists for.
func End(env map[string]string, in io.Reader, store Store) error {
	addr, err := terminal(env)
	if err != nil || addr == "" {
		return err
	}
	h, err := readHook(in)
	if err != nil {
		return err
	}
	if h.Event != "SessionEnd" || h.AgentID != "" || h.Reason == "other" {
		return nil
	}
	r, ok, err := store.Get(addr)
	if err != nil || !ok || r.Session != h.SessionID {
		return err
	}
	return store.Remove(addr)
}

// Resume is the session to resume in this terminal, when ppid is the terminal's root shell: the
// core starts a new root shell in an existing terminal only after it lost the program.
func Resume(env map[string]string, core Core, store Store, ppid int) (Record, bool, error) {
	addr, err := terminal(env)
	if err != nil || addr == "" {
		return Record{}, false, err
	}
	r, ok, err := store.Get(addr)
	if err != nil || !ok {
		return Record{}, false, err
	}
	t, err := core.Get(addr)
	if err != nil {
		return Record{}, false, err
	}
	if t.Pid != ppid || t.Parent != "" {
		return Record{}, false, nil
	}
	if err := store.Prune(core); err != nil {
		return Record{}, false, err
	}
	if !isDir(r.Cwd) || !isFile(r.Transcript) { // no transcript: the session never got a message
		return Record{}, false, store.Remove(addr)
	}
	return r, true, nil
}

func isDir(p string) bool  { fi, err := os.Stat(p); return err == nil && fi.IsDir() }
func isFile(p string) bool { fi, err := os.Stat(p); return err == nil && fi.Mode().IsRegular() }

// Store keeps one record per terminal id under Dir.
type Store struct{ Dir string }

func (s Store) path(addr string) string { return filepath.Join(s.Dir, addr+".json") }

func (s Store) Put(addr string, r Record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	return fsx.Write(s.path(addr), append(b, '\n'))
}

// Get reads a record and rejects one that fails validation: any process can write the file.
func (s Store) Get(addr string) (Record, bool, error) {
	b, err := os.ReadFile(s.path(addr))
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, err
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return Record{}, false, fmt.Errorf("herdr: %s: %w", s.path(addr), err)
	}
	if err := r.validate(); err != nil {
		return Record{}, false, fmt.Errorf("herdr: %s: %w", s.path(addr), err)
	}
	return r, true, nil
}

func (s Store) Remove(addr string) error {
	if err := os.Remove(s.path(addr)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Prune drops records of terminals the core no longer has: panes closed while claude ran.
func (s Store) Prune(core Core) error {
	terms, err := core.List()
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, t := range terms {
		have[t.Address] = true
	}
	files, err := filepath.Glob(filepath.Join(s.Dir, "*.json"))
	if err != nil {
		return err
	}
	for _, f := range files {
		if addr := strings.TrimSuffix(filepath.Base(f), ".json"); !have[addr] {
			if err := s.Remove(addr); err != nil {
				return err
			}
		}
	}
	return nil
}

// CLI is Core over the herdr-core binary.
type CLI struct {
	Bin string
	Env []string
}

func (c CLI) run(args ...string) ([]byte, error) {
	cmd := exec.Command(c.Bin, args...)
	cmd.Env = c.Env
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("herdr: %s %s: %w", filepath.Base(c.Bin), strings.Join(args, " "), err)
	}
	return out, nil
}

func (c CLI) Get(addr string) (Terminal, error) {
	out, err := c.run("get", addr, "--json")
	if err != nil {
		return Terminal{}, err
	}
	var t Terminal
	if err := json.Unmarshal(out, &t); err != nil {
		return Terminal{}, fmt.Errorf("herdr: get %s: %w", addr, err)
	}
	return t, nil
}

func (c CLI) List() ([]Terminal, error) {
	out, err := c.run("ls", "--all", "--json")
	if err != nil {
		return nil, err
	}
	var l struct {
		Terminals []Terminal `json:"terminals"`
	}
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("herdr: ls: %w", err)
	}
	return l.Terminals, nil
}
