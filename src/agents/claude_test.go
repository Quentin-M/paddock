package agents

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/fsx"
)

func settingsOf(t *testing.T, ctx *Ctx) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(ctx.Sys.Home, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestClaudeSyncGateway(t *testing.T) {
	ctx := fixture(t, gateway())
	if err := (claude{}).Sync(ctx); err != nil {
		t.Fatal(err)
	}
	s := settingsOf(t, ctx)
	for k, want := range map[string]any{"model": "big[1m]", "apiKeyHelper": "gw-key", "outputStyle": "i-have-adhd",
		"tui": "fullscreen", "skipDangerousModePermissionPrompt": true, "autoMemoryEnabled": true,
		"idleCompaction": true} {
		if s[k] != want {
			t.Errorf("%s = %v, want %v", k, s[k], want)
		}
	}
	env, _ := s["env"].(map[string]any)
	for k, want := range map[string]string{"CLAUDE_CODE_IDLE_COMPACT_MIN_TOKENS": "100000",
		"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "450000",
		"ENABLE_PROMPT_CACHING_1H":        "1", "ENABLE_TOOL_SEARCH": "true",
		"CLAUDE_CODE_SUBAGENT_MODEL": "small", "ANTHROPIC_DEFAULT_HAIKU_MODEL": "small"} {
		if env[k] != want {
			t.Errorf("env[%s] = %v, want %s", k, env[k], want)
		}
	}
	if attr, ok := s["attribution"].(map[string]any); !ok || attr["commit"] != "" || attr["pr"] != "" {
		t.Errorf("attribution = %v, want empty commit and pr", s["attribution"])
	}
	allow := s["permissions"].(map[string]any)["allow"].([]any)
	if len(allow) != 2 || allow[0] != "Bash(git push --force-with-lease *)" || allow[1] != "Bash(git push --force-with-lease=*)" {
		t.Errorf("allow = %v", allow)
	}
	hooks := s["hooks"].(map[string]any)
	// Every source (startup, resume, clear, compact, fork) moves the pane's record to the new session,
	// opens with the latest sessions, and every prompt gets its recall.
	self := "'" + filepath.Join(ctx.State, "bin", "paddock") + "'"
	for e, want := range map[string][]string{"SessionStart": {self + " herdr start", self + " memory context --no-index"},
		"UserPromptSubmit": {self + " memory recall", self + " warm prompt"},
		"SessionEnd":       {self + " herdr end", self + " warm end"},
		"Stop":             {self + " warm stop", self + " swarm push --hook"},
		"PostToolUse":      {self + " handoff tool", self + " swarm push --hook"}} {
		groups := hooks[e].([]any)
		g := groups[0].(map[string]any)
		var got []string
		for _, h := range g["hooks"].([]any) {
			h := h.(map[string]any)
			wait, rewake := 10.0, any(nil)
			if strings.HasSuffix(h["command"].(string), " swarm push --hook") {
				wait, rewake = 86400.0, true
			}
			if h["timeout"] != wait || h["asyncRewake"] != rewake {
				t.Errorf("%s hook %v, want timeout %v and asyncRewake %v", e, h, wait, rewake)
			}
			got = append(got, h["command"].(string))
		}
		n := 1
		if e == "SessionStart" {
			n = 2
		}
		if len(groups) != n || g["matcher"] != nil || !slices.Equal(got, want) {
			t.Errorf("%s hooks = %v, want %v", e, groups, want)
		}
	}
	// After a compaction the handoff written before it comes back.
	if g := hooks["SessionStart"].([]any)[1].(map[string]any); g["matcher"] != "compact" ||
		g["hooks"].([]any)[0].(map[string]any)["command"] != self+" handoff restore" {
		t.Errorf("SessionStart compact group = %v, want %s handoff restore", g, self)
	}
	if s["autoDreamEnabled"] != false || s["autoMemoryEnabled"] != true || s["cleanupPeriodDays"] != 365.0 {
		t.Errorf("memory settings: dream %v, auto memory %v, cleanup %v; want claude's dream off, its memory on, "+
			"a year of transcripts until the archive holds them", s["autoDreamEnabled"], s["autoMemoryEnabled"], s["cleanupPeriodDays"])
	}
	raw, _ := os.ReadFile(filepath.Join(ctx.Sys.Home, ".claude", "settings.json"))
	text := string(raw)
	if !strings.HasSuffix(text, "}\n") || !strings.Contains(text, "\n  \"model\"") {
		t.Errorf("settings.json not 2-space indented with trailing newline")
	}
	for _, f := range []string{"CLAUDE.md", "output-styles/i-have-adhd.md", "skills/trace/SKILL.md"} {
		if _, err := os.Stat(filepath.Join(ctx.Sys.Home, ".claude", f)); err != nil {
			t.Errorf("missing %s: %v", f, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(ctx.Sys.Home, ".claude", "agents")); !os.IsNotExist(err) {
		t.Errorf("agents dir generated")
	}
	if style, _ := os.ReadFile(filepath.Join(ctx.Sys.Home, ".claude", "output-styles", "i-have-adhd.md")); !strings.HasPrefix(string(style), "---\n") {
		t.Errorf("output style lost its frontmatter: %q", style)
	}
}

func TestClaudeModelNarrowContext(t *testing.T) {
	m := gateway()
	m.Raw["roles"].(map[string]any)["default"] = "rev"
	if got := ClaudeModel(m); got != "rev" {
		t.Errorf("model = %q, want rev", got)
	}
}

// The plugin `paddock warm` replaces is switched off where the user has it, and nothing else in
// enabledPlugins changes; a settings file without it gets no entry.
func TestClaudeSyncDisablesTheCacheWarmerPlugin(t *testing.T) {
	ctx := fixture(t, &config.Models{Raw: map[string]any{}})
	path := filepath.Join(ctx.Sys.Home, ".claude", "settings.json")
	write(t, path, `{"enabledPlugins": {"cc-cache-warmer@cc-cache-warmer": true, "slack@claude-plugins-official": true}}`, 0o644)
	for range 2 {
		must(t, (claude{}).Sync(ctx))
	}
	p, _ := settingsOf(t, ctx)["enabledPlugins"].(map[string]any)
	if p["cc-cache-warmer@cc-cache-warmer"] != false || p["slack@claude-plugins-official"] != true || len(p) != 2 {
		t.Errorf("enabledPlugins = %v, want the warmer false and slack kept", p)
	}

	write(t, path, `{"enabledPlugins": {"slack@claude-plugins-official": true}}`, 0o644)
	must(t, (claude{}).Sync(ctx))
	if p, _ := settingsOf(t, ctx)["enabledPlugins"].(map[string]any); len(p) != 1 {
		t.Errorf("enabledPlugins = %v, want no warmer entry added", p)
	}
}

func TestClaudeSyncKeepsClaudeOwnedKeys(t *testing.T) {
	ctx := fixture(t, &config.Models{Raw: map[string]any{}})
	path := filepath.Join(ctx.Sys.Home, ".claude", "settings.json")
	write(t, path, `{"enabledPlugins": {"slack@claude-plugins-official": true}, "model": "stale",
		"apiKeyHelper": "old-gw-key", "hooks": {"PreToolUse": []}, "statusLine": {"type": "command", "padding": 0}}`, 0o644)
	for range 2 {
		if err := (claude{}).Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	s := settingsOf(t, ctx)
	if p, _ := s["enabledPlugins"].(map[string]any); p["slack@claude-plugins-official"] != true {
		t.Errorf("enabledPlugins = %v, want slack kept", s["enabledPlugins"])
	}
	if sl, _ := s["statusLine"].(map[string]any); sl["padding"] != 0.0 {
		t.Errorf("statusLine = %v, want kept", s["statusLine"])
	}
	if s["model"] == "stale" || s["outputStyle"] != "i-have-adhd" {
		t.Errorf("launcher keys not applied: model=%v outputStyle=%v", s["model"], s["outputStyle"])
	}
	if _, ok := s["apiKeyHelper"]; ok {
		t.Errorf("stale apiKeyHelper kept: %v", s["apiKeyHelper"])
	}
	if _, ok := s["hooks"].(map[string]any)["PreToolUse"]; ok {
		t.Errorf("stale hook event kept: %v", s["hooks"])
	}
	raw, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(raw), "{\n  \"enabledPlugins\"") {
		t.Errorf("existing key order lost:\n%s", raw)
	}
}

// Bare claude's ~/.claude holds other tools' hooks (herdr's agent state) and user env; a sync keeps
// them and replaces every paddock binary's hooks, its own and a stale build's, with its own once.
func TestClaudeSyncMergesForeignHooksAndEnv(t *testing.T) {
	ctx := fixture(t, &config.Models{Raw: map[string]any{}})
	path := filepath.Join(ctx.Sys.Home, ".claude", "settings.json")
	herdr := "bash '/h/.claude/hooks/herdr-agent-state.sh' session"
	write(t, path, `{"env": {"CLAUDE_CODE_SCROLL_SPEED": "3"}, "permissions": {"allow": ["Bash(ls)"], "deny": ["Bash(rm)"]},
		"hooks": {"SessionStart": [{"matcher": "^startup$", "hooks": [{"type": "command", "command": "`+herdr+`", "timeout": 10}]},
		{"hooks": [{"type": "command", "command": "'`+ctx.Self()+`' herdr start", "timeout": 10}]},
		{"hooks": [{"type": "command", "command": "'/gone/state/bin/`+filepath.Base(ctx.Self())+`' herdr start", "timeout": 10}]}]}}`, 0o644)
	for range 2 {
		must(t, (claude{}).Sync(ctx))
	}
	s := settingsOf(t, ctx)
	starts, _ := s["hooks"].(map[string]any)["SessionStart"].([]any)
	var cmds []string
	for _, g := range starts {
		for _, h := range g.(map[string]any)["hooks"].([]any) {
			cmds = append(cmds, h.(map[string]any)["command"].(string))
		}
	}
	self := fsx.ShellQuote(ctx.Self())
	want := []string{herdr, self + " herdr start", self + " memory context --no-index", self + " handoff restore"}
	if !slices.Equal(cmds, want) {
		t.Errorf("SessionStart commands = %q, want %q", cmds, want)
	}
	env := s["env"].(map[string]any)
	if env["CLAUDE_CODE_SCROLL_SPEED"] != "3" || env["ENABLE_TOOL_SEARCH"] != "true" {
		t.Errorf("env = %v, want the user's key kept beside paddock's", env)
	}
	perms := s["permissions"].(map[string]any)
	allow := perms["allow"].([]any)
	if allow[0] != "Bash(ls)" || len(allow) != 3 || perms["deny"].([]any)[0] != "Bash(rm)" {
		t.Errorf("permissions = %v, want the user's rules kept and paddock's added once", perms)
	}
}

func TestClaudeSyncRejectsCorruptSettings(t *testing.T) {
	ctx := fixture(t, gateway())
	path := filepath.Join(ctx.Sys.Home, ".claude", "settings.json")
	write(t, path, `{"enabledPlugins": `, 0o644)
	if err := (claude{}).Sync(ctx); err == nil || !strings.Contains(err.Error(), "settings.json") {
		t.Fatalf("err = %v, want parse error naming settings.json", err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != `{"enabledPlugins": ` {
		t.Errorf("corrupt file overwritten: %q", raw)
	}
}

func TestClaudeEnv(t *testing.T) {
	for name, m := range map[string]*config.Models{"gateway": gateway(), "none": {Raw: map[string]any{}}} {
		t.Run(name, func(t *testing.T) {
			ctx := fixture(t, m)
			for _, k := range []string{"ANTHROPIC_BASE_URL", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_MODEL"} {
				ctx.Env[k] = "stale"
			}
			ctx.Env["CLAUDE_CONFIG_DIR"] = "/shadow"
			if _, err := Prepare(ctx, claude{}, Launch{}); err != nil {
				t.Fatal(err)
			}
			if got, ok := ctx.Env["CLAUDE_CONFIG_DIR"]; ok {
				t.Errorf("CLAUDE_CONFIG_DIR = %q, want unset", got)
			}
			if got, ok := ctx.Env["ANTHROPIC_BASE_URL"]; got != m.Gateway.URL || ok != (m.Gateway.URL != "") {
				t.Errorf("ANTHROPIC_BASE_URL = %q (%v)", got, ok)
			}
			for _, k := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_MODEL"} {
				if _, ok := ctx.Env[k]; ok {
					t.Errorf("%s not unset", k)
				}
			}
			if got, want := ctx.Env["REVIEW_AUTHOR_MODEL"], ClaudeModel(m); got != want {
				t.Errorf("REVIEW_AUTHOR_MODEL = %q, want %q", got, want)
			}
		})
	}
}

func TestClaudeArgv(t *testing.T) {
	ctx := fixture(t, gateway())
	bin := filepath.Join(ctx.Cwd, "bin", "claude")
	mcp := `{"mcpServers":{"memory":{"alwaysLoad":true,"args":["memory","mcp"],"command":"` +
		filepath.Join(ctx.State, "bin", "paddock") + `","env":{"HARNESS_STATE":"` + ctx.State + `"},"type":"stdio"}}}`
	run := func(l Launch) []string {
		t.Helper()
		p, err := Prepare(ctx, claude{}, l)
		if err != nil {
			t.Fatal(err)
		}
		return p.Argv
	}
	if got, want := run(Launch{Args: []string{"hello"}}), []string{bin, "--dangerously-skip-permissions", "--mcp-config", mcp, "hello"}; !slices.Equal(got, want) {
		t.Errorf("argv = %v, want %v", got, want)
	}
	if got, want := run(Launch{Model: "review", Args: []string{"--dangerously-skip-permissions", "x"}}),
		[]string{bin, "--model", "rev", "--mcp-config", mcp, "--dangerously-skip-permissions", "x"}; !slices.Equal(got, want) {
		t.Errorf("argv = %v, want %v", got, want)
	}
	if got, want := run(Launch{Model: "literal-id"}), []string{bin, "--model", "literal-id", "--dangerously-skip-permissions", "--mcp-config", mcp}; !slices.Equal(got, want) {
		t.Errorf("argv = %v, want %v", got, want)
	}
	if got, want := run(Launch{Mode: Prompted}), []string{bin, "--permission-mode", "auto", "--mcp-config", mcp}; !slices.Equal(got, want) {
		t.Errorf("argv = %v, want %v", got, want)
	}
	if got, want := run(Launch{Mode: Prompted, Args: []string{"mcp", "list"}}), []string{bin, "--permission-mode", "auto", "mcp", "list"}; !slices.Equal(got, want) {
		t.Errorf("a subcommand: argv = %v, want %v", got, want)
	}
	if g := ctx.Env["CLAUDE_COWORK_MEMORY_GUIDELINES"]; !strings.Contains(g, "`"+filepath.Join(ctx.Sys.Home, ".claude", "projects")) ||
		!strings.Contains(g, "mcp__memory__search") {
		t.Errorf("memory guidelines = %q", g)
	}
}
