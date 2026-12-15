package agents

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Quentin-M/paddock/config"
	"github.com/Quentin-M/paddock/sys"
)

func write(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

func gateway() *config.Models {
	return &config.Models{
		Gateway: config.Gateway{URL: "https://gw.example", KeyCmd: "gw-key",
			Env: map[string]string{"ANTHROPIC_BASE_URL": "https://gw.example"}},
		Raw: map[string]any{
			"provider": "gw", "api": "openai", "disable_strict_tools": true,
			"models": map[string]any{"big": map[string]any{"api": "anthropic", "context": 1000000,
				"cost": map[string]any{"input": 4, "cacheWrite": 5}, "prompt_cache": map[string]any{"short": 300},
				"compat": map[string]any{"supportsLongCacheRetention": true}},
				"rev": map[string]any{"context": 500000}, "small": nil},
			"roles": map[string]any{"default": "big", "review": "rev", "fast": "small", "vision": "rev", "tiny": "small",
				"extra": "rev"},
			"overrides": map[string]any{
				"omp": map[string]any{"advisor": "rev:high", "smol": "small:low", "slow": "big:high"},
			},
		}}
}

// fixture builds one layer (with the repo's omp.yml), a bin dir holding every agent, and a Ctx.
func fixture(t *testing.T, m *config.Models) *Ctx {
	t.Helper()
	tmp := t.TempDir()
	h := filepath.Join(tmp, "harness")
	write(t, filepath.Join(h, "AGENTS.md"), "# BASE\n", 0o644)
	write(t, filepath.Join(h, "rules", "communication.md"), "---\nname: i-have-adhd\n---\n\nSTYLE-BODY\n", 0o644)
	omp, err := os.ReadFile("../../config/omp.yml")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(h, "config", "omp.yml"), string(omp), 0o644)
	watchdog, err := os.ReadFile("../../config/watchdog.yml")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(h, "config", "watchdog.yml"), string(watchdog), 0o644)
	write(t, filepath.Join(h, "skills", "trace", "SKILL.md"), "---\nname: trace\n---\nx\n", 0o644)
	bins := filepath.Join(tmp, "bin")
	for _, b := range []string{"claude", "omp"} {
		write(t, filepath.Join(bins, b), "#!/bin/sh\necho real\n", 0o755)
	}
	home := filepath.Join(tmp, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home) // internal/memory reads $HOME
	t.Setenv("XDG_DATA_HOME", "")
	env := sys.Env{"PATH": bins + ":/usr/bin:/bin", "HOME": home, "XDG_DATA_HOME": ""}
	return &Ctx{
		Root: h, State: filepath.Join(tmp, "state"), Cwd: tmp,
		Layers: &config.Layers{Root: h, Dirs: []string{h}},
		Models: m, Env: env, Sys: &sys.Sys{Env: env, Home: home},
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
