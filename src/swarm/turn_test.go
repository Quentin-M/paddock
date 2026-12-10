package swarm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("SWARM_TEST_HELPER")
	if mode == "" {
		return
	}
	defer os.Exit(0)

	switch mode {
	case "omp-steer-abort":
		helperOmpSteerAbort()
	case "omp-settled":
		helperOmpSettled()
	case "omp-late-steer":
		helperOmpLateSteer()
	case "claude-steer":
		helperClaudeSteer()
	case "claude-interrupt":
		helperClaudeInterrupt()
	case "claude-uuidless-batch":
		helperClaudeUUIDLessBatch()
	case "claude-partial-eof":
		helperClaudePartialEOF()
	case "sigterm":
		helperSigterm()
	default:
		fmt.Fprintf(os.Stderr, "unknown helper mode %q\n", mode)
		os.Exit(2)
	}
}

func writeFrame(v any) {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
}

func helperOmpSteerAbort() {
	recPath := os.Getenv("SWARM_TEST_REC")
	var rec []string
	record := func(s string) {
		rec = append(rec, s)
		if recPath != "" {
			_ = os.WriteFile(recPath, []byte(strings.Join(rec, "\n")+"\n"), 0o600)
		}
	}

	writeFrame(map[string]any{"type": "ready", "protocolVersion": 1, "supportedProtocolVersions": []int{1, 2}})
	r := bufio.NewScanner(os.Stdin)
	var promptID string
	for r.Scan() {
		var cmd struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(r.Bytes(), &cmd) != nil {
			continue
		}
		record(cmd.Type + ":" + cmd.Message)
		switch cmd.Type {
		case "set_event_filter":
			writeFrame(map[string]any{"id": cmd.ID, "type": "response", "command": "set_event_filter", "success": true})
		case "prompt":
			promptID = cmd.ID
			writeFrame(map[string]any{"id": cmd.ID, "type": "response", "command": "prompt", "success": true, "data": map[string]any{"agentInvoked": true}})
		case "steer":
			writeFrame(map[string]any{"id": cmd.ID, "type": "response", "command": "steer", "success": true})
		case "abort":
			writeFrame(map[string]any{"id": cmd.ID, "type": "response", "command": "abort", "success": true})
			writeFrame(map[string]any{"type": "prompt_result", "id": promptID, "agentInvoked": true, "status": "aborted", "sessionSettled": true})
		}
	}
}

func helperOmpSettled() {
	recPath := os.Getenv("SWARM_TEST_REC")
	writeFrame(map[string]any{"type": "ready", "protocolVersion": 1})
	r := bufio.NewScanner(os.Stdin)
	for r.Scan() {
		var cmd struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		}
		if json.Unmarshal(r.Bytes(), &cmd) != nil {
			continue
		}
		switch cmd.Type {
		case "set_event_filter":
			writeFrame(map[string]any{"id": cmd.ID, "type": "response", "command": "set_event_filter", "success": true})
		case "prompt":
			writeFrame(map[string]any{"id": cmd.ID, "type": "response", "command": "prompt", "success": true, "data": map[string]any{"agentInvoked": true}})
			writeFrame(map[string]any{
				"type": "message_end",
				"message": map[string]any{
					"role":    "assistant",
					"content": []map[string]any{{"type": "text", "text": "hello from omp"}},
				},
			})
			writeFrame(map[string]any{"type": "prompt_result", "id": cmd.ID, "agentInvoked": true, "status": "completed", "sessionSettled": false})
			go func() {
				time.Sleep(80 * time.Millisecond)
				if recPath != "" {
					_ = os.WriteFile(recPath, []byte("settled-sent\n"), 0o600)
				}
				writeFrame(map[string]any{"type": "session_settled"})
			}()
		}
	}
}

