package route

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// NewTaskPrompt asks whether a message adds work to a running agent's brief.
const NewTaskPrompt = `An agent was started with a BRIEF. While it works, someone sends it a MESSAGE.
Answer NEW if the message asks it to take on a deliverable the brief does not cover: another pull request, bug, component or topic, or extra work to do after or besides the brief.
Answer SAME if the message corrects, narrows or answers questions about the brief's own work, brings review findings on it, shares information, asks for status, or tells it to stop.
Reply with one word: SAME or NEW.`

// NewTask asks model whether message is work outside brief. An unreadable reply is an error.
func NewTask(ctx context.Context, g Gateway, model, brief, message string) (bool, error) {
	body, err := json.Marshal(map[string]any{
		"model":            model,
		"max_tokens":       2000,
		"reasoning_effort": "low",
		"messages": []map[string]string{
			{"role": "system", "content": NewTaskPrompt},
			{"role": "user", "content": "<brief>" + brief + "</brief>\n<message>" + message + "</message>"},
		},
	})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.URL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+g.Key)
	res, err := g.HTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return false, err
	}
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("judge: HTTP %d", res.StatusCode)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return false, fmt.Errorf("judge: %w", err)
	}
	if len(out.Choices) == 0 {
		return false, fmt.Errorf("judge: no reply")
	}
	verdict := strings.ToUpper(strings.TrimSpace(out.Choices[0].Message.Content))
	switch {
	case strings.HasPrefix(verdict, "SAME"):
		return false, nil
	case strings.HasPrefix(verdict, "NEW"):
		return true, nil
	}
	return false, fmt.Errorf("judge: unreadable reply %.80q", verdict)
}
