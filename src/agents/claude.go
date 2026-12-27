package agents

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/fsx"
	"github.com/Quentin-M/paddock/memory"
)

// claude is Claude Code, its config rendered into ~/.claude.
type claude struct{ Base }

func init() { Register(claude{}) }

func (claude) Spec() Spec {
	return Spec{
		Name: "claude", Flags: []string{"--claude"}, Bin: "claude", ModelFlag: "--model",
		Modes: map[Mode][]string{
			Sandboxed: {"--dangerously-skip-permissions"},
			Prompted:  {"--permission-mode", "auto"},
		},
		// Plugin code and the lists that point at it; plugins/data, each plugin's own state, stays writable.
		Protected: []string{"settings.json", "settings.local.json", "CLAUDE.md", "~/.claude.json",
			"agents", "commands", "skills", "hooks", "output-styles", "plugins/cache", "plugins/marketplaces",
			"plugins/store", "plugins/installed_plugins.json", "plugins/known_marketplaces.json"},
		Hosts: []string{"api.anthropic.com", "claude.ai", "platform.claude.com", "console.anthropic.com"},
		// Sessions outside bind in /tmp/cc-socks; inside, claude prefers $XDG_RUNTIME_DIR/cc-socks.
		Sockets: []string{"/tmp/cc-socks", "$XDG_RUNTIME_DIR/cc-socks"},
	}
}

type claudeSettings struct {
	Model        string              `json:"model"`
	OutputStyle  string              `json:"outputStyle"`
	TUI          string              `json:"tui"`
	SkipPrompt   bool                `json:"skipDangerousModePermissionPrompt"`
	AutoMemory   bool                `json:"autoMemoryEnabled"`
	AutoDream    bool                `json:"autoDreamEnabled"`  // paddock's archive and index replace it
	Cleanup      int                 `json:"cleanupPeriodDays"` // claude deletes older transcripts
	Permissions  map[string][]string `json:"permissions"`
	Attribution  attribution         `json:"attribution"` // empty strings drop the Co-Authored-By and PR footer
	Hooks        orderedHooks        `json:"hooks"`
	APIKeyHelper string              `json:"apiKeyHelper,omitempty"`
	IdleCompact  bool                `json:"idleCompaction"`
	Env          map[string]string   `json:"env"`
}

type attribution struct {
	Commit string `json:"commit"`
	PR     string `json:"pr"`
}

// IdleCompactMinTokens matches omp's compaction.idleThresholdTokens; claude's default is 200K.
const IdleCompactMinTokens = "100000"

// AutoCompactWindow puts claude's compaction near 417K (window minus its 33K margin), next to omp's
// compaction.thresholdTokens. Opus loses multi-hop accuracy past ~256K while retrieval holds to
// ~900K, and a 1M window compacts at ~967K with no room left for the summary.
const AutoCompactWindow = "450000"

// claudeEnv keeps idle gaps under an hour on cache reads, compacts well before the 1M edge, defers
// MCP tool schemas, and runs subagents on the fast role. Explore and background tasks use the haiku
// alias, which the gateway lacks.
func claudeEnv(m *config.Models) map[string]string {
	fast := m.RoleModel("claude", "fast")
	return map[string]string{
		"CLAUDE_CODE_IDLE_COMPACT_MIN_TOKENS": IdleCompactMinTokens,
		"CLAUDE_CODE_AUTO_COMPACT_WINDOW":     AutoCompactWindow,
		"ENABLE_PROMPT_CACHING_1H":            "1",
		"ENABLE_TOOL_SEARCH":                  "true",
		"CLAUDE_CODE_SUBAGENT_MODEL":          fast,
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":       fast,
	}
}

func (claude) Home(ctx *Ctx) string { return filepath.Join(ctx.Sys.Home, ".claude") }

