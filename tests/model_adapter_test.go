package workspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/model"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
)

func TestModelAdapterRoundTrip(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint("stream=", stream), func(t *testing.T) {
			const arguments = `{"source":"print('结果')"}`
			const toolOutput = `{"stdout":"来自 Python"}`
			provider := httptest.NewServer(modelsim.Handler(func(r modelsim.Request) modelsim.Reply {
				if r.Model != "test" || r.Stream != stream || len(r.Tools) != 1 || r.Tools[0].Function.Name != "execute_python" {
					t.Errorf("bad request: %+v", r)
				}
				last := r.Messages[len(r.Messages)-1]
				if last.Role == "user" && last.Content == "run" {
					return modelsim.Reply{Call: &model.ToolCall{ID: "call_1", Type: "function", Function: model.Function{Name: "execute_python", Arguments: arguments}}}
				}
				if len(r.Messages) != 3 || len(r.Messages[1].ToolCalls) != 1 || r.Messages[1].ToolCalls[0].ID != last.ToolCallID || last.Role != "tool" {
					t.Errorf("unpaired tool result: %+v", r.Messages)
				}
				return modelsim.Reply{Content: last.Content}
			}))
			defer provider.Close()
			client, err := model.New(provider.URL+"/v1/", "test", "")
			if err != nil {
				t.Fatal(err)
			}
			messages := []model.Message{{Role: "user", Content: "run"}}
			tools := []model.Tool{{Type: "function", Function: model.Definition{Name: "execute_python", Parameters: json.RawMessage(`{"type":"object"}`)}}}
			var text strings.Builder
			var delta func(string)
			if stream {
				delta = func(s string) { text.WriteString(s) }
			}
			msg, err := client.Complete(t.Context(), messages, tools, delta)
			if err != nil || len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Arguments != arguments || msg.ToolCalls[0].ID != "call_1" {
				t.Fatalf("Tool Call: %+v %v", msg, err)
			}
			messages = append(messages, msg, model.Message{Role: "tool", ToolCallID: msg.ToolCalls[0].ID, Content: toolOutput})
			answer, err := client.Complete(t.Context(), messages, tools, delta)
			if err != nil || answer.Role != "assistant" || answer.Content != toolOutput || (stream && text.String() != toolOutput) {
				t.Fatalf("tool round trip: %+v %v", answer, err)
			}
		})
	}
}

func TestModelAdapterArgumentByteLimit(t *testing.T) {
	const limit = 128 << 10
	for _, size := range []int{limit, limit + 1} {
		args := strings.Repeat(" ", size-2) + "{}"
		provider := httptest.NewServer(modelsim.Handler(func(modelsim.Request) modelsim.Reply {
			return modelsim.Reply{Call: &model.ToolCall{ID: "c1", Type: "function", Function: model.Function{Name: "execute_python", Arguments: args}}}
		}))
		t.Cleanup(provider.Close)
		client, err := model.New(provider.URL+"/v1", "test", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, delta := range []func(string){nil, func(string) {}} {
			reply, err := client.Complete(t.Context(), []model.Message{{Role: "user", Content: "test"}}, nil, delta)
			if size == limit {
				if err != nil || len(reply.ToolCalls) != 1 || reply.ToolCalls[0].Function.Arguments != args {
					t.Errorf("changed or rejected %d bytes, stream=%t: %v", size, delta != nil, err)
				}
			} else if !errors.Is(err, model.ErrProtocol) || len(reply.ToolCalls) != 0 {
				t.Errorf("accepted %d raw argument bytes, stream=%t: %v", size, delta != nil, err)
			}
		}
	}
}

func TestModelAdapterFailureClasses(t *testing.T) {
	cases := []struct {
		name  string
		reply modelsim.Reply
		retry bool
	}{
		{"authentication", modelsim.Reply{Status: 401}, false},
		{"server", modelsim.Reply{Status: 503}, true},
		{"throttle", modelsim.Reply{Status: 429, RetryAfter: "3"}, true},
		{"invalid-throttle", modelsim.Reply{Status: 429, RetryAfter: "soon"}, false},
		{"malformed", modelsim.Reply{Malformed: true}, false},
		{"incomplete", modelsim.Reply{Content: "partial", Truncate: true}, true},
		{"timeout", modelsim.Reply{Content: "late", Delay: time.Second}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(modelsim.Handler(func(modelsim.Request) modelsim.Reply { return tc.reply }))
			defer provider.Close()
			c, err := model.New(provider.URL+"/v1", "test", "secret-value")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			var provisional string
			msg, err := c.Complete(ctx, []model.Message{{Role: "user", Content: "hi"}}, nil, func(s string) { provisional += s })
			var retry *model.RetryableError
			if err == nil || errors.As(err, &retry) != tc.retry || msg.Content != "" || len(msg.ToolCalls) > 0 || strings.Contains(err.Error(), "secret-value") {
				t.Fatalf("uncommitted response: %+v %v", msg, err)
			}
			if tc.reply.Truncate && provisional != "partial" {
				t.Errorf("missing provisional stream: %q", provisional)
			}
			if tc.name == "throttle" && retry.RetryAfter != 3*time.Second {
				t.Error("Retry-After was lost")
			}
		})
	}
}

