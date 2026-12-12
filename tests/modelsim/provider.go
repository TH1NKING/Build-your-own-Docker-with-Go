// Package modelsim serves deterministic test scenarios over real HTTP.
// Tests decide the reply from the received request, including tool results.
package modelsim

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/model"
)

type Request struct {
	Model    string          `json:"model"`
	Messages []model.Message `json:"messages"`
	Tools    []model.Tool    `json:"tools"`
	Stream   bool            `json:"stream"`
}

type Reply struct {
	Content             string
	Call                *model.ToolCall
	Delay               time.Duration
	Truncate, Malformed bool
	Status              int
	RetryAfter          string
}

func Handler(choose func(Request) Reply) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req Request
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req) != nil || len(req.Messages) == 0 {
			http.Error(w, "missing messages", 400)
			return
		}
		reply := choose(req)
		if reply.Status != 0 {
			if reply.RetryAfter != "" {
				w.Header().Set("Retry-After", reply.RetryAfter)
			}
			http.Error(w, "simulated provider error", reply.Status)
			return
		}
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		if reply.Malformed {
			if req.Stream {
				fmt.Fprint(w, "data: ")
			}
			fmt.Fprint(w, "{invalid\n\n")
			return
		}
		finish := "stop"
		if reply.Call != nil {
			finish = "tool_calls"
		}
		pause := func() bool {
			if reply.Delay <= 0 {
				return true
			}
			select {
			case <-r.Context().Done():
				return false
			case <-time.After(reply.Delay):
				return true
			}
		}
		if !req.Stream {
			if !pause() {
				return
			}
			message := model.Message{Role: "assistant", Content: reply.Content}
			if reply.Call != nil {
				message.ToolCalls = []model.ToolCall{*reply.Call}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}}})
			return
		}
		send := func(delta any, reason any) {
			data, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": reason}}})
			fmt.Fprintf(w, "data: %s\n\n", data)
			_ = http.NewResponseController(w).Flush()
		}
		send(map[string]string{"role": "assistant"}, nil)
		// Split on runes so fixtures with non-ASCII text survive the wire.
		text := []rune(reply.Content)
		if len(text) > 0 {
			send(map[string]string{"content": string(text[:(len(text)+1)/2])}, nil)
		}
		if call := reply.Call; call != nil {
			args := []rune(call.Function.Arguments)
			send(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "type": "function", "id": call.ID,
				"function": map[string]string{"name": call.Function.Name, "arguments": string(args[:len(args)/2])}}}}, nil)
		}
		if !pause() {
			return
		}
		if len(text) > 1 {
			send(map[string]string{"content": string(text[(len(text)+1)/2:])}, nil)
		}
		if call := reply.Call; call != nil {
			args := []rune(call.Function.Arguments)
			send(map[string]any{"tool_calls": []any{map[string]any{"index": 0,
				"function": map[string]string{"arguments": string(args[len(args)/2:])}}}}, nil)
		}
		send(struct{}{}, finish)
		if !reply.Truncate {
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
	})
	return mux
}
