package swarm

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	overmindMaxReqBytes  = 64 * 1024
	overmindMaxBodyBytes = 8192
	overmindSSEKeepalive = 15 * time.Second
)

var (
	overmindValidKinds  = []string{"fyi", "question", "handoff", "lock", "verdict"}
	overmindValidStates = []string{"working", "waiting", "blocked", "done"}
	overmindEmailRe     = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}$`)
)

type OvermindServer struct {
	cfg     ServerConfig
	db      *sql.DB
	ttl     time.Duration
	maxlen  int
	domains map[string]struct{}
	now     func() time.Time

	mu     sync.Mutex
	queens map[string]serverQueen
	subs   map[string]map[chan HubMessage]struct{}

	verifyMu    sync.Mutex
	verifyCache map[string]cachedOwner
	verifyHTTP  *http.Client
}

type serverQueen struct {
	peer      HubPeer
	expiresAt time.Time
}

type cachedOwner struct {
	email     string
	expiresAt time.Time
}

const overmindSchemaSQL = `
CREATE TABLE IF NOT EXISTS overmind_messages (
	room      TEXT NOT NULL,
	id        INTEGER NOT NULL,
	sender    TEXT NOT NULL,
	owner     TEXT NOT NULL,
	to_json   TEXT NOT NULL DEFAULT '[]',
	cc_json   TEXT NOT NULL DEFAULT '[]',
	kind      TEXT NOT NULL,
	topic     TEXT NOT NULL DEFAULT '',
	refs_json TEXT NOT NULL DEFAULT '{}',
	body      TEXT NOT NULL,
	ts        TEXT NOT NULL,
	PRIMARY KEY (room, id)
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS overmind_seqs (
	room    TEXT PRIMARY KEY,
	last_id INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
`

func NewOvermindServer(cfg ServerConfig) (*OvermindServer, error) {
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:7420"
	}
	hasDev := cfg.DevOwner != ""
	hasProd := cfg.TrustXFCC || cfg.AuthVerifyURL != "" || len(cfg.BearerTokens) > 0
	if !hasDev && !hasProd {
		return nil, errors.New("overmind server: fail closed — configure bearer_tokens, auth_verify_url, trust_xfcc, or dev_owner")
	}
	if hasDev && hasProd {
		return nil, errors.New("overmind server: dev_owner is mutually exclusive with bearer/xfcc auth")
	}
	if hasDev {
		host, _, err := net.SplitHostPort(cfg.Listen)
		if err != nil {
			return nil, fmt.Errorf("overmind server: invalid listen %q: %w", cfg.Listen, err)
		}
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			return nil, fmt.Errorf("overmind server: dev_owner requires loopback listen address, got %q", cfg.Listen)
		}
		if !overmindEmailRe.MatchString(cfg.DevOwner) {
			return nil, fmt.Errorf("overmind server: invalid dev_owner email %q", cfg.DevOwner)
		}
	}

	ttl := 300 * time.Second
	if cfg.QueenTTL != "" {
		d, err := time.ParseDuration(cfg.QueenTTL)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("overmind server: invalid queen_ttl %q", cfg.QueenTTL)
		}
		ttl = d
	}
	maxlen := cfg.RoomMaxlen
	if maxlen <= 0 {
		maxlen = 500
	}

	dsn := ":memory:"
	if cfg.DB != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.DB), 0o700); err != nil {
			return nil, err
		}
		dsn = "file:" + cfg.DB + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if cfg.DB == "" {
		db.SetMaxOpenConns(1)
	}
	if _, err := db.Exec(overmindSchemaSQL); err != nil {
		db.Close()
		return nil, err
	}

	domains := map[string]struct{}{}
	for _, d := range strings.Split(cfg.AllowedDomains, ",") {
		d = strings.ToLower(strings.TrimSpace(d))
		if d != "" {
			domains[d] = struct{}{}
		}
	}

	return &OvermindServer{
		cfg:         cfg,
		db:          db,
		ttl:         ttl,
		maxlen:      maxlen,
		domains:     domains,
		now:         time.Now,
		queens:      map[string]serverQueen{},
		subs:        map[string]map[chan HubMessage]struct{}{},
		verifyCache: map[string]cachedOwner{},
		verifyHTTP:  &http.Client{Timeout: 5 * time.Second},
	}, nil
}

func (s *OvermindServer) Close() error { return s.db.Close() }

func (s *OvermindServer) Serve(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.cfg.Listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ln, err := net.Listen("tcp", s.cfg.Listen)
	if err != nil {
		return err
	}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

func (s *OvermindServer) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" && r.Method == http.MethodGet {
			s.handleHealth(w, r)
			return
		}
		owner, err := s.authenticate(r)
		if err != nil {
			writeServerError(w, http.StatusUnauthorized, err.Error())
			return
		}
		path := r.URL.Path
		switch {
		case path == "/v1/queens" && r.Method == http.MethodGet:
			s.handleListQueens(w, r)
		case strings.HasPrefix(path, "/v1/queens/"):
			qid, err := url.PathUnescape(strings.TrimPrefix(path, "/v1/queens/"))
			if err != nil || qid == "" || strings.Contains(qid, "/") {
				writeServerError(w, http.StatusBadRequest, "invalid queen_id")
				return
			}
			switch r.Method {
			case http.MethodPut:
				s.handlePutQueen(w, r, qid, owner)
			case http.MethodDelete:
				s.handleDeleteQueen(w, r, qid, owner)
			default:
				writeServerError(w, http.StatusMethodNotAllowed, "method not allowed")
			}
		case path == "/v1/rooms" && r.Method == http.MethodGet:
			s.handleListRooms(w, r)
		case strings.HasPrefix(path, "/v1/rooms/"):
			rest := strings.TrimPrefix(path, "/v1/rooms/")
			if strings.HasSuffix(rest, "/messages") {
				room := strings.TrimSuffix(rest, "/messages")
				if err := validateOvermindRoom(room); err != nil {
					writeServerError(w, http.StatusBadRequest, err.Error())
					return
				}
				switch r.Method {
				case http.MethodPost:
					s.handlePostMessage(w, r, room, owner)
				case http.MethodGet:
					s.handleGetMessages(w, r, room)
				default:
					writeServerError(w, http.StatusMethodNotAllowed, "method not allowed")
				}
				return
			}
			if strings.HasSuffix(rest, "/stream") && r.Method == http.MethodGet {
				room := strings.TrimSuffix(rest, "/stream")
				if err := validateOvermindRoom(room); err != nil {
					writeServerError(w, http.StatusBadRequest, err.Error())
					return
				}
				s.handleStream(w, r, room)
				return
			}
			writeServerError(w, http.StatusNotFound, "not found")
		default:
			writeServerError(w, http.StatusNotFound, "not found")
		}
	})
}

func (s *OvermindServer) authenticate(r *http.Request) (string, error) {
	if s.cfg.DevOwner != "" {
		return s.cfg.DevOwner, nil
	}
	if s.cfg.TrustXFCC {
		if xfcc := r.Header.Get("X-Forwarded-Client-Cert"); xfcc != "" {
			if email := parseXFCCEmail(xfcc); email != "" {
				return s.checkDomain(email)
			}
		}
	}
	authz := r.Header.Get("Authorization")
	if strings.HasPrefix(authz, "Bearer ") {
		tok := strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))
		if tok != "" {
			for k, email := range s.cfg.BearerTokens {
				if subtle.ConstantTimeCompare([]byte(tok), []byte(k)) == 1 {
					return s.checkDomain(email)
				}
			}
			if s.cfg.AuthVerifyURL != "" {
				email, err := s.verifyBearer(r.Context(), tok)
				if err != nil {
					return "", err
				}
				return s.checkDomain(email)
			}
		}
	}
	return "", errors.New("Authentication required")
}

func (s *OvermindServer) checkDomain(email string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if !overmindEmailRe.MatchString(email) {
		return "", errors.New("Invalid owner email")
	}
	if len(s.domains) > 0 {
		_, dom, _ := strings.Cut(email, "@")
		if _, ok := s.domains[dom]; !ok {
			return "", errors.New("Domain not allowed")
		}
	}
	return email, nil
}

func (s *OvermindServer) verifyBearer(ctx context.Context, tok string) (string, error) {
	now := s.now()
	s.verifyMu.Lock()
	if c, ok := s.verifyCache[tok]; ok && now.Before(c.expiresAt) {
		s.verifyMu.Unlock()
		return c.email, nil
	}
	s.verifyMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.cfg.AuthVerifyURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := s.verifyHTTP.Do(req)
	if err != nil {
		return "", errors.New("Auth verify failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("Invalid token")
	}
	var body struct {
		Email  string `json:"email"`
		Owner  string `json:"owner"`
		UserID string `json:"user_id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16*1024)).Decode(&body); err != nil {
		return "", errors.New("Invalid verify response")
	}
	email := body.Email
	if email == "" {
		email = body.Owner
	}
	if email == "" {
		email = body.UserID
	}
	if email == "" {
		return "", errors.New("Invalid token")
	}
	s.verifyMu.Lock()
	s.verifyCache[tok] = cachedOwner{email: email, expiresAt: now.Add(5 * time.Minute)}
	s.verifyMu.Unlock()
	return email, nil
}