func helperOmpLateSteer() {
	recPath := os.Getenv("SWARM_TEST_REC")
	writeFrame(map[string]any{"type": "ready", "protocolVersion": 1, "supportedProtocolVersions": []int{1, 2}})
	r := bufio.NewScanner(os.Stdin)
	var promptID string
	stdinClosed := make(chan struct{})
	var closeOnce sync.Once
	var wg sync.WaitGroup

	for r.Scan() {
		var cmd struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(r.Bytes(), &cmd) != nil {
			continue
		}
		switch cmd.Type {
		case "set_event_filter":
			writeFrame(map[string]any{"id": cmd.ID, "type": "response", "command": "set_event_filter", "success": true})
		case "prompt":
			promptID = cmd.ID
			writeFrame(map[string]any{"id": cmd.ID, "type": "response", "command": "prompt", "success": true, "data": map[string]any{"agentInvoked": true}})
		case "steer":
			// Original prompt finishes with sessionSettled:true while this steer is admitted.
			writeFrame(map[string]any{"type": "prompt_result", "id": promptID, "agentInvoked": true, "status": "completed", "sessionSettled": true})
			writeFrame(map[string]any{"id": cmd.ID, "type": "response", "command": "steer", "success": true})
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case <-stdinClosed:
					return
				case <-time.After(60 * time.Millisecond):
				}
				if recPath != "" {
					_ = os.WriteFile(recPath, []byte("steered-settled\n"), 0o600)
				}
				writeFrame(map[string]any{"type": "session_settled"})
			}()
		}
	}
	closeOnce.Do(func() { close(stdinClosed) })
	wg.Wait()
}