func (c claude) Sync(ctx *Ctx) error {
	d := c.Home(ctx)
	m := ctx.Models
	// herdr start/end keep the pane's session for `paddock herdr resume` after a reboot.
	self := fsx.ShellQuote(ctx.Self())
	herdr := self + " herdr "
	s := claudeSettings{
		Model:        ClaudeModel(m),
		OutputStyle:  ctx.Layers.StyleName(),
		TUI:          "fullscreen",
		SkipPrompt:   true,
		AutoMemory:   true,
		Cleanup:      claudeCleanup(ctx.State),
		APIKeyHelper: m.Gateway.KeyCmd,
		Permissions: map[string][]string{"allow": {
			"Bash(git push --force-with-lease *)", "Bash(git push --force-with-lease=*)"}},
		Hooks: orderedHooks{
			// claude loads MEMORY.md itself: the opening adds the project's latest sessions.
			{"SessionStart", []HookGroup{{Hooks: []Hook{{Type: "command", Command: herdr + "start", Timeout: 10},
				{Type: "command", Command: self + " memory context --no-index", Timeout: 10}}},
				{Matcher: "compact", Hooks: []Hook{{Type: "command", Command: self + " handoff restore", Timeout: 10}}}}},
			{"UserPromptSubmit", []HookGroup{{Hooks: []Hook{{Type: "command", Command: self + " memory recall", Timeout: 10},
				{Type: "command", Command: self + " warm prompt", Timeout: 10}}}}},
			{"PostToolUse", []HookGroup{{Hooks: []Hook{{Type: "command", Command: self + " handoff tool", Timeout: 10}, queensPush(self)}}}},
			// warm keeps an idle session's prompt cache warm, then compacts it; omp does both itself.
			{"Stop", []HookGroup{{Hooks: []Hook{{Type: "command", Command: self + " warm stop", Timeout: 10}, queensPush(self)}}}},
			{"SessionEnd", []HookGroup{{Hooks: []Hook{{Type: "command", Command: herdr + "end", Timeout: 10},
				{Type: "command", Command: self + " warm end", Timeout: 10}}}}},
		},
		IdleCompact: true,
		Env:         claudeEnv(m),
	}
	if err := writeSettings(filepath.Join(d, "settings.json"), s, ctx.Self()); err != nil {
		return err
	}
	if err := fsx.Write(filepath.Join(d, "CLAUDE.md"), []byte(ctx.Layers.Instructions(m, "claude", true))); err != nil {
		return err
	}
	if err := fsx.Write(filepath.Join(d, "output-styles", ctx.Layers.StyleName()+".md"), []byte(ctx.Layers.Style())); err != nil {
		return err
	}
	if err := ctx.Layers.LinkSkills(filepath.Join(d, "skills")); err != nil {
		return err
	}
	return nil
}

// cacheWarmerPlugin is the external plugin `paddock warm` replaces.
const cacheWarmerPlugin = "cc-cache-warmer@cc-cache-warmer"

// writeSettings sets the launcher's keys over the existing settings.json, so keys claude and other
// tools write (enabledPlugins, herdr's hook, autoMode) survive a relaunch. hooks keeps every group
// that does not run a paddock binary and appends paddock's; env and permissions.allow are unions
// with paddock's values winning. Every other launcher key replaces its value whole.
func writeSettings(path string, s claudeSettings, self string) error {
	have, err := fsx.ReadJSON(path)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	ours, err := fsx.ParseJSON(raw)
	if err != nil {
		return err
	}
	for _, k := range fsx.Keys(ours) {
		v := ours[k]
		switch k {
		case "hooks":
			v = mergeHooks(have[k], v.(map[string]any), self)
		case "env":
			v = fsx.Merge(asMap(have[k]), v.(map[string]any))
		case "permissions":
			v = mergePermissions(asMap(have[k]), v.(map[string]any))
		}
		fsx.Put(have, k, v)
	}
	if s.APIKeyHelper == "" {
		delete(have, "apiKeyHelper") // a gateway helper left from a previous launch would hijack auth
	}
	// The external warmer plugin did what `paddock warm` does; both would ping every session.
	if plugins, ok := have["enabledPlugins"].(map[string]any); ok {
		if _, ok := plugins[cacheWarmerPlugin]; ok {
			fsx.Put(plugins, cacheWarmerPlugin, false)
		}
	}
	return fsx.Write(path, fsx.DumpJSON(have))
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return fsx.OMap()
}

// mergeHooks keeps the existing groups none of whose hooks run a paddock binary, then adds ours per
// event. A paddock built at another path (a worktree, a test state dir) owns its groups too: kept,
// they would call a binary that may be gone on every session.
func mergeHooks(have any, ours map[string]any, self string) map[string]any {
	out := fsx.OMap()
	prev := asMap(have)
	add := func(event string, groups []any) {
		cur, _ := out[event].([]any)
		fsx.Put(out, event, append(cur, groups...))
	}
	bin := filepath.Base(self)
	for _, event := range fsx.Keys(prev) {
		groups, _ := prev[event].([]any)
		var kept []any
		for _, g := range groups {
			if !runsBinary(g, bin) {
				kept = append(kept, g)
			}
		}
		if len(kept) > 0 {
			add(event, kept)
		}
	}
	for _, event := range fsx.Keys(ours) {
		groups, _ := ours[event].([]any)
		add(event, groups)
	}
	return out
}

// runsBinary reports whether a hook in group starts with an executable named bin.
func runsBinary(group any, bin string) bool {
	hooks, _ := asMap(group)["hooks"].([]any)
	for _, h := range hooks {
		cmd, _ := asMap(h)["command"].(string)
		var exe string
		if rest, ok := strings.CutPrefix(cmd, "'"); ok {
			exe, _, _ = strings.Cut(rest, "'")
		} else {
			exe, _, _ = strings.Cut(cmd, " ")
		}
		if filepath.Base(exe) == bin {
			return true
		}
	}
	return false
}

