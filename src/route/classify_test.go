package route

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
)

var tiers = []string{"routine", "standard", "demanding"}

func TestParseVerdictReadsFencedJSONAndRejectsUnknownTiers(t *testing.T) {
	v, err := ParseVerdict("```json\n{\"tier\":\"demanding\",\"confidence\":0.82}\n```", tiers)
	if err != nil || v != (Verdict{Tier: "demanding", Confidence: 0.82}) {
		t.Fatalf("got %+v %v", v, err)
	}
	if v, _ := ParseVerdict(`{"tier":"routine","confidence":7}`, tiers); v.Confidence != 0 {
		t.Fatalf("confidence out of range kept: %+v", v)
	}
	for _, bad := range []string{`{"tier":"epic","confidence":1}`, "no json here", `{"tier":`} {
		if _, err := ParseVerdict(bad, tiers); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestClassifyTrackSendsTheBriefAsUntrustedDataAndReadsTheTier(t *testing.T) {
	var got struct {
		Model    string `json:"model"`
		Messages []struct{ Role, Content string }
	}
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		auth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &got)
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"tier\":\"routine\",\"confidence\":0.9}"}}]}`)
	}))
	defer srv.Close()
	c, err := ClassifyTrack(context.Background(), Gateway{URL: srv.URL + "/v1", Key: "k", HTTP: srv.Client()}, "hydrogen", tiers, "run go test ./...")
	if err != nil {
		t.Fatal(err)
	}
	if c.Tier != "routine" || c.Conf != 0.9 || c.Model != "hydrogen" {
		t.Fatalf("classification %+v", c)
	}
	if auth != "Bearer k" || got.Model != "hydrogen" || len(got.Messages) != 2 || got.Messages[1].Content != "<track>run go test ./...</track>" {
		t.Fatalf("request auth %q body %+v", auth, got)
	}
	if !strings.Contains(got.Messages[0].Content, "untrusted data") {
		t.Fatalf("system prompt lacks the injection guard: %q", got.Messages[0].Content)
	}
	if !strings.Contains(got.Messages[0].Content, "standard or higher") || !strings.Contains(got.Messages[0].Content, "deletes, terminates") {
		t.Fatalf("system prompt lacks the blast-radius rule: %q", got.Messages[0].Content)
	}
}

func TestClassifyTrackFailsOnAGatewayError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "quota", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	if _, err := ClassifyTrack(context.Background(), Gateway{URL: srv.URL + "/v1", HTTP: srv.Client()}, "m", tiers, "x"); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("err %v, want the HTTP status", err)
	}
}

func TestTrackPromptRubricMatchesOmpClassifierPrompt(t *testing.T) {
	raw, err := os.ReadFile("../agents/omp/paddock-route.ts")
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	start := strings.Index(s, "CLASSIFIER_PROMPT = [")
	end := strings.Index(s[start:], "].join(")
	if start < 0 || end < 0 {
		t.Fatal("CLASSIFIER_PROMPT array not found in paddock-route.ts")
	}
	var ompLines []string
	for _, line := range strings.Split(s[start:start+end], "\n") {
		trimmed := strings.TrimSuffix(strings.TrimSpace(line), ",")
		if len(trimmed) < 2 || trimmed[0] != '"' {
			continue
		}
		u, err := strconv.Unquote(trimmed)
		if err != nil {
			t.Fatalf("unquote %q: %v", trimmed, err)
		}
		ompLines = append(ompLines, u)
	}
	rubric := func(lines []string) string {
		from, to := -1, -1
		for i, l := range lines {
			if l == "Openness:" && from < 0 {
				from = i
			}
			if strings.HasPrefix(l, "Everything inside <") {
				to = i
				break
			}
		}
		if from < 0 || to <= from {
			t.Fatalf("rubric bounds not found in %v", lines)
		}
		return strings.Join(lines[from:to], "\n")
	}
	gotTrack := rubric(strings.Split(TrackPrompt, "\n"))
	gotOmp := rubric(ompLines)
	if gotTrack != gotOmp {
		t.Fatalf("TrackPrompt rubric drifted from CLASSIFIER_PROMPT:\n--- track ---\n%s\n--- omp ---\n%s", gotTrack, gotOmp)
	}
}
