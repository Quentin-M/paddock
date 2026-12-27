package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/Quentin-M/paddock/swarm"
	"github.com/Quentin-M/paddock/sys"
)

// claudeRewake is the exit code on which Claude Code shows an asyncRewake hook's stderr to the
// model, starting a turn when the session is idle.
const claudeRewake = 2

// agentSession is the omp or Claude Code session a command runs in.
func agentSession(env sys.Env) (id, harness string) {
	if id := env.Get("PI_SESSION_ID"); id != "" {
		return id, "omp"
	}
	if id := env.Get("CLAUDE_CODE_SESSION_ID"); id != "" {
		return id, "claude"
	}
	return "", ""
}

// swarmPush delivers a session's peer messages: `--session ID` prints one {"text"} line per batch
// until stdin closes (omp's extension), `--hook` waits for one batch (Claude Code's asyncRewake hook).
// A session with no uplink returns at once.
func swarmPush(ctx context.Context, env sys.Env, store *swarm.Store, rest []string) (int, error) {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	session, hook := "", false
	switch {
	case len(rest) == 2 && rest[0] == "--session":
		session = rest[1]
	case len(rest) == 1 && rest[0] == "--hook":
		hook = true
		var p struct {
			SessionID string `json:"session_id"`
			AgentID   string `json:"agent_id"`
		}
		if err := json.NewDecoder(io.LimitReader(os.Stdin, 16<<20)).Decode(&p); err != nil {
			return 1, fmt.Errorf("swarm push: hook payload: %w", err)
		}
		if p.AgentID != "" {
			return 0, nil
		}
		session = p.SessionID
	default:
		return 1, errors.New("usage: paddock swarm push --session ID | --hook")
	}

	uplinks, err := store.SessionUplinks(ctx, session)
	if err != nil {
		return 1, err
	}
	if len(uplinks) == 0 {
		return 0, nil
	}
	lock, err := swarm.LockPush(store.StateDir(), session)
	if err != nil {
		return 1, err
	}
	if lock == nil {
		if hook {
			return 0, nil
		}
		return 1, fmt.Errorf("swarm push: session %s already has a push running", session)
	}
	defer lock.Close()
	defer keepUplink(ctx, env, store)()

	if !hook {
		go func() {
			defer cancel()
			_, _ = io.Copy(io.Discard, os.Stdin)
		}()
		_, err := store.PushHub(ctx, session, false, func(msgs []swarm.HubMessage) error {
			return writeJSON(os.Stdout, map[string]string{"text": swarm.FormatPush(msgs)})
		})
		if err != nil {
			return 1, err
		}
		return 0, nil
	}

	if pid, _ := strconv.Atoi(env.Get("CLAUDE_PID")); pid > 0 {
		go func() {
			defer cancel()
			for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				select {
				case <-ctx.Done():
					return
				case <-time.After(2 * time.Second):
				}
			}
		}()
	}
	delivered, err := store.PushHub(ctx, session, true, func(msgs []swarm.HubMessage) error {
		_, err := io.WriteString(os.Stderr, swarm.FormatPush(msgs))
		return err
	})
	if err != nil {
		return 1, err
	}
	if delivered {
		return claudeRewake, nil
	}
	return 0, nil
}
