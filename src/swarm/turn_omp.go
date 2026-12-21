package swarm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
)

type ompFrame struct {
	Type           string          `json:"type"`
	ID             string          `json:"id"`
	Command        string          `json:"command"`
	Success        *bool           `json:"success"`
	Error          json.RawMessage `json:"error"`
	Status         string          `json:"status"`
	SessionSettled *bool           `json:"sessionSettled"`
	Data           json.RawMessage `json:"data"`
	Message        json.RawMessage `json:"message"`
}

func ompErrorString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "unknown error"
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var obj struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Message != "" {
		return obj.Message
	}
	return string(raw)
}

func runOmpTurn(ctx context.Context, paddockBin string, env []string, req SpawnRequest, t Turn) error {
	argv := []string{"--omp", "--sandbox"}
	if req.Model != "" {
		argv = append(argv, "--model", req.Model)
	}
	argv = append(argv, "--", "--mode", "rpc", "--no-ui", "--no-title")
	if t.Resume {
		if t.SessionID == "continue" {
			argv = append(argv, "--continue")
		} else if t.SessionID != "" {
			argv = append(argv, "--resume", t.SessionID)
		}
	} else if t.SessionID != "" {
		argv = append(argv, "--session-id", t.SessionID)
	}

	cmd, stdin, stdout, err := startTurnCmd(ctx, paddockBin, argv, env, req, t.Token)
	if err != nil {
		return err
	}

	var (
		mu          sync.Mutex
		writeMu     sync.Mutex
		stdinClosed bool
		closing     bool
		eofClosed   bool
		nextID      int
		pending     = make(map[string]chan ompFrame)
		promptID    string
		settledSeq  int
		settleAbove = -1
		steering    int
	)

	closeStdin := func() {
		writeMu.Lock()
		if !stdinClosed {
			stdinClosed = true
			_ = stdin.Close()
		}
		writeMu.Unlock()
	}

	readyCh := make(chan struct{})
	var readyOnce sync.Once
	promptResCh := make(chan ompFrame, 1)
	settledCh := make(chan struct{}, 1)
	wake := func() {
		select {
		case settledCh <- struct{}{}:
		default:
		}
	}
	eofCh := make(chan struct{})

	go func() {
		defer func() {
			mu.Lock()
			eofClosed = true
			for id, ch := range pending {
				close(ch)
				delete(pending, id)
			}
			mu.Unlock()
			close(eofCh)
		}()
		r := bufio.NewReader(stdout)
		for {
			line, rerr := r.ReadBytes('\n')
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var f ompFrame
				if json.Unmarshal(trimmed, &f) == nil {
					switch f.Type {
					case "ready":
						readyOnce.Do(func() { close(readyCh) })
					case "response":
						mu.Lock()
						ch := pending[f.ID]
						delete(pending, f.ID)
						if f.Command == "steer" && (f.Success == nil || *f.Success) {
							settleAbove = max(settleAbove, settledSeq)
						}
						mu.Unlock()
						if ch != nil {
							ch <- f
							close(ch)
						}
					case "prompt_result":
						mu.Lock()
						match := promptID != "" && (f.ID == "" || f.ID == promptID)
						if match && f.SessionSettled != nil && !*f.SessionSettled {
							settleAbove = max(settleAbove, settledSeq)
						}
						mu.Unlock()
						if match {
							select {
							case promptResCh <- f:
							default:
							}
						}
					case "session_settled":
						mu.Lock()
						settledSeq++
						mu.Unlock()
						wake()
					case "message_end":
						writeAssistantLog(extractAssistantText(f.Message))
					}
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	sendCmd := func(cmdType string, payload map[string]any, setPromptID bool) (ompFrame, error) {
		mu.Lock()
		if closing || eofClosed {
			mu.Unlock()
			return ompFrame{}, errTurnClosing
		}
		nextID++
		id := "r" + strconv.Itoa(nextID)
		if setPromptID {
			promptID = id
		}
		ch := make(chan ompFrame, 1)
		pending[id] = ch
		mu.Unlock()

		payload["id"] = id
		payload["type"] = cmdType
		data, merr := json.Marshal(payload)
		if merr != nil {
			mu.Lock()
			delete(pending, id)
			mu.Unlock()
			return ompFrame{}, merr
		}
		data = append(data, '\n')

		writeMu.Lock()
		var werr error
		if stdinClosed {
			werr = errTurnClosing
		} else {
			_, werr = stdin.Write(data)
		}
		writeMu.Unlock()
		if werr != nil {
			mu.Lock()
			delete(pending, id)
			mu.Unlock()
			return ompFrame{}, werr
		}

		select {
		case resp, ok := <-ch:
			if !ok {
				return ompFrame{}, io.EOF
			}
			if resp.Success != nil && !*resp.Success {
				return resp, fmt.Errorf("omp %s failed: %s", cmdType, ompErrorString(resp.Error))
			}
			return resp, nil
		case <-ctx.Done():
			return ompFrame{}, ctx.Err()
		}
	}

	steer := func(text string) error {
		mu.Lock()
		if closing || eofClosed {
			mu.Unlock()
			return errTurnClosing
		}
		steering++
		mu.Unlock()
		_, err := sendCmd("steer", map[string]any{"message": text}, false)
		mu.Lock()
		steering--
		mu.Unlock()
		wake()
		return err
	}

	finish := func(turnErr error) error {
		mu.Lock()
		closing = true
		mu.Unlock()
		closeStdin()
		<-eofCh
		waitErr := cmd.Wait()
		if turnErr != nil {
			return turnErr
		}
		return waitErr
	}

	select {
	case <-readyCh:
	case <-eofCh:
		return finish(errors.New("omp rpc exited before ready"))
	case <-ctx.Done():
		return finish(ctx.Err())
	}

	_, _ = sendCmd("set_event_filter", map[string]any{"events": []string{"message_end"}}, false)

	resp, err := sendCmd("prompt", map[string]any{"message": t.Prompt}, true)
	if err != nil {
		return finish(err)
	}
	var promptData struct {
		AgentInvoked *bool `json:"agentInvoked"`
	}
	if len(resp.Data) > 0 && json.Unmarshal(resp.Data, &promptData) == nil && promptData.AgentInvoked != nil && !*promptData.AgentInvoked {
		return finish(nil)
	}

	stopSteer := make(chan struct{})
	steerDone := make(chan struct{})
	go func() {
		defer close(steerDone)
		if t.Steer == nil {
			return
		}
		for {
			select {
			case <-stopSteer:
				return
			case <-eofCh:
				return
			case st, ok := <-t.Steer:
				if !ok {
					return
				}
				var serr error
				if st.Abort {
					_, serr = sendCmd("abort", map[string]any{}, false)
					if errors.Is(serr, errTurnClosing) {
						serr = nil
					}
				} else {
					serr = steer(st.Text)
				}
				if st.Ack != nil {
					st.Ack <- serr
				}
			}
		}
	}()

	var turnErr error
	select {
	case res := <-promptResCh:
		switch res.Status {
		case "completed":
		case "aborted":
			turnErr = errTurnAborted
		case "error":
			turnErr = fmt.Errorf("omp prompt error: %s", ompErrorString(res.Error))
		default:
			turnErr = fmt.Errorf("omp prompt unexpected status %q", res.Status)
		}
	case <-eofCh:
		turnErr = errors.New("omp rpc exited before prompt_result")
	case <-ctx.Done():
		turnErr = ctx.Err()
	}

	// The session must settle after the last admitted steer, or closing stdin aborts the work it started.
	for turnErr == nil {
		mu.Lock()
		if steering == 0 && settledSeq > settleAbove {
			closing = true
			mu.Unlock()
			break
		}
		mu.Unlock()
		select {
		case <-settledCh:
		case <-eofCh:
			turnErr = errors.New("omp rpc exited before the session settled")
		case <-ctx.Done():
			turnErr = ctx.Err()
		}
	}

	mu.Lock()
	closing = true
	mu.Unlock()
	close(stopSteer)
	<-steerDone
	return finish(turnErr)
}
