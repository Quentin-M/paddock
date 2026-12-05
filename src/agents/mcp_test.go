package agents

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Every scope Claude reads MCP servers from, remote https servers only.
func TestClaudeMCPServersReadsEveryScope(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cfg, repo := filepath.Join(home, ".claude"), filepath.Join(root, "repo")
	dir := filepath.Join(repo, "sub")
	plugin := filepath.Join(cfg, "plugins", "cache", "m", "p", "1.0.0")
	writeFile(t, home+"/.claude.json", `{"mcpServers": {
	  "user": {"type": "http", "url": "https://user.example.com/mcp"},
	  "stdio": {"command": "uv", "args": ["run", "x"]},
	  "plain": {"type": "http", "url": "http://insecure.example.com/mcp"}},
	 "projects": {"`+dir+`": {"mcpServers": {"local": {"url": "https://local.example.com/mcp"}}},
	              "/elsewhere": {"mcpServers": {"other": {"url": "https://other.example.com/mcp"}}}}}`)
	writeFile(t, repo+"/.mcp.json", `{"mcpServers": {"project": {"url": "https://project.example.com/mcp"}}}`)
	writeFile(t, cfg+"/plugins/installed_plugins.json", `{"plugins": {"p@m": [{"installPath": "`+plugin+`"}]}}`)
	writeFile(t, plugin+"/.mcp.json", `{"mcpServers": {"a": {"url": "https://plugin.example.com/mcp"}}}`)
	writeFile(t, plugin+"/.claude-plugin/plugin.json", `{"name": "p", "mcpServers": {"b": {"url": "https://manifest.example.com/mcp"}}}`)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	got := claudeMCPServers(cfg, home, dir)
	want := []string{"https://local.example.com/mcp", "https://manifest.example.com/mcp", "https://plugin.example.com/mcp",
		"https://project.example.com/mcp", "https://user.example.com/mcp"}
	if !slices.Equal(got, want) {
		t.Errorf("servers = %v, want %v", got, want)
	}
}

// Discovery follows protected-resource metadata to the authorization server, keeps its https
// hosts, and caches the answer: the next launch asks nothing.
func TestDiscoverMCPOAuthFollowsMetadataAndCaches(t *testing.T) {
	var asked atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/mcp":
			w.Write([]byte(`{"authorization_servers": ["` + srv.URL + `/as"]}`))
		case "/as/.well-known/oauth-authorization-server":
			w.Write([]byte(`{"issuer": "` + srv.URL + `/as", "authorization_endpoint": "https://login.example.com/authorize",
			  "token_endpoint": "https://token.example.com/token", "registration_endpoint": "http://plain.example.com/reg"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	mcpHTTP = srv.Client()
	defer func() { mcpHTTP = http.DefaultClient }()

	server := srv.URL + "/mcp"
	cache := filepath.Join(t.TempDir(), "mcp-oauth.json")
	now := time.Now()
	got := discoverMCPOAuth(cache, []string{server}, now)[server]
	if !slices.Contains(got.Hosts, "login.example.com") || !slices.Contains(got.Hosts, "token.example.com") ||
		slices.Contains(got.Hosts, "plain.example.com") || !slices.Equal(got.Origins, []string{"https://login.example.com"}) {
		t.Fatalf("oauth = %+v", got)
	}
	before := asked.Load()
	if again := discoverMCPOAuth(cache, []string{server}, now.Add(time.Hour))[server]; !slices.Equal(again.Hosts, got.Hosts) {
		t.Errorf("cached oauth = %+v, want %+v", again, got)
	}
	if asked.Load() != before {
		t.Errorf("a fresh cache still asked the server %d times", asked.Load()-before)
	}
	discoverMCPOAuth(cache, []string{server}, now.Add(25*time.Hour))
	if asked.Load() == before {
		t.Error("a day-old cache was not refreshed")
	}
}

// A server that does not answer costs one bounded wait, then nothing until the retry is due.
func TestDiscoverMCPOAuthRemembersSilence(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "mcp-oauth.json")
	server := "https://unreachable.invalid/mcp"
	now := time.Now()
	start := time.Now()
	if got := discoverMCPOAuth(cache, []string{server}, now)[server]; len(got.Hosts) != 0 {
		t.Fatalf("oauth = %+v", got)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("discovery took %v", took)
	}
	b, _ := os.ReadFile(cache)
	if !strings.Contains(string(b), server) {
		t.Errorf("silence not cached: %s", b)
	}
}

// Only marketplaces Claude reads from a local directory are opened; fetched ones live in its own dir.
func TestClaudeLocalMarketplaces(t *testing.T) {
	cfg := t.TempDir()
	writeFile(t, cfg+"/plugins/known_marketplaces.json", `{
	  "local": {"source": {"source": "directory", "path": "/opt/m"}, "installLocation": "/opt/m"},
	  "gh": {"source": {"source": "github", "repo": "a/b"}, "installLocation": "`+cfg+`/plugins/marketplaces/gh"},
	  "rel": {"source": {"source": "directory"}, "installLocation": "relative/dir"}}`)
	if got := claudeLocalMarketplaces(cfg); !slices.Equal(got, []string{"/opt/m"}) {
		t.Errorf("marketplaces = %v", got)
	}
}