func helperClaudeSteer() {
	r := bufio.NewScanner(os.Stdin)
	var firstUUID string
	for r.Scan() {
		var msg struct {
			Type    string `json:"type"`
			UUID    string `json:"uuid"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(r.Bytes(), &msg) != nil {
			continue
		}
		if msg.Type != "user" {
			continue
		}
		if firstUUID == "" {
			firstUUID = msg.UUID
			writeFrame(map[string]any{
				"type": "assistant",
				"message": map[string]any{
					"role":    "assistant",
					"content": []map[string]any{{"type": "text", "text": "working"}},
				},
			})
			// Wait for the steer message before emitting first result, then emit second result for steer.
			continue
		}
		// Emit result answering only the first UUID, then a second result answering the steered UUID.
		writeFrame(map[string]any{
			"type":               "result",
			"subtype":            "success",
			"user_message_uuids": []string{firstUUID},
		})
		time.Sleep(40 * time.Millisecond)
		writeFrame(map[string]any{
			"type":               "result",
			"subtype":            "success",
			"user_message_uuids": []string{msg.UUID},
		})
	}
}

func helperClaudeInterrupt() {
	r := bufio.NewScanner(os.Stdin)
	for r.Scan() {
		var msg struct {
			Type    string `json:"type"`
			Request struct {
				Subtype string `json:"subtype"`
			} `json:"request"`
		}
		if json.Unmarshal(r.Bytes(), &msg) != nil {
			continue
		}
		if msg.Type == "control_request" && msg.Request.Subtype == "interrupt" {
			writeFrame(map[string]any{
				"type":    "result",
				"subtype": "error_during_execution",
				"result":  "interrupted",
			})
		}
	}
}

func helperClaudeUUIDLessBatch() {
	r := bufio.NewScanner(os.Stdin)
	seen := 0
	for r.Scan() {
		var msg struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(r.Bytes(), &msg) != nil || msg.Type != "user" {
			continue
		}
		seen++
		if seen == 2 {
			// Single uuid-less result covering both the initial prompt and the steered input.
			writeFrame(map[string]any{
				"type":    "result",
				"subtype": "success",
			})
		}
	}
}

func helperClaudePartialEOF() {
	r := bufio.NewScanner(os.Stdin)
	var firstUUID string
	for r.Scan() {
		var msg struct {
			Type string `json:"type"`
			UUID string `json:"uuid"`
		}
		if json.Unmarshal(r.Bytes(), &msg) != nil || msg.Type != "user" {
			continue
		}
		if firstUUID == "" {
			firstUUID = msg.UUID
			continue
		}
		// Answer only the first UUID, then exit leaving the steered UUID unanswered.
		writeFrame(map[string]any{
			"type":               "result",
			"subtype":            "success",
			"user_message_uuids": []string{firstUUID},
		})
		return
	}
}

func helperSigterm() {
	recPath := os.Getenv("SWARM_TEST_REC")
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM)
	// Ignore stdin completely; wait for SIGTERM.
	sig := <-sigCh
	if recPath != "" {
		_ = os.WriteFile(recPath, []byte(sig.String()+"\n"), 0o600)
	}
}

func helperEnv(mode, recPath string) []string {
	env := append([]string{}, os.Environ()...)
	env = append(env, "SWARM_TEST_HELPER="+mode)
	if recPath != "" {
		env = append(env, "SWARM_TEST_REC="+recPath)
	}
	return env
}

// helperRunner invokes the test binary itself with -test.run=^TestHelperProcess$.
// DefaultTurnRunner passes flags like --omp ... -- ... after paddockBin, which Go's test binary
// stops parsing at the first non-flag or accepts via a tiny wrapper script. A tiny shell wrapper
// strips paddock args and execs the test binary cleanly.
func writeHelperWrapper(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-paddock")
	script := fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestHelperProcess$\n", os.Args[0])
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestOmpTurnSteerAndAbort(t *testing.T) {
	bin := writeHelperWrapper(t)
	rec := filepath.Join(t.TempDir(), "rec.txt")
	req := SpawnRequest{Room: "r", Agent: "w", Harness: "omp", Workspace: t.TempDir()}
	runner := DefaultTurnRunner(bin, helperEnv("omp-steer-abort", rec), req)

	steerCh := make(chan Steer)
	done := make(chan error, 1)
	go func() {
		done <- runner(context.Background(), Turn{Prompt: "initial", SessionID: "sid-1", Steer: steerCh})
	}()

	ack1 := make(chan error, 1)
	steerCh <- Steer{Text: "urgent change", Ack: ack1}
	if err := <-ack1; err != nil {
		t.Fatalf("steer ack: %v", err)
	}

	ack2 := make(chan error, 1)
	steerCh <- Steer{Abort: true, Ack: ack2}
	if err := <-ack2; err != nil {
		t.Fatalf("abort ack: %v", err)
	}

	err := <-done
	if !errors.Is(err, errTurnAborted) {
		t.Fatalf("runner err=%v, want errTurnAborted", err)
	}
	data, err := os.ReadFile(rec)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "steer:urgent change") || !strings.Contains(got, "abort:") {
		t.Fatalf("recorded commands:\n%s", got)
	}
}

func TestOmpTurnWaitsSessionSettled(t *testing.T) {
	bin := writeHelperWrapper(t)
	rec := filepath.Join(t.TempDir(), "rec.txt")
	req := SpawnRequest{Room: "r", Agent: "w", Harness: "omp", Workspace: t.TempDir()}
	runner := DefaultTurnRunner(bin, helperEnv("omp-settled", rec), req)

	if err := runner(context.Background(), Turn{Prompt: "hi", SessionID: "sid-2"}); err != nil {
		t.Fatalf("runner: %v", err)
	}
	data, err := os.ReadFile(rec)
	if err != nil || !strings.Contains(string(data), "settled-sent") {
		t.Fatalf("runner returned before session_settled (rec=%q, err=%v)", string(data), err)
	}
}

func TestClaudeTurnWaitsSteeredUUID(t *testing.T) {
	bin := writeHelperWrapper(t)
	req := SpawnRequest{Room: "r", Agent: "w", Harness: "claude", Workspace: t.TempDir()}
	runner := DefaultTurnRunner(bin, helperEnv("claude-steer", ""), req)

	steerCh := make(chan Steer)
	done := make(chan error, 1)
	go func() {
		done <- runner(context.Background(), Turn{Prompt: "initial", SessionID: "sid-c1", Steer: steerCh})
	}()

	ack := make(chan error, 1)
	steerCh <- Steer{Text: "urgent steer", Ack: ack}
	if err := <-ack; err != nil {
		t.Fatalf("steer ack: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("runner: %v", err)
	}
}

func TestClaudeTurnInterrupt(t *testing.T) {
	bin := writeHelperWrapper(t)
	req := SpawnRequest{Room: "r", Agent: "w", Harness: "claude", Workspace: t.TempDir()}
	runner := DefaultTurnRunner(bin, helperEnv("claude-interrupt", ""), req)

	steerCh := make(chan Steer)
	done := make(chan error, 1)
	go func() {
		done <- runner(context.Background(), Turn{Prompt: "initial", SessionID: "sid-c2", Steer: steerCh})
	}()

	ack := make(chan error, 1)
	steerCh <- Steer{Abort: true, Ack: ack}
	if err := <-ack; err != nil {
		t.Fatalf("abort ack: %v", err)
	}
	err := <-done
	if !errors.Is(err, errTurnAborted) {
		t.Fatalf("runner err=%v, want errTurnAborted", err)
	}
}

func TestTurnCancelSendsSIGTERM(t *testing.T) {
	bin := writeHelperWrapper(t)
	rec := filepath.Join(t.TempDir(), "sig.txt")
	req := SpawnRequest{Room: "r", Agent: "w", Harness: "omp", Workspace: t.TempDir()}
	runner := DefaultTurnRunner(bin, helperEnv("sigterm", rec), req)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	_ = runner(ctx, Turn{Prompt: "hang", SessionID: "sid-sig"})

	data, err := os.ReadFile(rec)
	if err != nil {
		t.Fatalf("SIGTERM not recorded: %v", err)
	}
	if !strings.Contains(string(data), "terminated") {
		t.Fatalf("recorded signal=%q, want terminated", string(data))
	}
}

// Finding 3: omp must wait for session_settled after an admitted steer even when prompt_result had sessionSettled:true.
func TestOmpTurnLateSteerWaitsSessionSettled(t *testing.T) {
	bin := writeHelperWrapper(t)
	rec := filepath.Join(t.TempDir(), "rec.txt")
	req := SpawnRequest{Room: "r", Agent: "w", Harness: "omp", Workspace: t.TempDir()}
	runner := DefaultTurnRunner(bin, helperEnv("omp-late-steer", rec), req)

	steerCh := make(chan Steer)
	done := make(chan error, 1)
	go func() {
		done <- runner(context.Background(), Turn{Prompt: "initial", SessionID: "sid-late", Steer: steerCh})
	}()

	ack := make(chan error, 1)
	steerCh <- Steer{Text: "late urgent steer", Ack: ack}
	if err := <-ack; err != nil {
		t.Fatalf("steer ack: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("runner: %v", err)
	}
	data, err := os.ReadFile(rec)
	if err != nil || !strings.Contains(string(data), "steered-settled") {
		t.Fatalf("runner closed stdin before steered work settled (rec=%q, err=%v)", string(data), err)
	}
}

// One unnamed claude result for two inputs answers only the oldest: the turn ends instead of
// hanging on open stdin, and fails loudly rather than drop the steer.
func TestClaudeTurnUnnamedResultEndsTurnAndFailsTheSteer(t *testing.T) {
	bin := writeHelperWrapper(t)
	req := SpawnRequest{Room: "r", Agent: "w", Harness: "claude", Workspace: t.TempDir()}
	runner := DefaultTurnRunner(bin, helperEnv("claude-uuidless-batch", ""), req)

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	steerCh := make(chan Steer)
	done := make(chan error, 1)
	go func() {
		done <- runner(ctx, Turn{Prompt: "initial", SessionID: "sid-c-batch", Steer: steerCh})
	}()

	ack := make(chan error, 1)
	steerCh <- Steer{Text: "batched urgent steer", Ack: ack}
	if err := <-ack; err != nil {
		t.Fatalf("steer ack: %v", err)
	}
	err := <-done
	if err == nil || !strings.Contains(err.Error(), "unanswered") {
		t.Fatalf("runner: %v, want the steer reported unanswered", err)
	}
}

// Finding 6: claude EOF with a steered UUID still unanswered must return an error.
func TestClaudeTurnErrorsOnUnansweredSteerEOF(t *testing.T) {
	bin := writeHelperWrapper(t)
	req := SpawnRequest{Room: "r", Agent: "w", Harness: "claude", Workspace: t.TempDir()}
	runner := DefaultTurnRunner(bin, helperEnv("claude-partial-eof", ""), req)

	steerCh := make(chan Steer)
	done := make(chan error, 1)
	go func() {
		done <- runner(context.Background(), Turn{Prompt: "initial", SessionID: "sid-c-partial", Steer: steerCh})
	}()

	ack := make(chan error, 1)
	steerCh <- Steer{Text: "unanswered steer", Ack: ack}
	if err := <-ack; err != nil {
		t.Fatalf("steer ack: %v", err)
	}
	err := <-done
	if err == nil {
		t.Fatal("runner returned nil on EOF with unanswered steered UUID, want error")
	}
	if !strings.Contains(err.Error(), "unanswered") {
		t.Fatalf("runner err=%v, want unanswered steer error", err)
	}
}
