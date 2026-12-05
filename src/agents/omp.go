// Package omp renders oh-my-pi config into $HARNESS_STATE/omp and launches omp.
package agents

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/fsx"
)

// omp is oh-my-pi, its agent dir rendered under the state dir.
type omp struct{}

func init() { Register(omp{}) }

func (omp) Spec() Spec {
	return Spec{
		Name: "omp", Flags: []string{"--omp"}, Bin: "omp", ModelFlag: "--model",
		Modes: map[Mode][]string{Sandboxed: {"--approval-mode=yolo"}},
		Judge: func(extension string) []string { return []string{"-e", extension} },
		Home:  "omp", Env: []string{"PI_CODING_AGENT_DIR", "PI_CONFIG_DIR", "PI_FORCE_IMAGE_PROTOCOL", "PI_NATIVES_DIR"},
		// models.yml holds the key command, config.yml the extensions omp loads, natives the
		// native addon every omp loads at start.
		Protected: []string{"agent/config.yml", "agent/models.yml", "agent/AGENTS.md", "agent/APPEND_SYSTEM.md",
			"agent/WATCHDOG.yml", "agent/extensions", "agent/skills", "natives"},
		// An earlier merge of the two session stores left these as links to bare omp's; Sync
		// never makes them, but a sandboxed omp must persist sessions where they lead.
		Shared: []string{"agent/sessions", "agent/blobs"},
		Hosts: []string{"api.anthropic.com", "claude.ai", "platform.claude.com", "console.anthropic.com",
			"chatgpt.com", "auth.openai.com", "api.openai.com",
			// web_search without a key: five public engines at once, then Exa's and Parallel's free tiers.
			"www.startpage.com", "www.google.com", "html.duckduckgo.com", "www.ecosia.org", "www.mojeek.de",
			"mcp.exa.ai", "search.parallel.ai"},
	}
}

// OmpRoles maps omp modelRoles keys to models.yaml roles.
var OmpRoles = [][2]string{
	{"default", "default"}, {"smol", "smol"}, {"slow", "slow"}, {"plan", "default"}, {"task", "fast"},
	{"advisor", "advisor"}, {"vision", "vision"}, {"commit", "smol"}, {"tiny", "tiny"},
	{"memory", "tiny"}, {"judge", "tiny"}, {"review", "review"}, {"fast", "fast"},
}

// ompAPI maps a models.yaml api to omp's provider api.
var ompAPI = map[string]string{"anthropic": "anthropic-messages", "openai": "openai-responses"}

var ompModelKeys = map[string]string{"name": "name", "context": "contextWindow", "max_tokens": "maxTokens",
	"reasoning": "reasoning", "input": "input", "cost": "cost", "prompt_cache": "promptCache", "compat": "compat"}

// OmpAgentDir is omp's PI_CODING_AGENT_DIR under the state dir.
func OmpAgentDir(state string) string { return filepath.Join(state, "omp", "agent") }

// ompStyle is the output style without frontmatter, left-trimmed (omp APPEND_SYSTEM.md).
func ompStyle(ctx *Ctx) string {
	return strings.TrimLeftFunc(ctx.Layers.StyleBody(), unicode.IsSpace)
}

// Providers is omp's models.yml providers map for the gateway; empty without one.
func Providers(m *config.Models) map[string]any {
	if m.OpenAIURL() == "" {
		return fsx.OMap()
	}
	key := any("not-required")
	if m.Gateway.KeyCmd != "" {
		key = "!" + pinnedKeyCmd(m.Gateway)
	}
	prov := fsx.OMap("baseUrl", m.OpenAIURL(), "apiKey", key, "api", ompAPIName(ompStr(m.Raw["api"], "openai")))
	if b, _ := m.Raw["disable_strict_tools"].(bool); b {
		prov["disableStrictTools"] = true
	}
	models := []any{}
	for _, ms := range m.Models() {
		kv := []any{"id", ms.ID}
		if a, ok := ms.Attrs["api"]; ok {
			kv = append(kv, "api", ompAPIName(fmt.Sprint(a)))
		}
		for _, k := range fsx.Keys(ms.Attrs) {
			if to, ok := ompModelKeys[k]; ok {
				kv = append(kv, to, ms.Attrs[k])
			}
		}
		models = append(models, fsx.OMap(kv...))
	}
	prov["models"] = models
	return fsx.OMap(m.Provider(), prov)
}

