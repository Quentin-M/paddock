package route

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseFactsReadsFencedItemsByIndex(t *testing.T) {
	got, err := ParseFacts("```json\n{\"items\":[{\"index\":1,\"code\":true,\"confidence\":0.82},{\"index\":0,\"security\":true,\"confidence\":7},{\"code\":true}]}\n```")
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]Facts{1: {Code: true, Confidence: 0.82}, 0: {Security: true}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for _, bad := range []string{"no json here", `{"items":`, ""} {
		if _, err := ParseFacts(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestClassifyTrackSendsTheBriefAsUntrustedDataAndReadsTheFacts(t *testing.T) {
	var got struct {
		Model     string `json:"model"`
		MaxTokens int    `json:"max_tokens"`
		Messages  []struct{ Role, Content string }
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
		io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"items\":[{\"index\":0,\"mutates\":true,\"confidence\":0.9}]}"}}]}`)
	}))
	defer srv.Close()
	c, err := ClassifyTrack(context.Background(), Gateway{URL: srv.URL + "/v1", Key: "k", HTTP: srv.Client()}, "ergo", "worker", "merge PR 12")
	if err != nil {
		t.Fatal(err)
	}
	if c.Facts == nil || *c.Facts != (Facts{Mutates: true, Confidence: 0.9}) || c.StopReason != "stop" || c.Model != "ergo" {
		t.Fatalf("classification %+v", c)
	}
	user := `<assignments>{"items":[{"agent":"worker","index":0,"task":"merge PR 12"}]}</assignments>`
	if auth != "Bearer k" || got.Model != "ergo" || got.MaxTokens != MaxTokens || len(got.Messages) != 2 || got.Messages[0].Content != Prompt || got.Messages[1].Content != user {
		t.Fatalf("request auth %q body %+v", auth, got)
	}
}

func TestClassifyTrackKeepsTheReplyItCannotRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"finish_reason":"length","message":{"content":"{\"items\":[{\"index\":0,"}}]}`)
	}))
	defer srv.Close()
	c, err := ClassifyTrack(context.Background(), Gateway{URL: srv.URL + "/v1", HTTP: srv.Client()}, "m", "worker", "x")
	if err == nil || c.Reply != `{"items":[{"index":0,` || c.StopReason != "length" || c.Facts != nil {
		t.Fatalf("err %v classification %+v", err, c)
	}
}

func TestClassifyTrackFailsOnAGatewayError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "quota", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	if _, err := ClassifyTrack(context.Background(), Gateway{URL: srv.URL + "/v1", HTTP: srv.Client()}, "m", "worker", "x"); err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("err %v, want the HTTP status", err)
	}
}