func TestModelAdapterWireContract(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				ID string `json:"tool_call_id"`
			}
			Stream bool
		}
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer private" ||
			json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) != 1 || req.Messages[0].ID != "p1" {
			t.Error("request did not match the wire contract")
		}
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			fmt.Fprint(w, ": ping\r\n\r\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\r\n\r\ndata: [DONE]\r\n\r\n")
		} else {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`)
		}
	}))
	defer provider.Close()
	c, err := model.New(provider.URL+"/v1", "test", "private")
	if err != nil {
		t.Fatal(err)
	}
	for _, delta := range []func(string){nil, func(string) {}} {
		msg, err := c.Complete(t.Context(), []model.Message{{Role: "tool", ToolCallID: "p1", Content: "result"}}, nil, delta)
		if err != nil || msg.Content != "hello" {
			t.Fatalf("wire: %+v %v", msg, err)
		}
	}
}

func TestModelAdapterRejectsAmbiguousDecisions(t *testing.T) {
	for _, raw := range []string{
		`{"choices":[],"choices":[{"message":{"role":"assistant","content":"a"},"finish_reason":"stop"}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"a","con\u0074ent":"b"},"finish_reason":"stop"}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"a","CONTENT":"b"},"finish_reason":"stop"}]}`,
		`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{}","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"incomplete"},"finish_reason":"length"}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"a"},"finish_reason":"stop"},{}]}`,
		`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}},{"id":"b"}]},"finish_reason":"tool_calls"}]}`,
		`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"f","arguments":"{"}}]},"finish_reason":"tool_calls"}]}`,
	} {
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, raw)
		}))
		c, err := model.New(provider.URL+"/v1", "test", "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Complete(t.Context(), nil, nil, nil)
		provider.Close()
		if !errors.Is(err, model.ErrProtocol) {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
}

func TestModelAdapterProtectsConfiguration(t *testing.T) {
	for _, url := range []string{"http://remote.example/v1", "https://user:pass@remote.example/v1", "https://remote.example/v1?secret=value", "https://remote.example/v1"} {
		if _, err := model.New(url, "test", ""); err == nil {
			t.Errorf("accepted %s without secure configuration", url)
		}
	}
	destination := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed provider redirect") }))
	defer destination.Close()
	redirect := httptest.NewServer(http.RedirectHandler(destination.URL, 307))
	defer redirect.Close()
	c, err := model.New(redirect.URL+"/v1", "test", "private")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Complete(t.Context(), nil, nil, nil); !errors.Is(err, model.ErrRejected) {
		t.Fatal(err)
	}
}

func TestModelAdapterRejectsAmbiguousStreamChunks(t *testing.T) {
	const validCall = `[{"index":0,"id":"c","type":"function","function":{"name":"execute_python","arguments":"{}"}}]`
	for _, delta := range []string{
		`{"role":"assistant","tool_calls":[],"tool_calls":` + validCall + `}`,
		`{"role":"assistant","tool_calls":[],"tool_\u0063alls":` + validCall + `}`,
		`{"role":"assistant","tool_calls":[],"TOOL_CALLS":` + validCall + `}`,
		`{"role":"assistant","tool_calls":[{"index":1,"index":0,"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}`,
		`{"role":"assistant","tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"g","name":"f","arguments":"{}"}}]}`,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, `data: {"choices":[{"index":0,"delta":%s,"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n", delta)
		}))
		client, err := model.New(server.URL+"/v1", "test", "")
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Complete(t.Context(), nil, nil, func(string) {})
		server.Close()
		if !errors.Is(err, model.ErrProtocol) || len(response.ToolCalls) != 0 {
			t.Fatalf("ambiguous chunk returned a decision: %s, %+v, %v", delta, response, err)
		}
	}
}
