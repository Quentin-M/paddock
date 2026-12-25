package swarm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

var (
	errTurnAborted = errors.New("turn aborted")
	errTurnClosing = errors.New("turn closing")
)

// DefaultTurnRunner executes one headless turn through `paddock` on the host (or inside a
// sandbox if the worker's project sets sandbox.enforce = true).
func DefaultTurnRunner(paddockBin string, env []string, req SpawnRequest) TurnRunner {
	return func(ctx context.Context, t Turn) error {
		harness := req.Harness
		if harness == "" {
			harness = "claude"
		}
		switch harness {
		case "omp":
			return runOmpTurn(ctx, paddockBin, env, req, t)
		case "claude":
			return runClaudeTurn(ctx, paddockBin, env, req, t)
		default:
			return runPlainTurn(ctx, paddockBin, env, req, harness, t)
		}
	}
}

func startTurnCmd(ctx context.Context, paddockBin string, argv, env []string, req SpawnRequest, token string) (*exec.Cmd, io.WriteCloser, io.ReadCloser, error) {
	cmd := exec.CommandContext(ctx, paddockBin, argv...)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 10 * time.Second
	cmd.Dir = req.Workspace
	cmd.Env = append(workerEnv(env, req.Room, req.Agent), TurnTokenEnv+"="+token)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, nil, nil, err
	}
	return cmd, stdin, stdout, nil
}

func runPlainTurn(ctx context.Context, paddockBin string, env []string, req SpawnRequest, harness string, t Turn) error {
	argv := []string{"--" + harness}
	if req.Model != "" {
		argv = append(argv, "--model", req.Model)
	}
	argv = append(argv, "--", "-p", t.Prompt)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(runCtx, paddockBin, argv...)
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = 10 * time.Second
	cmd.Dir = req.Workspace
	cmd.Env = append(workerEnv(env, req.Room, req.Agent), TurnTokenEnv+"="+t.Token)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	done := make(chan struct{})
	defer close(done)
	if t.Steer != nil {
		go func() {
			for {
				select {
				case <-done:
					return
				case st, ok := <-t.Steer:
					if !ok {
						return
					}
					if st.Abort {
						cancel()
						if st.Ack != nil {
							st.Ack <- nil
						}
						return
					}
					if st.Ack != nil {
						st.Ack <- fmt.Errorf("harness %q does not support live steer", harness)
					}
				}
			}
		}()
	}
	return cmd.Run()
}

func extractAssistantText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var msg struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return ""
	}
	if msg.Role != "" && msg.Role != "assistant" {
		return ""
	}
	var s string
	if err := json.Unmarshal(msg.Content, &s); err == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(msg.Content, &blocks); err != nil {
		return ""
	}
	var b strings.Builder
	for _, blk := range blocks {
		if blk.Type == "text" && blk.Text != "" {
			b.WriteString(blk.Text)
		}
	}
	return b.String()
}

func writeAssistantLog(text string) {
	if text == "" {
		return
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	_, _ = io.WriteString(os.Stdout, text)
}
