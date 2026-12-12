// Package model implements the installation-wide openai-compatible-v1
// Chat Completions subset. Each call makes exactly one provider request.
package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/jsonobject"
)

type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type ToolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

type Function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type Tool struct {
	Type     string     `json:"type"`
	Function Definition `json:"function"`
}

type Definition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type Client struct {
	endpoint, name, credential string
	http                       *http.Client
}

func New(baseURL, name, credential string) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery ||
		strings.TrimSpace(name) == "" || strings.ContainsAny(credential, "\r\n") {
		return nil, errors.New("invalid Model Provider configuration")
	}
	local := net.ParseIP(u.Hostname()).IsLoopback() || u.Hostname() == "localhost"
	if !local && (u.Scheme != "https" || strings.TrimSpace(credential) == "") || local && u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("remote Model Provider requires HTTPS and a Model Credential")
	}
	// Never follow a redirect with the Model Credential or Conversation.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Client{endpoint: u.JoinPath("chat/completions").String(), name: name, credential: credential, http: client}, nil
}

var ErrProtocol = errors.New("invalid Model Provider response")
var ErrRejected = errors.New("Model Provider rejected request")

type RetryableError struct{ RetryAfter time.Duration }

func (*RetryableError) Error() string { return "Model Provider temporarily unavailable" }

// Complete streams provisional text to delta when supplied. Until this method
// returns successfully the caller must discard all partial text and Tool Calls.
func (c *Client) Complete(ctx context.Context, messages []Message, tools []Tool, delta func(string)) (Message, error) {
	payload, err := json.Marshal(struct {
		Model    string    `json:"model"`
		Messages []Message `json:"messages"`
		Tools    []Tool    `json:"tools,omitempty"`
		Stream   bool      `json:"stream"`
	}{c.name, messages, tools, delta != nil})
	if err != nil {
		return Message{}, ErrProtocol
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return Message{}, ErrRejected
	}
	req.Header.Set("Content-Type", "application/json")
	if c.credential != "" {
		req.Header.Set("Authorization", "Bearer "+c.credential)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Message{}, &RetryableError{}
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 {
		if delay, ok := retryAfter(resp.Header.Get("Retry-After")); ok {
			return Message{}, &RetryableError{delay}
		}
	}
	if resp.StatusCode >= 500 && resp.StatusCode < 600 {
		return Message{}, &RetryableError{}
	}
	if resp.StatusCode != 200 {
		return Message{}, ErrRejected
	}

	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	const maxResponse = 4 << 20
	body := &io.LimitedReader{R: resp.Body, N: maxResponse + 1}
	if delta != nil {
		if media != "text/event-stream" {
			return Message{}, ErrProtocol
		}
		return stream(body, delta)
	}
	if media != "application/json" {
		return Message{}, ErrProtocol
	}
	data, err := io.ReadAll(body)
	if err != nil {
		return Message{}, &RetryableError{}
	}
	var reply struct {
		Choices []struct {
			Message Message `json:"message"`
			Finish  string  `json:"finish_reason"`
		} `json:"choices"`
	}
	if body.N == 0 || decodeResponse(data, &reply) != nil || len(reply.Choices) != 1 {
		return Message{}, ErrProtocol
	}
	choice := reply.Choices[0]
	return validate(choice.Message, choice.Finish)
}

func decodeResponse(data []byte, v any) error {
	if err := jsonobject.Validate(data); err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func retryAfter(s string) (time.Duration, bool) {
	if seconds, err := strconv.ParseUint(s, 10, 32); err == nil {
		return time.Duration(seconds) * time.Second, true
	}
	when, err := http.ParseTime(s)
	if err != nil {
		return 0, false
	}
	return max(0, time.Until(when)), true
}

func validate(m Message, finish string) (Message, error) {
	if m.Role != "assistant" || m.ToolCallID != "" || len(m.Content) > 128<<10 || strings.ContainsRune(m.Content, 0) {
		return Message{}, ErrProtocol
	}
	switch finish {
	case "stop":
		if len(m.ToolCalls) == 0 && strings.TrimSpace(m.Content) != "" {
			return m, nil
		}
	case "tool_calls":
		if len(m.ToolCalls) == 1 {
			call := m.ToolCalls[0]
			args := strings.TrimSpace(call.Function.Arguments)
			if call.Type == "function" && call.ID != "" && len(call.ID) <= 256 && call.Function.Name != "" && len(call.Function.Name) <= 128 &&
				len(args) <= 128<<10 && strings.HasPrefix(args, "{") && json.Valid([]byte(args)) {
				return m, nil
			}
		}
	}
	return Message{}, ErrProtocol
}
