// Package codex renders CODEX_HOME and launches codex.
package agents

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/Quentin-M/paddock/fsx"
)

// codex is OpenAI's Codex CLI, its CODEX_HOME rendered under the state dir.
type codex struct{}

func init() { Register(codex{}) }

func (codex) Spec() Spec {
	return Spec{
		Name: "codex", Flags: []string{"--codex"}, Bin: "codex", ModelFlag: "--model",
		// The sandbox already holds codex: its own would nest and fail.
		Modes: map[Mode][]string{Sandboxed: {"--dangerously-bypass-approvals-and-sandbox"}},
		Home:  "codex", Env: []string{"CODEX_HOME"},
		// config.toml holds hooks and the key command, hooks.json herdr's hooks.
		Protected: []string{"config.toml", "hooks.json", "AGENTS.md", "skills", "herdr-agent-state.sh"},
		Hosts:     []string{"chatgpt.com", "auth.openai.com", "api.openai.com"},
	}
}

type codexConfig struct {
	Model           string                    `toml:"model"`
	ReasoningEffort string                    `toml:"model_reasoning_effort"`
	ModelProvider   string                    `toml:"model_provider,omitempty"`
	ModelProviders  map[string]map[string]any `toml:"model_providers,omitempty"`
	Projects        any                       `toml:"projects,omitempty"`
	TUI             any                       `toml:"tui,omitempty"`
	Features        map[string]any            `toml:"features"`
	MCPServers      map[string]any            `toml:"mcp_servers,omitempty"`
	Hooks           map[string]any            `toml:"hooks,omitempty"`
}

func (codex) Sync(ctx *Ctx) error {
	d := filepath.Join(ctx.State, "codex")
	m := ctx.Models
	old := map[string]any{}
	if b, err := os.ReadFile(filepath.Join(d, "config.toml")); err == nil {
		if err := toml.Unmarshal(b, &old); err != nil {
			return fmt.Errorf("codex/config.toml: %w", err)
		}
	}
	cfg := codexConfig{Model: m.Resolve("codex", "default"), ReasoningEffort: "high"}
	if u := m.OpenAIURL(); u != "" {
		pid := m.Provider()
		prov := map[string]any{"name": pid, "base_url": u, "wire_api": "responses"}
		if kc := m.Gateway.KeyCmd; kc != "" {
			prov["auth"] = map[string]any{"command": kc, "refresh_interval_ms": 86400000}
		}
		cfg.ModelProvider = pid
		cfg.ModelProviders = map[string]map[string]any{pid: prov}
	}
	// codex and herdr write project trust and hook trust here; keep them across regenerations
	cfg.Projects, cfg.TUI = old["projects"], old["tui"]
	cfg.Features, _ = old["features"].(map[string]any)
	if cfg.Features == nil {
		cfg.Features = map[string]any{}
	}
	cfg.Features["hooks"] = true
	cfg.Features["memories"] = false // paddock's archive and index are the memory
	cfg.MCPServers, _ = old["mcp_servers"].(map[string]any)
	if cfg.MCPServers == nil {
		cfg.MCPServers = map[string]any{}
	}
	// Deferred tools hide behind tool search; memory must be in the list from the first turn.
	srv := memoryServer(ctx)
	delete(srv, "type")
	srv["omit_tools_from"] = []string{"deferred"}
	cfg.MCPServers["memory"] = srv
	mem, recall := memoryHook(ctx), recallHook(ctx)
	hooks := map[string]any{"SessionStart": []HookGroup{{Hooks: []Hook{mem}}},
		"UserPromptSubmit": []HookGroup{{Hooks: []Hook{recall}}}}
	st := map[string]any{}
	if oh, ok := old["hooks"].(map[string]any); ok {
		if o, ok := oh["state"].(map[string]any); ok {
			st = o
		}
	}
	// harness installs these hooks itself; recording their trust keeps fresh codex sessions off codex's
	// startup hook-review prompt, which blocks an unattended session
	owned, err := ownedHooks(d, map[string]Hook{"SessionStart": mem, "UserPromptSubmit": recall})
	if err != nil {
		return err
	}
	for k, h := range owned {
		s, _ := st[k].(map[string]any)
		if s == nil {
			s = map[string]any{}
		}
		s["trusted_hash"] = h
		st[k] = s
	}
	hooks["state"] = st
	cfg.Hooks = hooks
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return err
	}
	if err := fsx.Write(filepath.Join(d, "config.toml"), buf.Bytes()); err != nil {
		return err
	}
	if err := fsx.Write(filepath.Join(d, "AGENTS.md"), []byte(ctx.Layers.Instructions(m, "codex"))); err != nil {
		return err
	}
	return ctx.Layers.LinkSkills(filepath.Join(d, "skills"))
}