// mergePermissions adds our allow rules to the existing ones, keeping every other key.
func mergePermissions(have, ours map[string]any) map[string]any {
	out := fsx.Merge(have, fsx.OMap())
	allow, _ := have["allow"].([]any)
	for _, r := range ours["allow"].([]any) {
		if !slices.Contains(allow, r) {
			allow = append(allow, r)
		}
	}
	fsx.Put(out, "allow", allow)
	return out
}

// claudeCleanup is how long claude keeps transcripts: its default of 30 days once the archive holds
// every one, a year until then.
func claudeCleanup(state string) int {
	if memory.Archived(state) {
		return 30
	}
	return 365
}

// claudeMemory replaces the auto memory section of claude's system prompt: claude keeps writing
// memory files on its own, and learns that every past session is searchable.
func claudeMemory(dir string) string {
	return "\n\nYou have a persistent memory directory at `" + dir + "`. Every agent (Claude, omp) and every " +
		"worktree of this project shares it, and its MEMORY.md index is loaded into this conversation. Save, update and " +
		"delete memories there on your own, as the Memory rule in your instructions describes: when the user asks you " +
		"to remember something, corrects you or states a preference, and when you learn something that cost real effort.\n\n" +
		"Every past session of every agent is searchable too, word for word. Before you answer about past work (what " +
		"was decided, tried, measured, said or preferred, and when), search it with mcp__memory__search and read the " +
		"turns around a hit with mcp__memory__read. A memory file is a short lead naming the session it came from " +
		"(originSessionId): confirm specifics there before you rely on them. Leads also arrive with a prompt inside " +
		"<memory-recall>."
}

func (claude) Env(ctx *Ctx) error {
	ctx.Env.Unset("CLAUDE_CONFIG_DIR") // an inherited one would shadow ~/.claude
	ctx.Env.Set("CLAUDE_COWORK_MEMORY_GUIDELINES", claudeMemory(memory.Dir(ctx.State, ctx.Cwd)))
	for _, k := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_MODEL"} {
		ctx.Env.Unset(k)
	}
	if m := ClaudeModel(ctx.Models); m != "" {
		ctx.Env.Set("REVIEW_AUTHOR_MODEL", m)
	} else {
		ctx.Env.Unset("REVIEW_AUTHOR_MODEL")
	}
	return nil
}

// ClaudeModel is the default model id, with "[1m]" for an anthropic model of 1M context or more.
func ClaudeModel(m *config.Models) string {
	id := m.RoleModel("claude", "default")
	attrs := m.Attrs(id)
	if api, _ := attrs["api"].(string); api == "anthropic" && num(attrs["context"]) >= 1_000_000 {
		return id + "[1m]"
	}
	return id
}

type event struct {
	name   string
	groups []HookGroup
}

// orderedHooks keeps events in insertion order in settings.json.
type orderedHooks []event

func (o orderedHooks) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, e := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, _ := json.Marshal(e.name)
		v, err := json.Marshal(e.groups)
		if err != nil {
			return nil, err
		}
		buf.Write(k)
		buf.WriteByte(':')
		buf.Write(v)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// Hook is one command hook, in claude settings.json.
type Hook struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
	Async   bool   `json:"async,omitempty"`
	// AsyncRewake runs the hook in the background; exit 2 shows its stderr to the model, waking an idle session.
	AsyncRewake bool `json:"asyncRewake,omitempty"`
}

// queensPush waits for the peer messages of a session attached to a hub, and exits at once in any
// other. It runs after each tool and turn because one wake ends it.
func queensPush(self string) Hook {
	return Hook{Type: "command", Command: self + " swarm push --hook", Timeout: 86400, AsyncRewake: true}
}

// HookGroup is a matcher plus its hooks.
type HookGroup struct {
	Matcher string `json:"matcher,omitempty"`
	Hooks   []Hook `json:"hooks"`
}

func num(v any) float64 {
	switch x := v.(type) {
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case uint64:
		return float64(x)
	case float64:
		return x
	}
	return 0
}

// claudeLocalMarketplaces are the marketplaces Claude installs plugins from straight out of a
// local directory: a plugin there runs its MCP servers and hooks from that directory.
func claudeLocalMarketplaces(configDir string) []string {
	var known map[string]struct {
		Source          struct{ Source string } `json:"source"`
		InstallLocation string                  `json:"installLocation"`
	}
	b, err := os.ReadFile(filepath.Join(configDir, "plugins", "known_marketplaces.json"))
	if err != nil || json.Unmarshal(b, &known) != nil {
		return nil
	}
	var dirs []string
	for _, m := range known {
		if m.Source.Source == "directory" && filepath.IsAbs(m.InstallLocation) {
			dirs = append(dirs, filepath.Clean(m.InstallLocation))
		}
	}
	slices.Sort(dirs)
	return dirs
}