func parseXFCCEmail(xfcc string) string {
	for _, part := range strings.Split(xfcc, ";") {
		part = strings.TrimSpace(part)
		for _, field := range strings.Split(part, ",") {
			field = strings.Trim(strings.TrimSpace(field), `"`)
			if k, v, ok := strings.Cut(field, "="); ok {
				k = strings.ToLower(strings.TrimSpace(k))
				v = strings.Trim(strings.TrimSpace(v), `"`)
				if (k == "cn" || k == "email" || k == "emailaddress") && overmindEmailRe.MatchString(v) {
					return v
				}
			}
		}
	}
	return ""
}

func emailLocalpart(email string) string {
	lp, _, _ := strings.Cut(strings.ToLower(email), "@")
	return lp
}

func checkQueenOwner(queenID, owner string) error {
	prefix := emailLocalpart(owner) + ":"
	if !strings.HasPrefix(strings.ToLower(queenID), prefix) || len(queenID) <= len(prefix) {
		return fmt.Errorf("queen_id must start with %q", prefix)
	}
	return nil
}

func validateOvermindRoom(room string) error {
	if room == "" || len(room) > 160 || hasForbiddenRunes(room) || strings.ContainsAny(room, "\n\r\t\\") {
		return errors.New("invalid room name")
	}
	for _, seg := range strings.Split(room, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("invalid room name")
		}
	}
	return nil
}

