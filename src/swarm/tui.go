package swarm

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Alerting messages ring the bell when the TUI runs with bell on.
func alerting(m Message) bool {
	return m.Kind == "question" || m.Kind == "system" || m.Kind == "blocked" || m.Kind == "done" || m.Kind == KindShutdown
}

// screen is the full-screen terminal both views draw on: raw input as byte chunks, resizes, and
// the alternate screen restored on close.
type screen struct {
	out     *os.File
	input   chan []byte
	resize  chan os.Signal
	restore func()
}

func openScreen() (*screen, error) {
	in, out := os.Stdin, os.Stdout
	restore, err := rawMode(int(in.Fd()))
	if err != nil {
		return nil, err
	}
	sc := &screen{out: out, input: make(chan []byte, 8), resize: make(chan os.Signal, 1)}
	signal.Notify(sc.resize, syscall.SIGWINCH)
	fmt.Fprint(out, "\033[?1049h\033[?25l")
	sc.restore = func() {
		signal.Stop(sc.resize)
		fmt.Fprint(out, "\033[?25h\033[?1049l")
		restore()
	}
	go func() {
		for {
			buf := make([]byte, 64)
			n, err := in.Read(buf)
			if err != nil {
				close(sc.input)
				return
			}
			sc.input <- buf[:n]
		}
	}()
	return sc, nil
}

func (sc *screen) draw(frame string) {
	fmt.Fprint(sc.out, "\033[H"+strings.ReplaceAll(frame, "\n", "\033[K\r\n")+"\033[K\033[J")
}

func (sc *screen) size() (int, int) { return termSize(int(sc.out.Fd())) }

// RunTUI watches room full screen; with room empty it opens the room picker first, and q in a
// room returns to it. Ctrl-C or SIGTERM quits. Without a terminal it prints one frame: the room,
// or the live rooms.
func RunTUI(ctx context.Context, s *Store, room string, bell bool, meter Meter) error {
	sc, err := openScreen()
	if err != nil {
		if room == "" {
			rooms, err := s.LiveRooms(ctx)
			if err != nil {
				return err
			}
			fmt.Println(RenderPicker(rooms, Picker{}, 100, len(rooms)+4, s.now(), false))
			return nil
		}
		snap, err := LoadSnapshot(ctx, s, room, 30, meter)
		if err != nil {
			return err
		}
		fmt.Println(Render(snap, View{}, 120, 40, false))
		return nil
	}
	defer sc.restore()
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if room != "" {
		_, err := watch(ctx, sc, s, room, bell, meter)
		return err
	}
	var p Picker
	for {
		picked, err := pick(ctx, sc, s, &p)
		if err != nil || picked == "" {
			return err
		}
		if quit, err := watch(ctx, sc, s, picked, bell, meter); quit || err != nil {
			return err
		}
	}
}

// watch draws room until esc / q (back: false) or Ctrl-C (quit: true).
func watch(ctx context.Context, sc *screen, s *Store, room string, bell bool, meter Meter) (bool, error) {
	var v View
	var lastID int64
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		snap, err := LoadSnapshot(ctx, s, room, 500, meter)
		if err != nil {
			return true, err
		}
		if n := len(snap.Messages); n > 0 {
			newest := snap.Messages[n-1].ID
			if bell && lastID > 0 && slices.ContainsFunc(snap.Messages, func(m Message) bool { return m.ID > lastID && alerting(m) }) {
				fmt.Fprint(sc.out, "\a")
			}
			lastID = newest
		}
		if m, ok := v.unit(snap); ok && v.Log {
			snap.LogPath = workerLog(snap.Spawns, m.Agent)
			snap.Log = logTail(snap.LogPath, 256<<10)
		}
		w, h := sc.size()
		sc.draw(Render(snap, v, w, h, true))
		select {
		case <-ctx.Done():
			return true, nil
		case b, ok := <-sc.input:
			if !ok {
				return true, nil
			}
			act := v.Handle(b, snap)
			switch {
			case act.Quit:
				return true, nil
			case act.Back:
				return false, nil
			case act.Copy != "":
				// OSC 52: the terminal puts the text on the clipboard, over ssh too.
				fmt.Fprint(sc.out, "\033]52;c;"+base64.StdEncoding.EncodeToString([]byte(act.Copy))+"\a")
			case act.Send != nil:
				if m, err := s.Send(ctx, *act.Send); err != nil {
					v.Flash = "send failed: " + err.Error()
				} else {
					v.Flash = fmt.Sprintf("sent #%d to @%s", m.ID, m.To)
				}
			}
		case <-sc.resize:
		case <-tick.C:
		}
	}
}

// workerLog is the log of agent's latest spawn.
func workerLog(spawns []SpawnRequest, agent string) string {
	for _, sp := range spawns { // newest first
		if sp.Agent == agent && sp.LogPath != "" {
			return sp.LogPath
		}
	}
	return ""
}

// logTail is the last lines within the final limit bytes of path.
func logTail(path string, limit int64) []string {
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return []string{err.Error()}
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return []string{err.Error()}
	}
	off := max(st.Size()-limit, 0)
	buf := make([]byte, st.Size()-off)
	n, _ := f.ReadAt(buf, off)
	lines := strings.Split(strings.TrimRight(string(buf[:n]), "\n"), "\n")
	if off > 0 && len(lines) > 1 {
		lines = lines[1:]
	}
	return lines
}

// pick runs the room picker until Enter on a room (its name) or Esc / Ctrl-C ("").
func pick(ctx context.Context, sc *screen, s *Store, p *Picker) (string, error) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		rooms, err := s.LiveRooms(ctx)
		if err != nil {
			return "", err
		}
		w, h := sc.size()
		sc.draw(RenderPicker(rooms, *p, w, h, s.now(), true))
		select {
		case <-ctx.Done():
			return "", nil
		case b, ok := <-sc.input:
			if !ok {
				return "", nil
			}
			if name, done := p.Apply(b, rooms); done {
				return name, nil
			}
		case <-sc.resize:
		case <-tick.C:
		}
	}
}
