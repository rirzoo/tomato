package support

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

const (
	hiveURL      = "https://api-cdn.thehive.ai/api/v3"
	maxHiveReply = 64 << 10 // bytes; a real reply is far smaller
)

// hive is the backup AI: DeepSeek, run by a company called Hive. It is asked
// only when Gemini has no usable answer.
type hive struct {
	key, model, url string
}

func newHive(cfg Config) *hive {
	h := &hive{key: cfg.HiveKey, model: cfg.HiveModel, url: cfg.HiveURL}
	if h.url == "" {
		h.url = hiveURL
	}
	return h
}

// answer returns Hive's answer, or false if the plain answer should be used.
func (h *hive) answer(ctx context.Context, question string, f facts) (string, bool) {
	if h.key == "" {
		return "", false
	}
	// Hive doesn't say that this model can call tools, so we run both
	// ourselves and send the results along with the rules.
	status, err1 := json.Marshal(runTool("get_order_status", f))
	delay, err2 := json.Marshal(runTool("get_delay_reason", f))
	if err := errors.Join(err1, err2); err != nil {
		slog.Warn("could not prepare the facts for Hive", "reason", err)
		return "", false
	}
	toolResults := "get_order_status: " + string(status) + "\nget_delay_reason: " + string(delay)

	text, err := h.chat(ctx, toolResults, "Question from a "+f.Asker+": "+question)
	if err != nil {
		slog.Warn("Hive failed", "reason", err)
		return "", false
	}
	if !trusted(text, f.Stage, toolResults) {
		slog.Warn("Hive's answer didn't match the order", "stage", f.Stage)
		return "", false
	}
	return text, true
}

type hiveMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// chat sends one request. The facts go in the system message and the question
// alone in the user message, so the question can't pass itself off as a fact.
// Its errors never contain the key, the question or Hive's reply.
func (h *hive) chat(ctx context.Context, toolResults, question string) (string, error) {
	body, err := json.Marshal(map[string]any{
		"model": h.model,
		"messages": []hiveMessage{
			{Role: "system", Content: hivePrompt + "\n\nTool results:\n" + toolResults},
			{Role: "user", Content: question},
		},
		"temperature":      0.1,
		"max_tokens":       300,
		"reasoning_effort": "none", // thinking first would take too long
		"stream":           false,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	var reply struct {
		Choices []struct {
			Message      hiveMessage `json:"message"`
			FinishReason string      `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxHiveReply)).Decode(&reply); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("the reply could not be read")
	}
	if len(reply.Choices) == 0 {
		return "", errors.New("the reply was empty")
	}
	if reply.Choices[0].FinishReason == "length" {
		return "", errors.New("the answer was cut off")
	}
	return strings.TrimSpace(reply.Choices[0].Message.Content), nil
}