func (s *OvermindServer) sweepLocked() {
	now := s.now()
	for id, q := range s.queens {
		if !now.Before(q.expiresAt) {
			delete(s.queens, id)
		}
	}
}

func (s *OvermindServer) handleHealth(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	s.sweepLocked()
	qCount := len(s.queens)
	rooms := s.collectRoomsLocked()
	s.mu.Unlock()
	writeServerJSON(w, http.StatusOK, HubHealth{
		Status:       "healthy",
		Service:      "overmind",
		ActiveQueens: qCount,
		ActiveRooms:  len(rooms),
	})
}

func (s *OvermindServer) handlePutQueen(w http.ResponseWriter, r *http.Request, qid, owner string) {
	if err := checkQueenOwner(qid, owner); err != nil {
		writeServerError(w, http.StatusForbidden, err.Error())
		return
	}
	var in QueenPayload
	dec := json.NewDecoder(io.LimitReader(r.Body, overmindMaxReqBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeServerError(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.Status == "" {
		in.Status = "working"
	}
	if !slices.Contains(overmindValidStates, in.Status) {
		writeServerError(w, http.StatusBadRequest, "invalid status")
		return
	}
	rooms := make([]string, 0, len(in.Repos))
	for _, repo := range in.Repos {
		rm := "repo:" + repo
		if err := validateOvermindRoom(rm); err != nil {
			writeServerError(w, http.StatusBadRequest, "invalid repo")
			return
		}
		rooms = append(rooms, rm)
	}
	now := s.now().UTC()
	nowStr := now.Format(time.RFC3339Nano)

	s.mu.Lock()
	s.sweepLocked()
	joinedAt := nowStr
	if prev, ok := s.queens[qid]; ok {
		if prev.peer.Owner != owner {
			s.mu.Unlock()
			writeServerError(w, http.StatusForbidden, "queen owned by another user")
			return
		}
		joinedAt = prev.peer.JoinedAt
	}
	peer := HubPeer{
		QueenID:   qid,
		Owner:     owner,
		Repos:     nonNilSlice(in.Repos),
		Rooms:     nonNilSlice(rooms),
		Branch:    in.Branch,
		Env:       in.Env,
		Summary:   in.Summary,
		Touching:  nonNilSlice(in.Touching),
		Status:    in.Status,
		Harness:   in.Harness,
		Model:     in.Model,
		JoinedAt:  joinedAt,
		UpdatedAt: nowStr,
	}
	s.queens[qid] = serverQueen{peer: peer, expiresAt: now.Add(s.ttl)}
	s.mu.Unlock()
	writeServerJSON(w, http.StatusOK, peer)
}

func (s *OvermindServer) handleDeleteQueen(w http.ResponseWriter, _ *http.Request, qid, owner string) {
	if err := checkQueenOwner(qid, owner); err != nil {
		writeServerError(w, http.StatusForbidden, err.Error())
		return
	}
	s.mu.Lock()
	if prev, ok := s.queens[qid]; ok && prev.peer.Owner != owner {
		s.mu.Unlock()
		writeServerError(w, http.StatusForbidden, "queen owned by another user")
		return
	}
	delete(s.queens, qid)
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *OvermindServer) handleListQueens(w http.ResponseWriter, r *http.Request) {
	qRepo := r.URL.Query().Get("repo")
	qEnv := r.URL.Query().Get("env")
	qOwner := r.URL.Query().Get("owner")
	qStatus := r.URL.Query().Get("status")

	s.mu.Lock()
	s.sweepLocked()
	out := make([]HubPeer, 0, len(s.queens))
	for _, sq := range s.queens {
		p := sq.peer
		if qRepo != "" && !slices.Contains(p.Repos, qRepo) {
			continue
		}
		if qEnv != "" && p.Env != qEnv {
			continue
		}
		if qOwner != "" && p.Owner != qOwner {
			continue
		}
		if qStatus != "" && p.Status != qStatus {
			continue
		}
		out = append(out, p)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].QueenID < out[j].QueenID })
	writeServerJSON(w, http.StatusOK, map[string]any{"queens": out})
}

func (s *OvermindServer) collectRoomsLocked() []HubRoom {
	byRoom := map[string]*HubRoom{}
	for _, sq := range s.queens {
		for _, rm := range sq.peer.Rooms {
			hr, ok := byRoom[rm]
			if !ok {
				hr = &HubRoom{Room: rm}
				byRoom[rm] = hr
			}
			hr.Queens++
		}
	}
	rows, err := s.db.Query(`SELECT room, COUNT(*), COALESCE(MAX(id), 0) FROM overmind_messages GROUP BY room`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var rm string
			var cnt int
			var last int64
			if err := rows.Scan(&rm, &cnt, &last); err == nil {
				hr, ok := byRoom[rm]
				if !ok {
					hr = &HubRoom{Room: rm}
					byRoom[rm] = hr
				}
				hr.Messages = cnt
				hr.LastID = last
			}
		}
	}
	out := make([]HubRoom, 0, len(byRoom))
	for _, hr := range byRoom {
		out = append(out, *hr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Room < out[j].Room })
	return out
}

