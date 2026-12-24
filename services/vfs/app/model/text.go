package model

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"time"
)

// Text sends a single text completion with the caller's prompt and input.
func (c *Client) Text(ctx context.Context, id, system, input string) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"model": c.stages["llm"].Model,
		"messages": []Message{
			{Role: "system", Content: system},
			{Role: "user", Content: input},
		},
		"stream": true, "temperature": 0, "max_tokens": 2048,
		"reasoning_effort": "none", "chat_template_kwargs": map[string]bool{"enable_thinking": false},
	})
	metrics := make(map[string]any)
	var answer string
	err := c.request(ctx, "llm", "chat/completions", id, "application/json", bytes.NewReader(body), metrics, func(src io.Reader, start time.Time) error {
		var err error
		answer, _, err = readCompletionText(src, false, metrics, start)
		return err
	})
	if err != nil {
		return "", err
	}
	return answer, nil
}
