package workspace_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
)

type observedRun struct {
	BudgetNS          int64 `json:"budget_ns"`
	ID, State, Reason string
	Attempts          int
	ToolCalls         int   `json:"tool_calls"`
	ExecutionNS       int64 `json:"execution_ns"`
}

func TestOperatorCompetingSubmissionsAndModelCancellation(t *testing.T) {
	_, db := workerCredentialStore(t)
	stopped := make(chan struct{}, 8)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req modelsim.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"partial\"}}]}\n\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
			stopped <- struct{}{}
		case <-time.After(8 * time.Second):
			t.Error("the provider request was not cancelled")
		}
	}))
	t.Cleanup(provider.Close)
	api, _ := startOperator(t, buildControlPlane(t), db, provider.URL)
	c := createConversation(t, api)
	const contenders = 8
	responses := make(chan int, contenders)
	begin := make(chan struct{})
	for i := range contenders {
		go func() {
			<-begin
			resp, err := http.Post(c+"/messages", "application/json", strings.NewReader(fmt.Sprintf(`{"content":"input %d"}`, i)))
			if err != nil {
				t.Error(err)
				responses <- 0
				return
			}
			resp.Body.Close()
			responses <- resp.StatusCode
		}()
	}
	close(begin)
	status := map[int]int{}
	for range contenders {
		status[<-responses]++
	}
	if status[202] != 1 || status[409] != contenders-1 {
		t.Fatalf("concurrent admission: %v", status)
	}
	var runs []observedRun
	operatorRequest(t, "GET", c+"/runs", "", 200, &runs)
	if len(runs) != 1 || runs[0].BudgetNS != (10*time.Minute).Nanoseconds() {
		t.Fatalf("submitted runs: %+v", runs)
	}
	id := runs[0].ID
	readEvents(t, api, id, 0, "delta")
	operatorRequest(t, "POST", api+"/runs/"+id+"/cancel", "{}", 200, nil)
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("model transport remained open")
	}
	waitForState(t, api, id, "cancelled")
	var messages []struct{ Role string }
	operatorRequest(t, "GET", c+"/messages", "", 200, &messages)
	if len(messages) != 1 || messages[0].Role != "user" {
		t.Fatalf("rejected or provisional input persisted: %+v", messages)
	}
}

func createConversation(t *testing.T, api string) string {
	t.Helper()
	var c struct{ ID string }
	operatorRequest(t, "POST", api+"/conversations", "{}", 201, &c)
	return api + "/conversations/" + c.ID
}

func submitMessage(t *testing.T, conversation, content string) observedRun {
	t.Helper()
	var run observedRun
	data, _ := json.Marshal(map[string]string{"content": content})
	operatorRequest(t, "POST", conversation+"/messages", string(data), 202, &run)
	if run.ID == "" {
		t.Fatal("missing Agent Run id")
	}
	return run
}

