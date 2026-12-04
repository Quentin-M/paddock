package memory

// The MCP server gives every harness the same three tools over stdio: search, read and sql on the
// index. Each tool says it is read-only and asks Claude to load it up front, never behind tool
// search, so recalling a past session is as plain as reading a file.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

const (
	mcpProtocol = "2025-06-18"
	toolTimeout = 15 * time.Second
	SyncTTL     = 5 * time.Minute
	mcpLineMax  = 4 << 20
)

// Server answers MCP requests from one harness session.
type Server struct {
	Index   *Index
	Project string // memory key of the session's project
	Sync    func() // starts a background sync of the index; nil leaves it alone

	syncing sync.Once
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

var toolMeta = map[string]any{"anthropic/alwaysLoad": true}

var readOnly = map[string]any{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false}

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func prop(typ, desc string) map[string]any { return map[string]any{"type": typ, "description": desc} }

// Tools is the tool list, shared with the omp extension's docs.
var Tools = []map[string]any{
	{
		"name": "search",
		"description": "Search every past session of every harness (claude, codex, omp) and the project's memory files. " +
			"Use it before answering anything about past work: what was decided, tried, said, measured or preferred, and when. " +
			"Words are ANDed; \"exact phrase\", a OR b, -word, prefix*, and column filters prose:word (what people and agents said), " +
			"io:word (tool calls and output), thinking:word. Returns <session>#<seq> refs: open one with read before relying on it.",
		"inputSchema": schema(map[string]any{
			"query":   prop("string", "FTS5 words or phrases"),
			"scope":   map[string]any{"type": "string", "enum": []string{"project", "all"}, "description": "project (default): this project's sessions and memory; all: every project"},
			"session": prop("string", "search inside one session: id or id prefix"),
			"role":    map[string]any{"type": "string", "enum": []string{"user", "assistant", "peer", "tool_use", "tool_result", "thinking"}},
			"since":   prop("string", "YYYY-MM-DD, inclusive"),
			"until":   prop("string", "YYYY-MM-DD, exclusive"),
			"limit":   prop("integer", "hits, default 15, at most 50"),
		}, "query"),
		"annotations": readOnly, "_meta": toolMeta,
	},
	{
		"name":        "read",
		"description": "Read a past session's turns verbatim around a turn: the session id (or prefix) and #seq from a search hit.",
		"inputSchema": schema(map[string]any{
			"session": prop("string", "session id or id prefix"),
			"seq":     prop("integer", "the turn to centre on; 0 reads from the start"),
			"before":  prop("integer", "turns before seq, default 5"),
			"after":   prop("integer", "turns after seq, default 15"),
			"roles":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "keep only these roles"},
			"full":    prop("boolean", "do not cut turns past 3000 characters"),
		}, "session"),
		"annotations": readOnly, "_meta": toolMeta,
	},
	{
		"name": "sql",
		"description": "One read-only SQLite SELECT over the index, for counts, timelines and lists search cannot give. Tables: " +
			"session(id, harness, sid, rel, project, cwd, title, first, entry, hidden, probe, human, turns, started, ended), " +
			"turn(id, session → session.id, seq, role, tool, at, prose, io, thinking), " +
			"note(id, project, path, name, description, type, body, origin, mtime). Times are UTC text YYYY-MM-DDTHH:MM:SS.sssZ. " +
			"Full-text: turn_fts MATCH 'words' (columns prose, io, thinking; rowid = turn.id); a LIKE '%x%' over turn scans " +
			"millions of rows. Person-made sessions have hidden IS NULL and human > 0. At most 200 rows.",
		"inputSchema": schema(map[string]any{"query": prop("string", "a single SELECT or WITH statement")}, "query"),
		"annotations": readOnly, "_meta": toolMeta,
	},
}

// Serve answers requests on r until it closes.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), mcpLineMax)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for sc.Scan() {
		line := sc.Bytes()
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			if err := enc.Encode(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}}); err != nil {
				return err
			}
			continue
		}
		if len(req.ID) == 0 {
			continue // a notification
		}
		res, rerr := s.handle(ctx, req)
		if err := enc.Encode(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: res, Error: rerr}); err != nil {
			return err
		}
	}
	return sc.Err()
}