func (codex) Env(ctx *Ctx) error {
	ctx.Env.Set("CODEX_HOME", filepath.Join(ctx.State, "codex"))
	if m := ctx.Models.RoleModel("codex", "default"); m != "" {
		ctx.Env.Set("REVIEW_AUTHOR_MODEL", m)
	}
	return herdrInstall(ctx, "codex", "codex/herdr-agent-state.sh")
}

func (codex) Args(ctx *Ctx, args []string) ([]string, error) {
	if id := codexResume(args); id != "" {
		revive(ctx, "codex", id, filepath.Join("codex", "sessions", "*", "*", "*", "rollout-*"+strings.ToLower(id)+"*.jsonl"))
	}
	return args, nil
}

// herdrInstall installs herdr's agent-state hooks into the state dir instead of $HOME. file is the
// hook path herdr writes, relative to the state dir.
func herdrInstall(ctx *Ctx, agent, file string) error {
	if ctx.Env["HERDR_ENV"] != "1" {
		return nil
	}
	herdr := ctx.Sys.Which("herdr")
	if herdr == "" || exists(filepath.Join(ctx.State, file)) {
		return nil
	}
	if err := os.MkdirAll(filepath.Join(ctx.State, agent), 0o755); err != nil {
		return err
	}
	cmd := exec.Command(herdr, "integration", "install", agent)
	cmd.Env = ctx.Env.Environ()
	_ = cmd.Run() // best effort: herdr's agent state is cosmetic
	return nil
}

var eventKeys = map[string]string{
	"PreToolUse": "pre_tool_use", "PermissionRequest": "permission_request", "PostToolUse": "post_tool_use",
	"PreCompact": "pre_compact", "PostCompact": "post_compact", "SessionStart": "session_start",
	"SessionEnd": "session_end", "UserPromptSubmit": "user_prompt_submit", "SubagentStart": "subagent_start",
	"SubagentStop": "subagent_stop", "Stop": "stop", "Interrupt": "interrupt",
}

// memoryHook injects the project's memory index and latest sessions at session start.
func memoryHook(ctx *Ctx) Hook {
	return Hook{Type: "command", Command: fsx.ShellQuote(ctx.Self()) + " memory context", Timeout: 10}
}

// recallHook adds past turns and memory matching each prompt.
func recallHook(ctx *Ctx) Hook {
	return Hook{Type: "command", Command: fsx.ShellQuote(ctx.Self()) + " memory recall", Timeout: 10}
}

// ownedHooks maps codex hook-state keys to trust hashes for the memory hooks paddock writes as the
// only hook of their event in config.toml, and the herdr hooks in hooks.json that run paddock's
// own herdr script. Any other hook stays for a human to review.
func ownedHooks(d string, memory map[string]Hook) (map[string]string, error) {
	out := map[string]string{}
	add := func(src, event string, gi, hi int, h Hook) {
		if ev, ok := eventKeys[event]; ok {
			out[fmt.Sprintf("%s:%s:%d:%d", filepath.Join(d, src), ev, gi, hi)] = hookHash(ev, h)
		}
	}
	for event, h := range memory {
		add("config.toml", event, 0, 0, h)
	}
	b, err := os.ReadFile(filepath.Join(d, "hooks.json"))
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	} else if err != nil {
		return nil, err
	}
	var hf struct {
		Hooks map[string][]HookGroup `json:"hooks"`
	}
	if err := json.Unmarshal(b, &hf); err != nil {
		return nil, fmt.Errorf("codex/hooks.json: %w", err)
	}
	herdr := "bash '" + filepath.Join(d, "herdr-agent-state.sh") + "' "
	for event, groups := range hf.Hooks {
		for gi, grp := range groups {
			for hi, h := range grp.Hooks {
				if grp.Matcher == "" && h.Type == "command" && strings.HasPrefix(h.Command, herdr) {
					add("hooks.json", event, gi, hi, h)
				}
			}
		}
	}
	return out, nil
}

// hookHash reproduces codex's trust identity (hooks discovery.rs hook_hash): sha256 of key-sorted JSON
// for the event label plus the normalized handler, timeouts clamped as codex clamps them.
func hookHash(event string, h Hook) string {
	t := h.Timeout
	switch {
	case event == "interrupt" || event == "session_end":
		t = min(max(t, 1), 3)
		if h.Timeout == 0 {
			t = 1
		}
	case t == 0:
		t = 600
	}
	id := map[string]any{"event_name": event, "hooks": []map[string]any{
		{"type": h.Type, "command": h.Command, "timeout": t, "async": h.Async},
	}}
	b, _ := json.Marshal(id) // map keys marshal sorted
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}
