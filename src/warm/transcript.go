package warm

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"time"
)

const (
	tailBytes = 4 << 20 // a tool result can be megabytes on one line
	tailLines = 400
)

// record is the part of a transcript line the warmer reads.
type record struct {
	Type        string          `json:"type"`
	Timestamp   string          `json:"timestamp"`
	IsSidechain bool            `json:"isSidechain"`
	Message     json.RawMessage `json:"message"`
}

type usage struct {
	Input         int `json:"input_tokens"`
	CacheRead     int `json:"cache_read_input_tokens"`
	CacheCreation int `json:"cache_creation_input_tokens"`
	Split         struct {
		Hour    int `json:"ephemeral_1h_input_tokens"`
		FiveMin int `json:"ephemeral_5m_input_tokens"`
	} `json:"cache_creation"`
}

// usage is the request's token accounting; ok is false for a record without one.
func (r record) usage() (u usage, ok bool) {
	if r.Type != "assistant" || r.IsSidechain || len(r.Message) == 0 {
		return u, false
	}
	var m struct {
		Usage *usage `json:"usage"`
	}
	if json.Unmarshal(r.Message, &m) != nil || m.Usage == nil {
		return u, false
	}
	return *m.Usage, true
}

// tail is the transcript's last records, oldest first. Claude Code also appends records while
// idle (the away_summary recap, titles, mode), so callers pick the ones that mean something.
func tail(path string) []record {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	cut := fi.Size() > tailBytes
	if cut {
		if _, err := f.Seek(fi.Size()-tailBytes, io.SeekStart); err != nil {
			return nil
		}
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil
	}
	if cut { // the first line is a fragment
		if i := bytes.IndexByte(raw, '\n'); i >= 0 {
			raw = raw[i+1:]
		}
	}
	lines := bytes.Split(raw, []byte{'\n'})
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	out := make([]record, 0, len(lines))
	for _, l := range lines {
		var r record
		if len(bytes.TrimSpace(l)) > 0 && json.Unmarshal(l, &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

// lastActivity is the time of the newest user or assistant record.
func lastActivity(path string) time.Time {
	recs := tail(path)
	for i := len(recs) - 1; i >= 0; i-- {
		r := recs[i]
		if r.Type != "user" && r.Type != "assistant" {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, r.Timestamp); err == nil {
			return t
		}
	}
	return time.Time{}
}

// cacheTTL is the cache lifetime in seconds named by the newest cache write: 3600, 300, or 0 when
// the backend reports no cache.
func cacheTTL(recs []record) int {
	for i := len(recs) - 1; i >= 0; i-- {
		u, ok := recs[i].usage()
		switch {
		case !ok:
		case u.Split.Hour > 0:
			return 3600
		case u.Split.FiveMin > 0:
			return 300
		}
	}
	return 0
}

// contextTokens is the prompt size of the newest main-thread request.
func contextTokens(recs []record) int {
	for i := len(recs) - 1; i >= 0; i-- {
		if u, ok := recs[i].usage(); ok {
			if n := u.Input + u.CacheRead + u.CacheCreation; n > 0 {
				return n
			}
		}
	}
	return 0
}