// pinnedKeyCmd runs the key helper with the gateway pair baseUrl was built from, whatever env
// the omp reading models.yml was started with.
func pinnedKeyCmd(g config.Gateway) string {
	base := "ANTHROPIC_BASE_URL=" + fsx.ShellQuote(g.URL)
	if mint, ok := g.Env["LITELLM_URL"]; ok {
		return "/usr/bin/env " + base + " LITELLM_URL=" + fsx.ShellQuote(mint) + " " + g.KeyCmd
	}
	return "/usr/bin/env -u LITELLM_URL " + base + " " + g.KeyCmd
}

func (omp) Sync(ctx *Ctx) error {
	d := OmpAgentDir(ctx.State)
	var keys []string
	roles := map[string]string{}
	add := func(k, r string) {
		if _, ok := roles[k]; !ok {
			keys = append(keys, k)
		}
		roles[k] = r
	}
	for _, r := range ctx.Models.RoleNames() {
		add(r, r)
	}
	for _, kr := range OmpRoles {
		add(kr[0], kr[1])
	}
	var kv []any
	for _, k := range keys {
		kv = append(kv, k, ctx.Models.Resolve("omp", roles[k]))
	}
	base, err := fsx.ReadYAML(ctx.Layers.File("omp.yml"))
	if err != nil {
		return err
	}
	have, err := readOmpConfig(filepath.Join(d, "config.yml"))
	if err != nil {
		return err
	}
	// omp's /settings and `omp config set` write here; keep those edits across relaunches.
	// config/omp.yml only seeds defaults, the harness-owned keys below always win.
	// paddock's archive and index are the memory: omp's own memory and Sharpshooter's decision
	// files would be a second store nobody searches.
	cfg := fsx.Merge(fsx.Merge(base, have), fsx.OMap("skills", fsx.OMap("enableAgentsUser", false),
		"memory", fsx.OMap("backend", "off"), "sharpshooter", fsx.OMap("enabled", false)))
	// models.yaml owns the roles: replace them whole so a role the harness dropped doesn't linger.
	fsx.Put(cfg, "modelRoles", fsx.OMap(kv...))
	files := []struct {
		name string
		data []byte
	}{
		{"config.yml", fsx.DumpYAML(cfg)},
		{"models.yml", fsx.DumpYAML(fsx.OMap("providers", Providers(ctx.Models)))},
		{"AGENTS.md", []byte(ctx.Layers.Instructions(ctx.Models, "omp"))},
		{"APPEND_SYSTEM.md", []byte(ompStyle(ctx))},
	}
	mcp, err := ompMCP(ctx, filepath.Join(d, "mcp.json"))
	if err != nil {
		return err
	}
	files = append(files, struct {
		name string
		data []byte
	}{"mcp.json", mcp}, struct {
		name string
		data []byte
	}{ompMemoryExt, ompMemoryExtension(ctx)})
	for _, f := range files {
		if err := fsx.Write(filepath.Join(d, f.name), f.data); err != nil {
			return err
		}
	}
	if err := seed(filepath.Join(d, "WATCHDOG.yml"), WatchdogSeed); err != nil {
		return err
	}
	if err := ctx.Layers.LinkSkills(filepath.Join(d, "skills")); err != nil {
		return err
	}
	return unpackNatives(ctx)
}

func ompNatives(state string) string { return filepath.Join(state, "omp", "natives") }

