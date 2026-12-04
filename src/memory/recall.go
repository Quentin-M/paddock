package memory

// Recall is what a harness adds to each prompt on its own: the memory files and past turns that
// share the prompt's rarest words, a few lines, never one the session was already shown.
//
//	prompt ─▶ words ─▶ document frequency ─▶ rarest 8, OR'd ─▶ Search ─▶ ≥ 2 words shared ─▶ lines

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	recallTerms = 8
	commonShare = 0.05 // a word in more than this share of turns says nothing
)

const (
	recallHits    = 5
	recallNotes   = 2
	RecallBudget  = 2400 // bytes of context per prompt
	recallPrompt  = 4000 // prompt bytes read for words
	recallSnippet = 240
)

var (
	recallWord = regexp.MustCompile(`[\p{L}\p{N}_]{3,}`)
	stopwords  = map[string]bool{}
)

func init() {
	for _, w := range strings.Fields(`the and for are but not you your yours with this that these those from have has had
		was were will would could should can cant cannot did does doing done what when where which who whom why how
		all any some our ours their there here then than them they its it's into onto about above after again
		also just only very more most much many such same other each both few own off out over under now
		please thanks thank okay yes let lets make sure want need like get got use using used see look
		one two way well good new still even ever via per its isnt dont doesnt didnt wont shouldnt
		claude codex omp agent session sessions file files code run tests test`) {
		stopwords[w] = true
	}
}

// recallTerms are a prompt's rarest words that the index holds; none when it has no word worth a
// search.
func (x *Index) recallTerms(ctx context.Context, prompt string) ([]string, error) {
	if len(prompt) > recallPrompt {
		prompt = prompt[:recallPrompt]
	}
	var words []string
	seen := map[string]bool{}
	for _, w := range recallWord.FindAllString(strings.ToLower(prompt), -1) {
		if stopwords[w] || seen[w] || isNumber(w) {
			continue
		}
		seen[w] = true
		words = append(words, w)
	}
	if len(words) == 0 {
		return nil, nil
	}
	var total int64
	if err := x.ro.QueryRowContext(ctx, `SELECT count(*) FROM turn`).Scan(&total); err != nil {
		return nil, err
	}
	type tf struct {
		term string
		doc  int64
	}
	var found []tf
	for _, w := range words[:min(len(words), 40)] {
		// One lookup per word: fts5vocab seeks on term =, and scans its whole vocabulary for IN.
		var doc int64
		err := x.ro.QueryRowContext(ctx, `SELECT doc FROM turn_vocab WHERE term = ?`, w).Scan(&doc)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		} else if err != nil {
			return nil, err
		}
		if total < 200 || float64(doc) <= commonShare*float64(total) {
			found = append(found, tf{w, doc})
		}
	}
	slices.SortFunc(found, func(a, b tf) int { return int(a.doc - b.doc) })
	var out []string
	for _, t := range found[:min(len(found), recallTerms)] {
		out = append(out, t.term)
	}
	return out, nil
}

