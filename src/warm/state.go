package warm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// logMax is where warmer.log rotates to warmer.log.1.
const logMax = 1_000_000

// session is one Claude Code session's warmer state: a directory of small files, and beside it a
// lock file SessionEnd never removes, so a worker that wakes after the session ended takes a lock
// and finds no directory instead of recreating one.
//
//	<state>/warm/warmer.log
//	<state>/warm/<sid>.lock
//	<state>/warm/<sid>/gen            generation: a re-arm, a real prompt or SessionEnd moves it
//	<state>/warm/<sid>/timer.<pid>    the live timer that owns the session; deleted to cancel it
//	<state>/warm/<sid>/pings          pings committed so far
//	<state>/warm/<sid>/pending        text of the ping in flight, so its prompt hook knows it
//	<state>/warm/<sid>/pending_pings  the count that ping commits
//	<state>/warm/<sid>/sent_at        when it went out
//	<state>/warm/<sid>/quiet          sent_at of a ping whose turn is still to end
type session struct {
	root, sid, dir string
}

func newSession(state, sid string) session {
	root := filepath.Join(state, "warm")
	return session{root: root, sid: sid, dir: filepath.Join(root, sid)}
}

func (s session) file(name string) string { return filepath.Join(s.dir, name) }

// locked runs fn under the session's exclusive lock. Never hold it across a sleep or terminal I/O.
func (s session) locked(fn func()) error {
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(s.dir+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close() // closing releases the flock
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return err
	}
	fn()
	return nil
}

func (s session) exists() bool {
	fi, err := os.Stat(s.dir)
	return err == nil && fi.IsDir()
}

func (s session) mkdir() error { return os.MkdirAll(s.dir, 0o700) }

func (s session) has(name string) bool {
	_, err := os.Stat(s.file(name))
	return err == nil
}

func (s session) read(name string) string {
	b, err := os.ReadFile(s.file(name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (s session) readInt(name string) int {
	n, _ := strconv.Atoi(s.read(name))
	return n
}

// write never creates the session directory: a deleted session stays deleted.
func (s session) write(name, v string) {
	if s.exists() {
		_ = os.WriteFile(s.file(name), []byte(v), 0o600)
	}
}

func (s session) rm(names ...string) {
	for _, n := range names {
		_ = os.Remove(s.file(n))
	}
}

func (s session) gen() int64 {
	n, _ := strconv.ParseInt(s.read("gen"), 10, 64)
	return n
}

// bump moves the generation forward, past every one an earlier incarnation of this session id held
// (call under the lock).
func (s session) bump() {
	s.write("gen", strconv.FormatInt(max(s.gen()+1, time.Now().UnixNano()), 10))
}

func (s session) timerFile(pid int) string { return "timer." + strconv.Itoa(pid) }

// killTimers cancels every timer and bumps the generation, so a worker that wakes in the middle of
// a send sees it was superseded. A marker goes before its signal: a timer that wakes finds itself
// no longer current. Call under the lock.
func (s session) killTimers() {
	s.bump()
	ents, _ := os.ReadDir(s.dir)
	for _, e := range ents {
		suffix, ok := strings.CutPrefix(e.Name(), "timer.")
		if !ok {
			continue
		}
		_ = os.Remove(s.file(e.Name()))
		if pid, err := strconv.Atoi(suffix); err == nil && pid > 1 && pid != os.Getpid() {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
	}
}

// logLine appends to warmer.log, rotating it past logMax.
func logLine(state, sid, msg string) {
	root := filepath.Join(state, "warm")
	if os.MkdirAll(root, 0o700) != nil {
		return
	}
	path := filepath.Join(root, "warmer.log")
	if fi, err := os.Stat(path); err == nil && fi.Size() > logMax {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	if sid == "" {
		sid = "?"
	}
	fmt.Fprintf(f, "%s %s %s\n", time.Now().Format("2006-01-02T15:04:05"), sid, msg)
}
