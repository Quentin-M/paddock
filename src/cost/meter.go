package cost

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Quentin-M/paddock/memory"
	"github.com/Quentin-M/paddock/swarm"
)

const discoverInterval = 5 * time.Second

// Meter tails live Claude Code and omp session transcripts incrementally to report per-session
// token and USD usage. Safe for concurrent use.
type Meter struct {
	mu       sync.Mutex
	sessions map[string]*meterSession
}

type meterSession struct {
	harness  string
	id       string
	lastScan time.Time
	hasMain  bool
	files    map[string]int64 // path -> byte offset read so far
	reqs     map[string]meterReq
	seq      int64
	dirty    bool
	cached   swarm.Usage
}

type meterReq struct {
	input      int64
	output     int64
	cacheRead  int64
	cacheWrite int64
	usd        float64
	ts         int64
	seq        int64
	model      string
}

// NewMeter returns a live transcript usage meter.
func NewMeter() *Meter {
	return &Meter{sessions: make(map[string]*meterSession)}
}

// Session returns the cumulative usage for harness/id, tailing any new complete lines from its
// main and subagent transcripts. ok is false when id is empty or no main transcript exists.
func (m *Meter) Session(harness, id string) (swarm.Usage, bool) {
	if id == "" || (harness != "claude" && harness != "omp") {
		return swarm.Usage{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	k := harness + "\x00" + id
	s := m.sessions[k]
	if s == nil {
		s = &meterSession{
			harness: harness,
			id:      id,
			files:   make(map[string]int64),
			reqs:    make(map[string]meterReq),
		}
		m.sessions[k] = s
	}

	t := now()
	if s.lastScan.IsZero() || t.Sub(s.lastScan) >= discoverInterval {
		s.discover()
		s.lastScan = t
	}
	if !s.hasMain {
		return swarm.Usage{}, false
	}

	for path, off := range s.files {
		s.files[path] = s.tailFile(path, off)
	}

	if s.dirty {
		s.recompute()
		s.dirty = false
	}
	return s.cached, true
}

func (s *meterSession) discover() {
	var mainPattern, subPattern string
	switch s.harness {
	case "claude":
		base := filepath.Join(memory.ClaudeDir(), "projects", "*")
		mainPattern = filepath.Join(base, s.id+".jsonl")
		subPattern = filepath.Join(base, s.id)
	case "omp":
		base := filepath.Join(memory.OmpAgentDir(), "sessions", "*")
		mainPattern = filepath.Join(base, "*_"+s.id+".jsonl")
		subPattern = filepath.Join(base, "*_"+s.id)
	}

	mains, _ := filepath.Glob(mainPattern)
	if len(mains) > 0 {
		s.hasMain = true
	}
	for _, p := range mains {
		if _, ok := s.files[p]; !ok {
			s.files[p] = 0
		}
	}

	subDirs, _ := filepath.Glob(subPattern)
	for _, dir := range subDirs {
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
				return nil
			}
			if _, ok := s.files[p]; !ok {
				s.files[p] = 0
			}
			return nil
		})
	}
}

func (s *meterSession) tailFile(path string, off int64) int64 {
	f, err := os.Open(path)
	if err != nil {
		return off
	}
	defer f.Close()

	if st, err := f.Stat(); err == nil {
		if st.Size() < off {
			off = 0
		}
		if st.Size() == off {
			return off
		}
	}
	if off > 0 {
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return off
		}
	}

	br := bufio.NewReaderSize(f, 256<<10)
	for {
		line, err := br.ReadBytes('\n')
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		off += int64(len(line))
		s.ingestLine(line)
	}
	return off
}

func (s *meterSession) ingestLine(line []byte) {
	if !bytes.Contains(line, usageMark) {
		return
	}
	var (
		key, model string
		ts         int64
		t          tokens
		total      float64
		ok         bool
	)
	switch s.harness {
	case "claude":
		key, model, ts, t, _, total, ok = claudeRequest(line)
	case "omp":
		var e ompLine
		if json.Unmarshal(line, &e) != nil {
			return
		}
		key, model, ts, t, _, total, _, ok = ompRequest(e)
	}
	if !ok {
		return
	}
	if prev, exists := s.reqs[key]; exists && t.output <= prev.output {
		return
	}
	s.seq++
	s.reqs[key] = meterReq{
		input:      t.input,
		output:     t.output,
		cacheRead:  t.cacheRead,
		cacheWrite: t.cacheWrite5m + t.cacheWrite1h,
		usd:        total,
		ts:         ts,
		seq:        s.seq,
		model:      model,
	}
	s.dirty = true
}

func (s *meterSession) recompute() {
	var u swarm.Usage
	var latestTS, latestSeq int64
	for _, r := range s.reqs {
		u.Input += r.input
		u.Output += r.output
		u.CacheRead += r.cacheRead
		u.CacheWrite += r.cacheWrite
		u.USD += r.usd
		if r.model != "" && (r.ts > latestTS || (r.ts == latestTS && r.seq > latestSeq)) {
			latestTS, latestSeq = r.ts, r.seq
			u.Model = r.model
		}
	}
	u.Calls = len(s.reqs)
	s.cached = u
}