func waitForState(t *testing.T, api, id, state string) observedRun {
	t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	for {
		var r observedRun
		operatorRequest(t, "GET", api+"/runs/"+id, "", 200, &r)
		if r.ID != id {
			t.Fatalf("run id mismatch: %+v", r)
		}
		if r.State == state {
			return r
		}
		if time.Now().After(deadline) || r.State == "failed" || r.State == "succeeded" || r.State == "cancelled" {
			t.Fatalf("wanted %s, got %+v", state, r)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

type observedEvent struct {
	Cursor                    int64
	Type, Text, State, Reason string
	RunID                     string `json:"run_id"`
	ExecutionID               string `json:"execution_id"`
	At                        time.Time
}

func readEvents(t *testing.T, api, id string, after int64, until string) []observedEvent {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "GET", api+"/runs/"+id+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	if after > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(after, 10))
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE returned HTTP %d, %v", resp.StatusCode, resp.Header)
	}
	var events []observedEvent
	var cursor int64
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(nil, 2<<20)
	for lines.Scan() {
		if value, ok := strings.CutPrefix(lines.Text(), "id: "); ok {
			cursor, err = strconv.ParseInt(value, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
		}
		if value, ok := strings.CutPrefix(lines.Text(), "data: "); ok {
			var e observedEvent
			if err := json.Unmarshal([]byte(value), &e); err != nil {
				t.Fatal(err)
			}
			if cursor <= after || e.RunID != id {
				t.Fatalf("out of order or mixed events: cursor %d after %d, event %+v", cursor, after, e)
			}
			e.Cursor = cursor
			after = cursor
			events = append(events, e)
			if e.Type == until {
				return events
			}
		}
	}
	if lines.Err() != nil || until != "" {
		t.Fatalf("missing %q: %v, %+v", until, lines.Err(), events)
	}
	return events
}

func TestOperatorAsyncRunResumesAfterCursor(t *testing.T) {
	_, db := workerCredentialStore(t)
	var count atomic.Int32
	provider := httptest.NewServer(modelsim.Handler(func(req modelsim.Request) modelsim.Reply {
		if count.Add(1) == 1 {
			return modelsim.Reply{Content: "unfinished", Delay: 400 * time.Millisecond, Truncate: true}
		}
		return modelsim.Reply{Content: req.Messages[len(req.Messages)-1].Content}
	}))
	defer provider.Close()
	api, _ := startOperator(t, buildControlPlane(t), db, provider.URL)
	c := createConversation(t, api)
	r := submitMessage(t, c, "hello")
	head := readEvents(t, api, r.ID, 0, "delta")
	if head[0].Type != "submitted" || head[len(head)-1].Text == "" {
		t.Fatalf("no provisional progress: %+v", head)
	}
	operatorRequest(t, "POST", c+"/messages", `{"content":"conflict"}`, 409, nil)
	var history []struct{ Role, Content string }
	operatorRequest(t, "GET", c+"/messages", "", 200, &history)
	if len(history) != 1 || history[0].Content != "hello" {
		t.Fatalf("conflict or partial text committed: %+v", history)
	}
	tail := readEvents(t, api, r.ID, head[len(head)-1].Cursor, "")
	if len(tail) == 0 || tail[len(tail)-1].State != "succeeded" || count.Load() != 2 {
		t.Fatalf("resumed: %+v, calls=%d", tail, count.Load())
	}
	all := readEvents(t, api, r.ID, 0, "")
	if len(all) != len(head)+len(tail) {
		t.Fatalf("gap on reconnect: %v", all)
	}
	operatorRequest(t, "GET", c+"/messages", "", 200, &history)
	if len(history) != 2 || history[1].Content != "hello" || history[1].Role != "assistant" {
		t.Fatalf("final history: %+v", history)
	}
	next := submitMessage(t, c, "again")
	waitForState(t, api, next.ID, "succeeded")
	var runs []observedRun
	operatorRequest(t, "GET", c+"/runs", "", 200, &runs)
	if len(runs) != 2 || runs[0].ID != r.ID || runs[1].ID != next.ID {
		t.Fatalf("run history: %+v", runs)
	}
	operatorRequest(t, "GET", api+"/runs/"+r.ID+"/events?after=-2", "", 400, nil)
}

func TestOperatorNeverCommitsBrokenStreams(t *testing.T) {
	_, db := workerCredentialStore(t)
	provider := httptest.NewServer(modelsim.Handler(func(req modelsim.Request) modelsim.Reply {
		switch req.Messages[len(req.Messages)-1].Content {
		case "cut":
			return modelsim.Reply{Content: "discard", Truncate: true}
		case "denied":
			return modelsim.Reply{Status: 401}
		default:
			return modelsim.Reply{Malformed: true}
		}
	}))
	defer provider.Close()
	api, _ := startOperator(t, buildControlPlane(t), db, provider.URL)
	for _, tc := range []struct {
		prompt, reason string
		attempts       int
	}{{"cut", "model_attempt_limit", 3}, {"denied", "model_rejected", 1}, {"bad", "model_protocol", 1}} {
		c := createConversation(t, api)
		r := submitMessage(t, c, tc.prompt)
		end := waitForState(t, api, r.ID, "failed")
		if end.Attempts != tc.attempts || end.Reason != tc.reason {
			t.Fatalf("%s: %+v", tc.prompt, end)
		}
		var history []struct{ Role, Content string }
		operatorRequest(t, "GET", c+"/messages", "", 200, &history)
		if len(history) != 1 || history[0].Role != "user" {
			t.Fatalf("partial response committed: %+v", history)
		}
	}
}
