package agents

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// What Claude's remote MCP servers need from inside a sandbox: each server's host, and for its
// OAuth login the hosts its authorization server advertises and the browser origin of the login
// page. The servers come from Claude's own config, read at launch: user and local scope in
// .claude.json, the project's .mcp.json, and every installed plugin's.

var (
	mcpHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
	mcpHTTP = http.DefaultClient // a test's TLS server swaps in its own
)

// mcpOAuth is one server's discovered OAuth hosts, cached so a launch makes no request.
type mcpOAuth struct {
	Hosts, Origins []string
	Checked        time.Time
}

const (
	mcpOAuthFresh = 24 * time.Hour // a server that answered
	mcpOAuthRetry = time.Hour      // one that did not: off the VPN, down
)

// claudeMCP returns the hosts and browser origins of the remote MCP servers Claude is set up with.
func claudeMCP(ctx *Ctx) (hosts, origins []string) {
	servers := claudeMCPServers(filepath.Join(ctx.Sys.Home, ".claude"), ctx.Sys.Home, ctx.Cwd)
	oauth := discoverMCPOAuth(filepath.Join(ctx.State, "mcp-oauth.json"), servers, time.Now())
	for _, s := range servers {
		u, _ := url.Parse(s)
		hosts = append(hosts, strings.ToLower(u.Hostname()))
		hosts, origins = append(hosts, oauth[s].Hosts...), append(origins, oauth[s].Origins...)
	}
	slices.Sort(hosts)
	slices.Sort(origins)
	return slices.Compact(hosts), slices.Compact(origins)
}

// claudeMCPServers lists the https URLs of the remote MCP servers in Claude's config (~/.claude.json and its plugins) and in
// the .mcp.json of dir or the nearest parent with one.
func claudeMCPServers(configDir, home, dir string) []string {
	type servers struct {
		MCPServers map[string]struct{ URL string } `json:"mcpServers"`
	}
	var files []servers
	add := func(path string) {
		var s servers
		if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &s) == nil {
			files = append(files, s)
		}
	}
	var cfg struct {
		servers
		Projects map[string]servers `json:"projects"`
	}
	if b, err := os.ReadFile(filepath.Join(home, ".claude.json")); err == nil && json.Unmarshal(b, &cfg) == nil {
		files = append(files, cfg.servers, cfg.Projects[dir])
	}
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".mcp.json")); err == nil {
			add(filepath.Join(d, ".mcp.json"))
			break
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	var installed struct {
		Plugins map[string][]struct{ InstallPath string } `json:"plugins"`
	}
	if b, err := os.ReadFile(filepath.Join(configDir, "plugins", "installed_plugins.json")); err == nil && json.Unmarshal(b, &installed) == nil {
		for _, versions := range installed.Plugins {
			for _, v := range versions {
				add(filepath.Join(v.InstallPath, ".mcp.json"))
				add(filepath.Join(v.InstallPath, ".claude-plugin", "plugin.json"))
			}
		}
	}
	var out []string
	for _, f := range files {
		for _, s := range f.MCPServers {
			if u, err := url.Parse(s.URL); err == nil && u.Scheme == "https" && mcpHost.MatchString(strings.ToLower(u.Hostname())) {
				out = append(out, s.URL)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// discoverMCPOAuth returns each server's OAuth hosts, from the cache file when fresh, else asking
// the servers at once with a short timeout and saving what they said. Answers are network data:
// only https hosts that look like hosts are kept.
func discoverMCPOAuth(cache string, servers []string, now time.Time) map[string]mcpOAuth {
	known := map[string]mcpOAuth{}
	if b, err := os.ReadFile(cache); err == nil {
		json.Unmarshal(b, &known)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	stale := false
	for _, s := range servers {
		k, ok := known[s]
		ttl := mcpOAuthRetry
		if len(k.Hosts) > 0 {
			ttl = mcpOAuthFresh
		}
		if ok && now.Sub(k.Checked) < ttl {
			continue
		}
		stale = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A server behind a VPN that is down must not hold the launch for long.
			c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			found := mcpOAuthOf(c, s)
			found.Checked = now
			mu.Lock()
			known[s] = found
			mu.Unlock()
		}()
	}
	wg.Wait()
	if stale {
		if b, err := json.Marshal(known); err == nil {
			os.WriteFile(cache, b, 0o600)
		}
	}
	return known
}

// mcpOAuthOf follows the MCP authorization discovery: the server's protected-resource metadata
// names its authorization servers (the server itself when it names none), and their metadata
// names the endpoints Claude calls and the page the browser opens.
func mcpOAuthOf(c context.Context, server string) mcpOAuth {
	u, err := url.Parse(server)
	if err != nil {
		return mcpOAuth{}
	}
	origin := "https://" + u.Host
	getJSON := func(url string, v any) bool {
		req, err := http.NewRequestWithContext(c, http.MethodGet, url, nil)
		if err != nil {
			return false
		}
		resp, err := mcpHTTP.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(v) == nil
	}
	var prm struct {
		AuthorizationServers []string `json:"authorization_servers"`
	}
	if !getJSON(origin+"/.well-known/oauth-protected-resource"+strings.TrimSuffix(u.Path, "/"), &prm) {
		getJSON(origin+"/.well-known/oauth-protected-resource", &prm)
	}
	ases := prm.AuthorizationServers
	if len(ases) == 0 {
		ases = []string{origin}
	}
	var out mcpOAuth
	keep := func(raw string, origin bool) {
		v, err := url.Parse(raw)
		if err != nil || v.Scheme != "https" {
			return
		}
		h := strings.ToLower(v.Hostname())
		if !mcpHost.MatchString(h) {
			return
		}
		out.Hosts = append(out.Hosts, h)
		if origin {
			out.Origins = append(out.Origins, "https://"+h)
		}
	}
	for _, as := range ases {
		var md struct {
			Issuer                string `json:"issuer"`
			AuthorizationEndpoint string `json:"authorization_endpoint"`
			TokenEndpoint         string `json:"token_endpoint"`
			RegistrationEndpoint  string `json:"registration_endpoint"`
		}
		as = strings.TrimSuffix(as, "/")
		if !getJSON(as+"/.well-known/oauth-authorization-server", &md) && !getJSON(as+"/.well-known/openid-configuration", &md) {
			continue
		}
		keep(as, false)
		keep(md.Issuer, false)
		keep(md.AuthorizationEndpoint, true)
		keep(md.TokenEndpoint, false)
		keep(md.RegistrationEndpoint, false)
	}
	slices.Sort(out.Hosts)
	slices.Sort(out.Origins)
	out.Hosts, out.Origins = slices.Compact(out.Hosts), slices.Compact(out.Origins)
	return out
}
