// oh-my-pi (omp), its config rendered into its own agent dir.
package agents

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/fsx"
	"github.com/Quentin-M/paddock/handoff"
	"github.com/Quentin-M/paddock/sys"
)

// omp is oh-my-pi.
type omp struct{}

func init() { Register(omp{}) }

func (omp) Spec() Spec {
	return Spec{
		Name: "omp", Flags: []string{"--omp"}, Bin: "omp", ModelFlag: "--model",
		Modes: map[Mode][]string{Sandboxed: {"--approval-mode=yolo"}},
		Judge: func(extension string) []string { return []string{"-e", extension} },
		Env:   []string{"PI_FORCE_IMAGE_PROTOCOL", "PI_NATIVES_DIR", "PI_TUI_RESIZE_IN_PLACE"},
		// models.yml holds the key command, config.yml the extensions omp loads.
		Protected: []string{"config.yml", "models.yml", "AGENTS.md", "APPEND_SYSTEM.md",
			"WATCHDOG.yml", "extensions", "paddock", "skills"},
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

// OmpAgentDir is omp's agent dir: $XDG_DATA_HOME/omp/agent when that omp dir exists, else ~/.omp/agent.
func OmpAgentDir(home, xdgData string) string {
	if xdgData != "" {
		if st, err := os.Stat(filepath.Join(xdgData, "omp")); err == nil && st.IsDir() {
			return filepath.Join(xdgData, "omp", "agent")
		}
	}
	return filepath.Join(home, ".omp", "agent")
}

func (omp) Home(ctx *Ctx) string { return OmpAgentDir(ctx.Sys.Home, ctx.Sys.Env.Get("XDG_DATA_HOME")) }

// ompStyle is the output style without frontmatter, left-trimmed (omp APPEND_SYSTEM.md).
func ompStyle(ctx *Ctx) string {
	return strings.TrimLeftFunc(ctx.Layers.StyleBody(), unicode.IsSpace)
}

// Providers is omp's models.yml providers map: the gateway, with every model it serves, then each
// local provider with its models. Without a gateway only the local ones.
func Providers(m *config.Models) map[string]any {
	out := fsx.OMap()
	if m.OpenAIURL() != "" {
		key := any("not-required")
		if m.Gateway.KeyCmd != "" {
			key = "!" + pinnedKeyCmd(m.Gateway)
		}
		prov := fsx.OMap("baseUrl", m.OpenAIURL(), "apiKey", key, "api", ompAPIName(ompStr(m.Raw["api"], "openai")))
		if b, _ := m.Raw["disable_strict_tools"].(bool); b {
			prov["disableStrictTools"] = true
		}
		prov["models"] = ompModels(m, "")
		out[m.Provider()] = prov
	}
	local := m.Map("providers")
	for _, name := range fsx.Keys(local) {
		p, _ := local[name].(map[string]any)
		out[name] = fsx.OMap("baseUrl", p["url"], "auth", "none", "api", ompAPIName(ompStr(p["api"], "openai-completions")),
			"models", ompModels(m, name))
	}
	return out
}

// ompModels is the models.yml entries of the models provider serves, "" for the gateway.
func ompModels(m *config.Models, provider string) []any {
	models := []any{}
	for _, ms := range m.Models() {
		if m.LocalProvider(ms.ID) != provider {
			continue
		}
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
	return models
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

// ompShepherd is the PR upkeep agent, under config/ in the repo and under omp's agent dir.
const ompShepherd = "agents/shepherd.md"

func (o omp) Sync(ctx *Ctx) error {
	d := o.Home(ctx)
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
	forceOwned(cfg, base)
	guard := ompGuardConfig()
	routing, routed := ctx.Models.Routing("omp")
	if !routed {
		routing = config.Routing{Intervention: "route/1", Agents: []string{}, Order: []string{}, Tiers: map[string]string{}}
	}
	// models.yaml owns the roles and retry fallbacks: replace them whole so one the harness dropped doesn't linger.
	fsx.Put(cfg, "modelRoles", fsx.OMap(kv...))
	setPath(cfg, []string{"retry", "fallbackChains"}, ctx.Models.OmpFallbackChains())
	files := []struct {
		name string
		data []byte
	}{
		{"config.yml", fsx.DumpYAML(cfg)},
		{"models.yml", fsx.DumpYAML(fsx.OMap("providers", Providers(ctx.Models)))},
		{"AGENTS.md", []byte(ctx.Layers.Instructions(ctx.Models, "omp", false))},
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
	}{ompMemoryExt, ompMemoryExtension(ctx)}, struct {
		name string
		data []byte
	}{ompHandoffExt, ompHandoffExtension(ctx)}, struct {
		name string
		data []byte
	}{ompWorktreeExt, []byte(ompWorktreeTS)}, struct {
		name string
		data []byte
	}{ompQueensExt, ompQueensExtension(ctx)})
	if src := ctx.Layers.File(ompShepherd); src != "" {
		b, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		files = append(files, struct {
			name string
			data []byte
		}{ompShepherd, b})
	}
	for _, f := range files {
		if err := fsx.Write(filepath.Join(d, f.name), f.data); err != nil {
			return err
		}
	}
	for _, f := range ompHotReloadFiles(ctx, guard, routing) {
		if err := writeIfChanged(filepath.Join(d, f.name), f.data); err != nil {
			return err
		}
	}
	if err := fsx.Write(ompCostConfigPath(ctx), ompCostConfig(ctx, cfg, guard, routing, routed, ctx.Models.Resolve("omp", roles["task"]))); err != nil {
		return err
	}
	if err := ompWatchdog(ctx, filepath.Join(d, "WATCHDOG.yml")); err != nil {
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

// ompWatchdog writes config/watchdog.yml as omp's user-scope advisor roster, so every repo and session
// gets the same advisors. Edit the repo file: an /advisor configure save is replaced on the next sync.
func ompWatchdog(ctx *Ctx, path string) error {
	src := ctx.Layers.File("watchdog.yml")
	if src == "" {
		return nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return writeIfChanged(path, data)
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
	ctx.Env.Unset("PI_CODING_AGENT_DIR")
	ctx.Env.Unset("PI_CONFIG_DIR")
	ctx.Env.Set("PI_NATIVES_DIR", ompNatives(ctx.State))
	if m := ctx.Models.RoleModel("omp", "default"); m != "" {
		ctx.Env.Set("REVIEW_AUTHOR_MODEL", m)
	}
	if ctx.Env["HERDR_ENV"] == "1" || ctx.Env["TERM_PROGRAM"] == "herdr" {
		ctx.Env.SetDefault("PI_FORCE_IMAGE_PROTOCOL", "kitty")
	}
	// Upstream 8451265d2f repaints Herdr desktop panes in place on resize, which leaves the
	// transcript hard-wrapped at the old width; the replay path rewraps tables and prose.
	if ctx.Env["HC_TERMINAL_ID"] != "" {
		ctx.Env.SetDefault("PI_TUI_RESIZE_IN_PLACE", "0")
	}
	ompJava(ctx.Env, func() string { return findJDK21(ctx.Sys) })
	return nil
}

// ompJava points an omp without a JAVA_HOME at the JDK probe finds, "" leaving env alone.
func ompJava(env sys.Env, probe func() string) {
	if env["JAVA_HOME"] != "" {
		return
	}
	home := probe()
	if home == "" {
		return
	}
	env.Set("JAVA_HOME", home)
	path := filepath.Join(home, "bin")
	if p := env["PATH"]; p != "" {
		path += string(os.PathListSeparator) + p
	}
	env.Set("PATH", path)
}

// findJDK21 is a JDK 21 home, "" without one: the well-known install paths, which cost a stat,
// before asking mise and macOS.
func findJDK21(s *sys.Sys) string {
	for _, home := range []string{
		"/opt/homebrew/opt/openjdk@21/libexec/openjdk.jdk/Contents/Home",
		"/usr/local/opt/openjdk@21/libexec/openjdk.jdk/Contents/Home",
		"/Library/Java/JavaVirtualMachines/temurin-21.jdk/Contents/Home",
	} {
		if s.Which(filepath.Join(home, "bin", "java")) != "" {
			return home
		}
	}
	for _, probe := range [][]string{
		{s.Which("mise"), "where", "java@21"},
		{s.Which("/usr/libexec/java_home"), "-v", "21"},
	} {
		if probe[0] == "" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		cmd := exec.CommandContext(ctx, probe[0], probe[1:]...)
		cmd.Env = s.Env.Environ()
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		cancel()
		if home := strings.TrimSpace(string(out)); err == nil && home != "" {
			return home
		}
	}
	return findNixJDK21("/nix/store", s)
}

func findNixJDK21(storeDir string, s *sys.Sys) string {
	for _, pat := range []string{"*-temurin-bin-21*", "*-zulu-ca-jdk-21*", "*-openjdk-21*"} {
		matches, err := filepath.Glob(filepath.Join(storeDir, pat))
		if err != nil || len(matches) == 0 {
			continue
		}
		slices.SortFunc(matches, func(a, b string) int {
			_, na, _ := strings.Cut(filepath.Base(a), "-")
			_, nb, _ := strings.Cut(filepath.Base(b), "-")
			return strings.Compare(nb, na)
		})
		for _, home := range matches {
			if strings.HasSuffix(home, ".drv") {
				continue
			}
			if s.Which(filepath.Join(home, "bin", "java")) != "" {
				return home
			}
		}
	}
	return ""
}

func (o omp) Args(ctx *Ctx, args []string) ([]string, error) {
	ompHerdr(ctx)
	if id, _ := resumeArg(args); id != "" {
		revive(ctx, "omp", id, filepath.Join(o.Home(ctx), "sessions", "*", "*_"+strings.ToLower(id)+"*.jsonl"))
	}
	if ompNonInteractive(args) && !gives(args, []string{"--approval-mode"}) {
		args = append([]string{"--approval-mode=yolo"}, args...)
	}
	return args, nil
}

var stdinIsTerminal = func() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && (fi.Mode()&os.ModeCharDevice) != 0
}

func ompNonInteractive(args []string) bool {
	if !stdinIsTerminal() {
		return true
	}
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-p" || a == "--print" || a == "--no-ui" || a == "--mode" || strings.HasPrefix(a, "--mode=") {
			return true
		}
	}
	return false
}

//go:embed omp/paddock-memory.ts
var ompMemoryTS string

const ompMemoryExt = "extensions/paddock-memory.ts"

// ompMemoryExtension is the recall extension calling this state dir's paddock.
func ompMemoryExtension(ctx *Ctx) []byte {
	self, _ := json.Marshal(ctx.Self())
	return []byte(strings.Replace(ompMemoryTS, "__PADDOCK__", string(self), 1))
}

//go:embed omp/paddock-handoff.ts
var ompHandoffTS string

const ompHandoffExt = "extensions/paddock-handoff.ts"

// ompHandoffExtension runs `paddock handoff` from omp's tool and compaction events.
func ompHandoffExtension(ctx *Ctx) []byte {
	self, _ := json.Marshal(ctx.Self())
	return []byte(strings.NewReplacer("__PADDOCK__", string(self), "__SUB_WARN_AT__", strconv.Itoa(handoff.SubWarnAt), "__WARN_AT__", strconv.Itoa(handoff.WarnAt)).Replace(ompHandoffTS))
}

//go:embed omp/paddock-worktree.ts
var ompWorktreeTS string

const ompWorktreeExt = "extensions/paddock-worktree.ts"

//go:embed omp/paddock-queens.ts
var ompQueensTS string

const ompQueensExt = "extensions/paddock-queens.ts"

// ompQueensExtension runs `paddock swarm push` for sessions attached to a hub.
func ompQueensExtension(ctx *Ctx) []byte {
	self, _ := json.Marshal(ctx.Self())
	return []byte(strings.Replace(ompQueensTS, "__PADDOCK__", string(self), 1))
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

const herdrExt = "extensions/herdr-omp-agent-state.ts"

// ompHerdr puts herdr's omp agent-state extension in omp's agent dir, installing under a scratch
// HOME and copying the file over.
func ompHerdr(ctx *Ctx) {
	dst := filepath.Join(omp{}.Home(ctx), herdrExt)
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