func (s *OvermindServer) handleListRooms(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	s.sweepLocked()
	rooms := s.collectRoomsLocked()
	s.mu.Unlock()
	writeServerJSON(w, http.StatusOK, map[string]any{"rooms": rooms})
}

func (s *OvermindServer) handlePostMessage(w http.ResponseWriter, r *http.Request, room, owner string) {
	var in HubSendPayload
	dec := json.NewDecoder(io.LimitReader(r.Body, overmindMaxReqBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeServerError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := checkQueenOwner(in.From, owner); err != nil {
		writeServerError(w, http.StatusForbidden, err.Error())
		return
	}
	if in.Kind == "" {
		in.Kind = "fyi"
	}
	if !slices.Contains(overmindValidKinds, in.Kind) {
		writeServerError(w, http.StatusBadRequest, "invalid kind")
		return
	}
	if strings.TrimSpace(in.Body) == "" || len(in.Body) > overmindMaxBodyBytes {
		writeServerError(w, http.StatusBadRequest, "invalid body")
		return
	}

	nowStr := s.now().UTC().Format(time.RFC3339Nano)
	toJSON, _ := json.Marshal(nonNilSlice(in.To))
	ccJSON, _ := json.Marshal(nonNilSlice(in.CC))
	refs := in.Refs
	if refs == nil {
		refs = map[string]string{}
	}
	refsJSON, _ := json.Marshal(refs)

	s.mu.Lock()
	tx, err := s.db.Begin()
	if err != nil {
		s.mu.Unlock()
		writeServerError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var lastID int64
	if err := tx.QueryRow(`SELECT COALESCE((SELECT last_id FROM overmind_seqs WHERE room = ?), 0)`, room).Scan(&lastID); err != nil {
		tx.Rollback()
		s.mu.Unlock()
		writeServerError(w, http.StatusInternalServerError, err.Error())
		return
	}
	nextID := lastID + 1
	if _, err := tx.Exec(`INSERT INTO overmind_seqs(room, last_id) VALUES(?, ?) ON CONFLICT(room) DO UPDATE SET last_id = excluded.last_id`, room, nextID); err != nil {
		tx.Rollback()
		s.mu.Unlock()
		writeServerError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if _, err := tx.Exec(`
		INSERT INTO overmind_messages(room, id, sender, owner, to_json, cc_json, kind, topic, refs_json, body, ts)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		room, nextID, in.From, owner, string(toJSON), string(ccJSON), in.Kind, in.Topic, string(refsJSON), in.Body, nowStr); err != nil {
		tx.Rollback()
		s.mu.Unlock()
		writeServerError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if nextID > int64(s.maxlen) {
		_, _ = tx.Exec(`DELETE FROM overmind_messages WHERE room = ? AND id <= ?`, room, nextID-int64(s.maxlen))
	}
	if err := tx.Commit(); err != nil {
		s.mu.Unlock()
		writeServerError(w, http.StatusInternalServerError, err.Error())
		return
	}

	msg := HubMessage{
		Room:  room,
		ID:    nextID,
		From:  in.From,
		Owner: owner,
		To:    nonNilSlice(in.To),
		CC:    nonNilSlice(in.CC),
		Kind:  in.Kind,
		Topic: in.Topic,
		Refs:  refs,
		Body:  in.Body,
		TS:    nowStr,
	}
	// Refresh sender TTL if present.
	if sq, ok := s.queens[in.From]; ok && sq.peer.Owner == owner {
		sq.expiresAt = s.now().Add(s.ttl)
		sq.peer.UpdatedAt = nowStr
		s.queens[in.From] = sq
	}
	for ch := range s.subs[room] {
		select {
		case ch <- msg:
		default:
		}
	}
	s.mu.Unlock()

	writeServerJSON(w, http.StatusCreated, msg)
}

func (s *OvermindServer) queryMessages(room string, after int64, to string, limit int) ([]HubMessage, error) {
	rows, err := s.db.Query(`
		SELECT room, id, sender, owner, to_json, cc_json, kind, topic, refs_json, body, ts
		FROM overmind_messages WHERE room = ? AND id > ? ORDER BY id ASC LIMIT ?`, room, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HubMessage{}
	for rows.Next() {
		var m HubMessage
		var toJ, ccJ, refsJ string
		if err := rows.Scan(&m.Room, &m.ID, &m.From, &m.Owner, &toJ, &ccJ, &m.Kind, &m.Topic, &refsJ, &m.Body, &m.TS); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(toJ), &m.To)
		_ = json.Unmarshal([]byte(ccJ), &m.CC)
		_ = json.Unmarshal([]byte(refsJ), &m.Refs)
		if to != "" && !hubMsgMatchesTo(m, to) {
			continue
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func hubMsgMatchesTo(m HubMessage, to string) bool {
	if len(m.To) == 0 && len(m.CC) == 0 {
		return true
	}
	return slices.Contains(m.To, to) || slices.Contains(m.CC, to) || slices.Contains(m.To, "all")
}

func (s *OvermindServer) handleGetMessages(w http.ResponseWriter, r *http.Request, room string) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	to := r.URL.Query().Get("to")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	msgs, err := s.queryMessages(room, after, to, limit)
	if err != nil {
		writeServerError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeServerJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func (s *OvermindServer) handleStream(w http.ResponseWriter, r *http.Request, room string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeServerError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	to := r.URL.Query().Get("to")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))

	ch := make(chan HubMessage, 64)
	s.mu.Lock()
	if s.subs[room] == nil {
		s.subs[room] = map[chan HubMessage]struct{}{}
	}
	s.subs[room][ch] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subs[room], ch)
		if len(s.subs[room]) == 0 {
			delete(s.subs, room)
		}
		s.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	sent := 0
	lastSent := after
	backlog, err := s.queryMessages(room, after, to, 500)
	if err == nil {
		for _, m := range backlog {
			b, _ := json.Marshal(m)
			fmt.Fprintf(w, "id: %d\ndata: %s\n\n", m.ID, b)
			lastSent = m.ID
			sent++
			if limit > 0 && sent >= limit {
				flusher.Flush()
				return
			}
		}
		flusher.Flush()
	}

	ticker := time.NewTicker(overmindSSEKeepalive)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			_, _ = io.WriteString(w, ": keepalive\n\n")
			flusher.Flush()
		case m := <-ch:
			if m.ID <= lastSent {
				continue
			}
			if to != "" && !hubMsgMatchesTo(m, to) {
				continue
			}
			b, _ := json.Marshal(m)
			fmt.Fprintf(w, "id: %d\ndata: %s\n\n", m.ID, b)
			flusher.Flush()
			lastSent = m.ID
			sent++
			if limit > 0 && sent >= limit {
				return
			}
		}
	}
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func writeServerJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeServerError(w http.ResponseWriter, code int, msg string) {
	writeServerJSON(w, code, map[string]string{"detail": msg})
}
