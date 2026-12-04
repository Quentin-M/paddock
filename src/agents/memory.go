package agents

// How each agent reaches paddock's memory: the same MCP server for its tools, a hook on every
// prompt for recall, and a resume that brings a pruned session back from the archive first.
//
//	          tools (MCP)               recall                    resume
//	claude    --mcp-config, alwaysLoad  UserPromptSubmit hook     --resume ID, --continue
//	codex     mcp_servers, not deferred UserPromptSubmit hook     resume ID
//	omp       agent/mcp.json            before_agent_start ext.   --resume ID

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Quentin-M/paddock/memory"
)

// memoryServer is the MCP server entry, the same in every agent's config. The state dir is passed
// explicitly: codex starts MCP servers with a scrubbed environment.
func memoryServer(ctx *Ctx) map[string]any {
	return map[string]any{"type": "stdio", "command": ctx.Self(), "args": []string{"memory", "mcp"},
		"env": map[string]string{"HARNESS_STATE": ctx.State}}
}

// sessionID is a session id or id prefix a resume names; anything else is the agent's to resolve.
var sessionID = regexp.MustCompile(`^[0-9a-fA-F][0-9a-fA-F-]{6,35}$`)

// revive restores harness's archived session id when no transcript of it is on disk. glob finds
// the transcript on disk, relative to the state dir.
func revive(ctx *Ctx, harness, id, glob string) {
	if !sessionID.MatchString(id) {
		return
	}
	if m, _ := filepath.Glob(filepath.Join(ctx.State, glob)); len(m) > 0 {
		return
	}
	c, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	sid, paths, err := memory.Revive(c, ctx.State, harness, id)
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, "paddock:", err)
	case sid != "":
		fmt.Fprintf(os.Stderr, "paddock: %s session %s back from the archive (%d files)\n", harness, sid, len(paths))
	}
}

// resumeArg finds the session a --resume or -r names, and whether --continue or -c asks for the
// latest one. A flag's value may follow it or be joined with =.
func resumeArg(args []string) (id string, cont bool) {
	for i, a := range args {
		switch {
		case a == "--":
			return id, cont
		case (a == "--resume" || a == "-r") && i+1 < len(args):
			id = args[i+1]
		case strings.HasPrefix(a, "--resume="):
			id = strings.TrimPrefix(a, "--resume=")
		case a == "--continue" || a == "-c":
			cont = true
		}
	}
	return id, cont
}

// claudeSubcommands take no session flags; the MCP config would only get in their way.
var claudeSubcommands = []string{"mcp", "plugin", "plugins", "doctor", "update", "upgrade", "install", "config",
	"setup-token", "migrate-installer", "auth", "login", "logout"}

func (claude) Args(ctx *Ctx, args []string) ([]string, error) {
	if len(args) > 0 && slices.Contains(claudeSubcommands, args[0]) {
		return args, nil
	}
	id, cont := resumeArg(args)
	switch {
	case id != "":
		revive(ctx, "claude", id, filepath.Join("claude", "projects", "*", strings.ToLower(id)+"*.jsonl"))
	case cont:
		// claude continues the newest transcript in the launch dir's project dir.
		dir := filepath.Join("claude", "projects", memory.Key(ctx.Cwd))
		newest := time.Time{}
		if m, _ := filepath.Glob(filepath.Join(ctx.State, dir, "*.jsonl")); len(m) > 0 {
			for _, p := range m {
				if st, err := os.Stat(p); err == nil && st.ModTime().After(newest) {
					newest = st.ModTime()
				}
			}
		}
		c, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if sid, err := memory.ReviveNewest(c, ctx.State, "claude", dir, newest); err != nil {
			fmt.Fprintln(os.Stderr, "paddock:", err)
		} else if sid != "" {
			fmt.Fprintf(os.Stderr, "paddock: claude session %s back from the archive\n", sid)
		}
	}
	cfg, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"memory": claudeMemoryServer(ctx)}})
	if err != nil {
		return nil, err
	}
	return append([]string{"--mcp-config", string(cfg)}, args...), nil
}

// claudeMemoryServer loads its tools up front: tool search would hide them behind a lookup the
// model makes only when it already thinks of memory.
func claudeMemoryServer(ctx *Ctx) map[string]any {
	s := memoryServer(ctx)
	s["alwaysLoad"] = true
	return s
}

// codexResume finds the session `codex resume ID` or `codex fork ID` names.
func codexResume(args []string) string {
	for i, a := range args {
		if a == "--" {
			return ""
		}
		if a == "resume" || a == "fork" {
			for _, b := range args[i+1:] {
				if !strings.HasPrefix(b, "-") {
					return b
				}
			}
			return ""
		}
	}
	return ""
}