func (s *Server) handle(ctx context.Context, req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		v := p.ProtocolVersion
		if v == "" {
			v = mcpProtocol
		}
		return map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "paddock-memory", "version": "1"},
			"instructions": "Every past session of every harness is indexed here, with the project's memory files. " +
				"Search before answering about past work; read the turns around a hit before you rely on it.",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": Tools}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{-32602, "bad params"}
		}
		s.freshen(ctx)
		c, cancel := context.WithTimeout(ctx, toolTimeout)
		defer cancel()
		text, err := s.Call(c, p.Name, p.Arguments)
		if err != nil {
			return map[string]any{"content": []map[string]any{{"type": "text", "text": err.Error()}}, "isError": true}, nil
		}
		return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}, nil
	}
	return nil, &rpcError{-32601, "method not found: " + req.Method}
}

// freshen starts one background sync per server when the index is stale.
func (s *Server) freshen(ctx context.Context) {
	if s.Sync != nil && s.Index.Stale(ctx, SyncTTL) {
		s.syncing.Do(s.Sync)
	}
}

type toolArgs struct {
	Query   string   `json:"query"`
	Scope   string   `json:"scope"`
	Session string   `json:"session"`
	Role    string   `json:"role"`
	Since   string   `json:"since"`
	Until   string   `json:"until"`
	Limit   int      `json:"limit"`
	Seq     int      `json:"seq"`
	Before  *int     `json:"before"`
	After   *int     `json:"after"`
	Roles   []string `json:"roles"`
	Full    bool     `json:"full"`
}

// Call runs one tool and renders its answer as text.
func (s *Server) Call(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	var a toolArgs
	if len(raw) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&a); err != nil {
			return "", fmt.Errorf("%s: arguments: %w", name, err)
		}
	}
	switch name {
	case "search":
		return s.search(ctx, a)
	case "read":
		before, after := 5, 15
		if a.Before != nil {
			before = *a.Before
		}
		if a.After != nil {
			after = *a.After
		}
		return s.Index.Read(ctx, a.Session, a.Seq, min(before, 200), min(after, 200), a.Roles, a.Full)
	case "sql":
		return s.Index.SQL(ctx, a.Query, 200, 400)
	}
	return "", fmt.Errorf("no tool %q", name)
}

func (s *Server) search(ctx context.Context, a toolArgs) (string, error) {
	q := Query{Text: a.Query, Session: a.Session, Role: a.Role, Limit: a.Limit, Notes: true}
	if q.Limit <= 0 {
		q.Limit = 15
	}
	q.Limit = min(q.Limit, 50)
	if a.Scope != "all" && a.Session == "" {
		q.Project = s.Project
	}
	for _, d := range []struct {
		in  string
		out *time.Time
	}{{a.Since, &q.Since}, {a.Until, &q.Until}} {
		if d.in == "" {
			continue
		}
		t, err := time.ParseInLocation("2006-01-02", d.in, time.Local)
		if err != nil {
			return "", fmt.Errorf("search: date %q: want YYYY-MM-DD", d.in)
		}
		*d.out = t
	}
	if strings.TrimSpace(a.Query) == "" {
		return "", fmt.Errorf("search: empty query")
	}
	hits, err := s.Index.Search(ctx, q)
	if err != nil {
		return "", err
	}
	if len(hits) == 0 && q.Project != "" {
		q.Project = ""
		if hits, err = s.Index.Search(ctx, q); err != nil {
			return "", err
		}
		if len(hits) > 0 {
			return "Nothing in this project; in other projects:\n" + lines(hits), nil
		}
	}
	if len(hits) == 0 {
		return "no hits", nil
	}
	return lines(hits), nil
}

func lines(hits []Hit) string {
	var b strings.Builder
	for _, h := range hits {
		b.WriteString(h.Line())
	}
	return b.String()
}
