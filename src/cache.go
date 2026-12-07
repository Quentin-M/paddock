package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/Quentin-M/paddock/agents"
)

// cacheProbe is one agent's answer to a prompt that must write cache: the model that served it and
// the tokens its cache write put in each TTL.
type cacheProbe struct {
	Model       string
	Hour, Short int64
}

func (p cacheProbe) ttl() string {
	switch {
	case p.Short > 0:
		return "5m"
	case p.Hour > 0:
		return "1h"
	}
	return "n/a"
}

// cacheCmd sends each agent (the flagged one, else all) a one-line prompt with a fresh nonce, the
// way paddock launches it on the host, so the request goes through the configured gateway or
// subscription and must write cache. It prints the TTL that write got and exits 1 when an agent
// wrote 5-minute entries. A model whose usage splits no write by TTL (Gemini, GPT) prints n/a.
func cacheCmd(ctx *agents.Ctx, a args) (int, error) {
	ds := agents.All()
	if a.picked {
		ds = []agents.Driver{a.agent}
	}
	code := 0
	for _, d := range ds {
		name := d.Spec().Name
		p, err := probeCache(ctx, d, a.model)
		if err != nil {
			fmt.Printf("%-7s %s\n", name, err)
			code = 1
			continue
		}
		fmt.Printf("%-7s %-28s %-4s 1h=%d 5m=%d\n", name, p.Model, p.ttl(), p.Hour, p.Short)
		if p.ttl() == "5m" {
			code = 1
		}
	}
	return code, nil
}

func probeCache(ctx *agents.Ctx, d agents.Driver, model string) (cacheProbe, error) {
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return cacheProbe{}, err
	}
	prompt := "Reply with the single word ok. " + hex.EncodeToString(nonce)
	var argv []string
	parse := parseOmpUsage
	switch name := d.Spec().Name; name {
	case "claude":
		argv, parse = []string{"-p", "--output-format", "json", "--no-session-persistence", prompt}, parseClaudeUsage
	case "omp":
		argv = []string{"-p", "--mode", "json", "--no-session", prompt}
	default:
		return cacheProbe{}, fmt.Errorf("no cache probe for %s", name)
	}
	pl, err := plan(ctx, d, agents.Launch{Model: model, Args: argv, Mode: agents.Prompted}, true)
	if err != nil {
		return cacheProbe{}, err
	}
	cmd := exec.Command(pl.Argv[0], pl.Argv[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdin = ctx.Cwd, pl.Env.Environ(), nil
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		os.Stderr.Write(stderr.Bytes())
		return cacheProbe{}, fmt.Errorf("probe failed: %w", err)
	}
	p, err := parse(out)
	if err != nil {
		return cacheProbe{}, fmt.Errorf("probe output: %w", err)
	}
	return p, nil
}

// parseClaudeUsage reads `claude -p --output-format json`: usage.cache_creation splits the write
// by TTL, modelUsage names the models.
func parseClaudeUsage(out []byte) (cacheProbe, error) {
	var r struct {
		Usage struct {
			CacheCreation struct {
				Hour  int64 `json:"ephemeral_1h_input_tokens"`
				Short int64 `json:"ephemeral_5m_input_tokens"`
			} `json:"cache_creation"`
		} `json:"usage"`
		ModelUsage map[string]json.RawMessage `json:"modelUsage"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return cacheProbe{}, err
	}
	models := make([]string, 0, len(r.ModelUsage))
	for m := range r.ModelUsage {
		models = append(models, m)
	}
	slices.Sort(models)
	return cacheProbe{Model: strings.Join(models, ","), Hour: r.Usage.CacheCreation.Hour, Short: r.Usage.CacheCreation.Short}, nil
}

// parseOmpUsage reads `omp -p --mode json`: the last assistant message_end carries usage.cttl.
func parseOmpUsage(out []byte) (cacheProbe, error) {
	var p cacheProbe
	found := false
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 1<<16), 64<<20)
	for sc.Scan() {
		var ev struct {
			Type    string `json:"type"`
			Message struct {
				Role     string `json:"role"`
				Provider string `json:"provider"`
				Model    string `json:"model"`
				Usage    *struct {
					TTL struct {
						Hour  int64 `json:"ephemeral1h"`
						Short int64 `json:"ephemeral5m"`
					} `json:"cttl"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil || ev.Type != "message_end" || ev.Message.Role != "assistant" || ev.Message.Usage == nil {
			continue
		}
		p = cacheProbe{Model: ev.Message.Provider + "/" + ev.Message.Model, Hour: ev.Message.Usage.TTL.Hour, Short: ev.Message.Usage.TTL.Short}
		found = true
	}
	if err := sc.Err(); err != nil {
		return cacheProbe{}, err
	}
	if !found {
		return cacheProbe{}, fmt.Errorf("no assistant message_end with usage")
	}
	return p, nil
}
