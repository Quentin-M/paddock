package swarm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
)

type claudeFrame struct {
	Type             string          `json:"type"`
	Subtype          string          `json:"subtype"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	UserMessageUUID  string          `json:"user_message_uuid"`
	UserMessageUUIDs []string        `json:"user_message_uuids"`
	Message          json.RawMessage `json:"message"`
}

func runClaudeTurn(ctx context.Context, paddockBin string, env []string, req SpawnRequest, t Turn) error {
	argv := []string{"--claude"}
	if req.Model != "" {
		argv = append(argv, "--model", req.Model)
	}
	argv = append(argv, "--", "--dangerously-skip-permissions")
	if t.Resume {
		argv = append(argv, "--resume", t.SessionID)
	} else if t.SessionID != "" {
		argv = append(argv, "--session-id", t.SessionID)
	}
	argv = append(argv, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose")

	cmd, stdin, stdout, err := startTurnCmd(ctx, paddockBin, argv, env, req, t.Token)
	if err != nil {
		return err
	}

	var (
		mu          sync.Mutex
		writeMu     sync.Mutex
		stdinClosed bool
		closing     bool
		interrupted bool
		pending     []string
	)

	closeStdin := func() {
		writeMu.Lock()
		if !stdinClosed {
			stdinClosed = true
			_ = stdin.Close()
		}
		writeMu.Unlock()
	}

	writeJSON := func(v any) error {
		data, merr := json.Marshal(v)
		if merr != nil {
			return merr
		}
		data = append(data, '\n')
		writeMu.Lock()
		defer writeMu.Unlock()
		if stdinClosed {
			return errTurnClosing
		}
		_, werr := stdin.Write(data)
		return werr
	}

	writeUserMsg := func(uuid, text string) error {
		return writeJSON(map[string]any{
			"type": "user",
			"uuid": uuid,
			"message": map[string]any{
				"role":    "user",
				"content": text,
			},
		})
	}

	promptUUID := newUUID()
	pending = append(pending, promptUUID)
	if err := writeUserMsg(promptUUID, t.Prompt); err != nil {
		closeStdin()
		_ = cmd.Wait()
		return err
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
			case st, ok := <-t.Steer:
				if !ok {
					return
				}
				if st.Abort {
					mu.Lock()
					if closing {
						mu.Unlock()
						if st.Ack != nil {
							st.Ack <- nil
						}
						return
					}
					interrupted = true
					mu.Unlock()
					werr := writeJSON(map[string]any{
						"type":       "control_request",
						"request_id": newUUID(),
						"request": map[string]any{
							"subtype": "interrupt",
						},
					})
					if errors.Is(werr, errTurnClosing) {
						werr = nil
					}
					if st.Ack != nil {
						st.Ack <- werr
					}
					continue
				}

				u := newUUID()
				mu.Lock()
				if closing || interrupted {
					mu.Unlock()
					if st.Ack != nil {
						st.Ack <- errTurnClosing
					}
					continue
				}
				pending = append(pending, u)
				mu.Unlock()

				werr := writeUserMsg(u, st.Text)
				if werr != nil {
					mu.Lock()
					pending = slices.DeleteFunc(pending, func(p string) bool { return p == u })
					mu.Unlock()
				}
				if st.Ack != nil {
					st.Ack <- werr
				}
			}
		}
	}()

	var turnErr error
	gotResult := false
	r := bufio.NewReader(stdout)
	for {
		line, rerr := r.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var f claudeFrame
			if json.Unmarshal(trimmed, &f) == nil {
				switch f.Type {
				case "assistant":
					writeAssistantLog(extractAssistantText(f.Message))
				case "result":
					gotResult = true
					mu.Lock()
					// A result naming no inputs answers the oldest; stdin then closes so a batched steer cannot hang the turn.
					answered := f.UserMessageUUIDs
					if f.UserMessageUUID != "" {
						answered = append(answered, f.UserMessageUUID)
					}
					unnamed := len(answered) == 0
					if unnamed && len(pending) > 0 {
						answered = []string{pending[0]}
					}
					pending = slices.DeleteFunc(pending, func(p string) bool { return slices.Contains(answered, p) })
					shouldClose := false
					switch f.Subtype {
					case "success":
						if len(pending) == 0 || unnamed {
							closing = true
							shouldClose = true
						}
					case "error_during_execution":
						closing = true
						shouldClose = true
						if interrupted {
							turnErr = errTurnAborted
						} else {
							turnErr = fmt.Errorf("claude error_during_execution: %s", f.Result)
						}
					default:
						closing = true
						shouldClose = true
						turnErr = fmt.Errorf("claude turn failed (%s): %s", f.Subtype, f.Result)
					}
					mu.Unlock()
					if shouldClose {
						closeStdin()
					}
				}
			}
		}
		if rerr != nil {
			break
		}
	}

	mu.Lock()
	closing = true
	mu.Unlock()
	close(stopSteer)
	<-steerDone
	closeStdin()

	waitErr := cmd.Wait()
	if turnErr != nil {
		return turnErr
	}
	if waitErr != nil {
		return waitErr
	}
	if !gotResult {
		return errors.New("claude stream-json exited without result")
	}
	if len(pending) > 0 {
		return fmt.Errorf("claude exited with %d steered messages unanswered", len(pending))
	}
	return nil
}