// unpackNatives has a host omp unpack its native addon when the binary is newer than every
// unpacked one. Inside a sandbox the natives dir is read-only, so a planted addon can never run
// in a host omp. omp loads the addon lazily and --help or --version never does, so it runs the
// cheapest real subcommand: its built-in shell, doing nothing.
func unpackNatives(ctx *Ctx) error {
	bin := ctx.Sys.FindBin("omp")
	if bin == "" {
		return nil
	}
	st, err := os.Stat(bin)
	if err != nil {
		return err
	}
	dir := ompNatives(ctx.State)
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if info, err := e.Info(); err == nil && e.IsDir() && !info.ModTime().Before(st.ModTime()) {
			return nil
		}
	}
	env := ctx.Env.Clone()
	env.Set("PI_NATIVES_DIR", dir)
	cmd := exec.Command(bin, "bash", "-c", "true")
	cmd.Env = env.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("unpack natives: %s bash -c true: %w: %s", bin, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// WatchdogSeed is the first user-scope WATCHDOG.yml: one review per handoff on the advisor role.
// A scheduled mid-task review re-reads the transcript each time, so its cost grows with turns.
const WatchdogSeed = "advisors:\n  - name: Reviewer\n    reviewMode: agent-end\n"

// seed writes data to path unless the file exists: from then on omp's editor owns it.
func seed(path, data string) error {
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return fsx.Write(path, []byte(data))
}

// readOmpConfig parses an existing omp config.yml; a missing file is an empty map.
func readOmpConfig(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	m, err := fsx.ParseYAML(b)
	if err != nil {
		return nil, fmt.Errorf("omp/config.yml: %w", err)
	}
	return m, nil
}

func (omp) Env(ctx *Ctx) error {
	ctx.Env.Unset("OMP_PROFILE")
	ctx.Env.Unset("PI_PROFILE")
	ctx.Env.Set("PI_CODING_AGENT_DIR", OmpAgentDir(ctx.State))
	rel, err := filepath.Rel(ctx.Sys.Home, filepath.Join(ctx.State, "omp"))
	if err != nil {
		return err
	}
	ctx.Env.Set("PI_CONFIG_DIR", rel)
	ctx.Env.Set("PI_NATIVES_DIR", ompNatives(ctx.State))
	if m := ctx.Models.RoleModel("omp", "default"); m != "" {
		ctx.Env.Set("REVIEW_AUTHOR_MODEL", m)
	}
	if ctx.Env["HERDR_ENV"] == "1" || ctx.Env["TERM_PROGRAM"] == "herdr" {
		ctx.Env.SetDefault("PI_FORCE_IMAGE_PROTOCOL", "kitty")
	}
	return nil
}

func (omp) Args(ctx *Ctx, args []string) ([]string, error) {
	ompHerdr(ctx)
	if id, _ := resumeArg(args); id != "" {
		revive(ctx, "omp", id, filepath.Join("omp", "agent", "sessions", "*", "*_"+strings.ToLower(id)+"*.jsonl"))
	}
	return resumeBare(ctx, args)
}

//go:embed omp/paddock-memory.ts
var ompMemoryTS string

const ompMemoryExt = "extensions/paddock-memory.ts"

// ompMemoryExtension is the recall extension calling this state dir's paddock.
func ompMemoryExtension(ctx *Ctx) []byte {
	self, _ := json.Marshal(ctx.Self())
	return []byte(strings.Replace(ompMemoryTS, "__PADDOCK__", string(self), 1))
}

// ompMCP is agent/mcp.json with the memory server set: servers added through omp's /mcp stay.
func ompMCP(ctx *Ctx, path string) ([]byte, error) {
	have, err := fsx.ReadJSON(path)
	if err != nil {
		return nil, err
	}
	servers, _ := have["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	servers["memory"] = memoryServer(ctx)
	have["mcpServers"] = servers
	return fsx.DumpJSON(have), nil
}

// resumeBare points `--resume <id>` at the session file in bare omp's ~/.omp/agent when the
// harness store has no session with that id prefix: herdr restores and bare omp write there.
// An explicit --profile or --session-dir picks its own store, so those launches pass through.
func resumeBare(ctx *Ctx, args []string) ([]string, error) {
	at, id := -1, ""
scan:
	for i, a := range args {
		switch {
		case a == "--":
			break scan
		case a == "--profile" || a == "--session-dir" ||
			strings.HasPrefix(a, "--profile=") || strings.HasPrefix(a, "--session-dir="):
			return args, nil
		case at < 0 && (a == "--resume" || a == "-r") && i+1 < len(args):
			at, id = i+1, args[i+1]
		case at < 0 && strings.HasPrefix(a, "--resume="):
			at, id = i, strings.TrimPrefix(a, "--resume=")
		}
	}
	if xdg := ctx.Env["XDG_DATA_HOME"]; xdg != "" && exists(filepath.Join(xdg, "omp")) {
		return args, nil // a harness launch keeps omp's default config root, so it shares this store
	}
	if at < 0 || !ompSession.MatchString(id) || len(sessionFiles(filepath.Join(OmpAgentDir(ctx.State), "sessions"), id)) > 0 {
		return args, nil
	}
	bareDir := filepath.Join(ctx.Sys.Home, ".omp", "agent")
	bare := sessionFiles(filepath.Join(bareDir, "sessions"), id)
	if len(bare) != 1 {
		return args, nil
	}
	if err := linkBlobs(bare[0], filepath.Join(bareDir, "blobs"), filepath.Join(OmpAgentDir(ctx.State), "blobs")); err != nil {
		return nil, fmt.Errorf("omp: resume %s: %w", bare[0], err)
	}
	out := slices.Clone(args)
	if out[at] = bare[0]; strings.HasPrefix(args[at], "--resume=") {
		out[at] = "--resume=" + bare[0]
	}
	return out, nil
}

// ompSession is an omp session id or id prefix; anything else (paths, flags) is omp's to resolve.
var ompSession = regexp.MustCompile(`^[0-9a-fA-F][0-9a-fA-F-]{3,35}$`)

// sessionFiles are the top-level session files under dir whose id starts with prefix.
func sessionFiles(dir, prefix string) []string {
	m, _ := filepath.Glob(filepath.Join(dir, "*", "*_"+strings.ToLower(prefix)+"*.jsonl"))
	return m
}

var blobRef = regexp.MustCompile(`blob:sha256:([0-9a-f]{64})`)

// linkBlobs hard-links the blobs a session references from src into dst, where omp reads them.
// Blobs are content-addressed, so an existing name in dst already holds the same bytes.
func linkBlobs(session, src, dst string) error {
	data, err := os.ReadFile(session)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, m := range blobRef.FindAllSubmatch(data, -1) {
		hash := string(m[1])
		if seen[hash] {
			continue
		}
		seen[hash] = true
		files, _ := filepath.Glob(filepath.Join(src, hash+"*")) // the blob and its .ext display copy
		for _, from := range files {
			to := filepath.Join(dst, filepath.Base(from))
			if _, err := os.Lstat(to); err == nil {
				continue
			}
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
			if err := os.Link(from, to); err != nil && !errors.Is(err, os.ErrExist) {
				if err := copyBlob(from, to); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// copyBlob publishes from at to through a private temp file, so a concurrent resume sees the whole
// blob or none; a rename over a racing copy replaces it with identical bytes.
func copyBlob(from, to string) error {
	b, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(to), ".blob-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), to)
}

const herdrExt = "extensions/herdr-omp-agent-state.ts"

// ompHerdr puts herdr's omp agent-state extension in the state dir. herdr maps
// PI_CODING_AGENT_DIR to pi, so it installs under a scratch HOME and the file is copied over.
func ompHerdr(ctx *Ctx) {
	dst := filepath.Join(OmpAgentDir(ctx.State), herdrExt)
	herdr := ctx.Sys.Which("herdr")
	if ctx.Env["HERDR_ENV"] != "1" || herdr == "" || exists(dst) {
		return
	}
	scratch := filepath.Join(ctx.State, "omp", "herdr-home")
	if os.MkdirAll(filepath.Join(scratch, ".omp", "agent"), 0o755) != nil {
		return
	}
	env := ctx.Env.Clone()
	env.Unset("PI_CODING_AGENT_DIR")
	env.Unset("PI_CONFIG_DIR")
	env.Set("HOME", scratch)
	cmd := exec.Command(herdr, "integration", "install", "omp")
	cmd.Env = env.Environ()
	_ = cmd.Run()
	if data, err := os.ReadFile(filepath.Join(scratch, ".omp", "agent", herdrExt)); err == nil {
		_ = fsx.Write(dst, data)
	}
}

func ompAPIName(name string) string {
	if v, ok := ompAPI[name]; ok {
		return v
	}
	return name
}

func ompStr(v any, def string) string {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return def
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}