func isNumber(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// Recall renders the context for one prompt of session, which sits in project, within budget
// bytes. It records what it showed, so the next prompt brings new lines only.
func (x *Index) Recall(ctx context.Context, prompt, project, session string, budget int) (string, error) {
	// One shared word is chance; two is a lead.
	const need = 2
	terms, err := x.recallTerms(ctx, prompt)
	if err != nil || len(terms) < need {
		return "", err
	}
	q := Query{Text: strings.Join(terms, " OR "), Project: project, Exclude: session, Limit: recallHits * 3, Notes: true}
	hits, err := x.Search(ctx, q)
	if err != nil {
		return "", err
	}
	shown := map[string]bool{}
	if session != "" {
		rows, err := x.ro.QueryContext(ctx, `SELECT ref FROM recalled WHERE session = ?`, session)
		if err != nil {
			return "", err
		}
		for rows.Next() {
			var r string
			rows.Scan(&r)
			shown[r] = true
		}
		rows.Close()
	}
	var lines, refs []string
	size, notes := 0, 0
	for _, h := range hits {
		if len(lines) >= recallHits || shown[h.Ref()] || h.Note && (notes >= recallNotes || h.Origin == session && session != "") {
			continue
		}
		text, err := x.hitText(ctx, h)
		if err != nil {
			return "", err
		}
		if shared(text, terms) < need {
			continue
		}
		line := recallLine(h)
		if size+len(line) > budget {
			break
		}
		lines, refs, size = append(lines, line), append(refs, h.Ref()), size+len(line)
		if h.Note {
			notes++
		}
	}
	if len(lines) == 0 {
		return "", nil
	}
	if session != "" {
		for _, r := range refs {
			x.db.ExecContext(ctx, `INSERT OR IGNORE INTO recalled(session, ref) VALUES(?, ?)`, session, r)
		}
	}
	return "<memory-recall>\nFrom past sessions and memory files, matched on this prompt's words. Open a session turn with " +
		"the memory read tool (session id and #seq) before you rely on it; these are leads, not facts.\n" +
		strings.Join(lines, "") + "</memory-recall>", nil
}

func (x *Index) hitText(ctx context.Context, h Hit) (string, error) {
	var s string
	var err error
	if h.Note {
		err = x.ro.QueryRowContext(ctx, `SELECT name || ' ' || coalesce(description, '') || ' ' || coalesce(body, '') FROM note WHERE path = ?`, h.Path).Scan(&s)
	} else {
		err = x.ro.QueryRowContext(ctx, `SELECT coalesce(prose, io, thinking, '') FROM turn WHERE id = ?`, h.Turn).Scan(&s)
	}
	return strings.ToLower(s), err
}

// shared counts the terms text holds as words.
func shared(text string, terms []string) int {
	have := map[string]bool{}
	for _, w := range recallWord.FindAllString(text, -1) {
		have[w] = true
	}
	n := 0
	for _, t := range terms {
		if have[t] {
			n++
		}
	}
	return n
}

func recallLine(h Hit) string {
	day := ""
	if !h.At.IsZero() {
		day = h.At.Local().Format("2006-01-02")
	}
	snip := clip(h.Snippet, recallSnippet)
	if h.Note {
		from := ""
		if h.Origin != "" {
			from = ", from session " + h.Origin
		}
		return fmt.Sprintf("- memory %s (%s%s): %s\n", h.Title, day, from, snip)
	}
	title := clip(h.Title, 60)
	return fmt.Sprintf("- %s %s %s %q %s: %s\n", h.Ref(), day, h.Harness, title, h.Role, snip)
}

// Line renders a hit for the search tool.
func (h Hit) Line() string {
	when := ""
	if !h.At.IsZero() {
		when = h.At.Local().Format("2006-01-02 15:04")
	}
	if h.Note {
		from := ""
		if h.Origin != "" {
			from = " from " + h.Origin
		}
		return fmt.Sprintf("memory %s  %s%s  %s  %s\n", h.Title, when, from, h.Path, h.Snippet)
	}
	role := h.Role
	if h.Tool != "" {
		role += " " + h.Tool
	}
	return fmt.Sprintf("%s  %s  %s  %s  %q  %s: %s\n", h.Ref(), when, h.Harness, h.Project, clip(h.Title, 60), role, h.Snippet)
}

// Recent renders the project's latest sessions, a line each, for a session's opening context.
func (x *Index) Recent(ctx context.Context, project, except string, n int) (string, error) {
	ss, err := x.Sessions(ctx, project, "", n+1)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	k := 0
	for _, s := range ss {
		if s.Session == except || k == n {
			continue
		}
		k++
		fmt.Fprintf(&b, "- %s %s %s %q (%d turns)\n", s.Ended.Local().Format("2006-01-02"), s.Harness, s.Session,
			clip(oneLine(s.Title), 80), s.Turns)
	}
	return b.String(), nil
}

// Stale reports whether the last sync is older than ttl.
func (x *Index) Stale(ctx context.Context, ttl time.Duration) bool {
	return x.now().Sub(x.Synced(ctx)) > ttl
}
