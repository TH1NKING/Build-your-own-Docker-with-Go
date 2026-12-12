package workspace_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/executionqueue"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/model"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/operator"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/sandboxsupervisor"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/workerapi"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Control Plane protocol tests drive an authenticated Worker API client by
// hand to control the order of ACKs, expiry and cancellation. No sweeper runs:
// durable decisions must remain correct even between recovery sweeps.
type reviewPlane struct {
	db        *pgxpool.Pool
	api       string
	worker    *workerapi.Client
	stopLoop  func()
	startLoop func()
}

func reviewServer(t *testing.T, handler http.Handler) *reviewPlane {
	t.Helper()
	return reviewWithWorker(t, handler, nil)
}

func reviewWithWorker(t *testing.T, handler http.Handler, wrap func(http.Handler) http.Handler) *reviewPlane {
	t.Helper()
	ctx := t.Context()
	creds, url := workerCredentialStore(t)
	db, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	client, err := model.New(upstream.URL+"/v1", "fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	app := operator.New(db, client, 10*time.Minute)
	web := httptest.NewServer(app.Handler())
	t.Cleanup(web.Close)
	store, err := executionqueue.NewStoreWithRecovery(url, 600*time.Millisecond, 900*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	workerHandler := workerapi.NewHandler(store)
	if wrap != nil {
		workerHandler = wrap(workerHandler)
	}
	tls := httptest.NewTLSServer(workerHandler)
	t.Cleanup(tls.Close)
	issued, err := creds.Provision(ctx, "review-worker", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	w, err := workerapi.NewClient(tls.URL, issued.Token, tls.Client())
	if err != nil {
		t.Fatal(err)
	}
	p := &reviewPlane{db: db, api: web.URL + "/operator/v1", worker: w}
	p.startLoop = func() {
		loop, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		runner := app
		if p.stopLoop != nil {
			runner = operator.New(db, client, 10*time.Minute)
		}
		go func() { defer close(done); runner.Run(loop) }()
		p.stopLoop = func() { stop(); <-done }
		t.Cleanup(p.stopLoop)
	}
	p.startLoop()
	return p
}

func TestOperatorRecoveryResumesHeldDecision(t *testing.T) {
	for _, outcome := range []string{"answer", "tool", "cancel", "expire"} {
		t.Run(outcome, func(t *testing.T) {
			var requests atomic.Int32
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			p := reviewServer(t, modelsim.Handler(func(r modelsim.Request) modelsim.Reply {
				if requests.Add(1) == 1 {
					return reviewCall()
				}
				entered <- struct{}{}
				select {
				case <-release:
				case <-t.Context().Done():
				}
				if outcome == "tool" {
					reply := reviewCall()
					reply.Call.ID = "call-2"
					return reply
				}
				return modelsim.Reply{Content: "answer after recovery"}
			}))
			c, l := p.claim(t)
			p.report(t, l)
			select {
			case <-entered:
			case <-time.After(4 * time.Second):
				t.Fatal("model did not receive result")
			}
			waitForState(t, p.api, l.AgentRunID, "recovering")
			close(release)
			readEvents(t, p.api, l.AgentRunID, 0, "decision_held")
			p.stopLoop()
			var history []struct{ Role, Content string }
			operatorRequest(t, "GET", c+"/messages", "", 200, &history)
			if len(history) != 1 || history[0].Role != "user" {
				t.Fatalf("answer before recovery: %+v", history)
			}
			switch outcome {
			case "cancel":
				operatorRequest(t, "POST", p.api+"/runs/"+l.AgentRunID+"/cancel", "{}", 200, nil)
				p.startLoop()
				waitForState(t, p.api, l.AgentRunID, "cancelled")
			case "expire":
				p.startLoop()
				end := waitForState(t, p.api, l.AgentRunID, "failed")
				if end.Reason != "worker_lost" {
					t.Fatal(end)
				}
			default:
				if _, err := p.worker.Recover(t.Context(), l, "original"); err != nil {
					t.Fatal(err)
				}
				p.startLoop()
				if outcome == "answer" {
					waitForState(t, p.api, l.AgentRunID, "succeeded")
					operatorRequest(t, "GET", c+"/messages", "", 200, &history)
					if len(history) != 2 || history[1].Content != "answer after recovery" {
						t.Fatalf("lost held answer: %+v", history)
					}
				} else {
					waitForState(t, p.api, l.AgentRunID, "waiting")
					next, err := p.worker.Next(t.Context(), l, "original")
					if err != nil || next.Lease == nil || next.Lease.RemainingNS != int64(10*time.Minute-37*time.Millisecond) {
						t.Fatalf("missing continuation: %+v %v", next, err)
					}
				}
			}
			if requests.Load() != 2 {
				t.Fatalf("repeated a model decision: %d requests", requests.Load())
			}
		})
	}
}

func reviewCall() modelsim.Reply {
	return modelsim.Reply{Call: &model.ToolCall{ID: "call-1", Type: "function", Function: model.Function{
		Name: "execute_python", Arguments: `{"source":"print(37)"}`}}}
}

func (p *reviewPlane) claim(t *testing.T) (string, workerapi.Lease) {
	t.Helper()
	return p.claimSandbox(t, "original")
}

func (p *reviewPlane) claimSandbox(t *testing.T, sandbox string) (string, workerapi.Lease) {
	t.Helper()
	c := createConversation(t, p.api)
	r := submitMessage(t, c, "test")
	l, err := p.worker.Claim(t.Context(), 4*time.Second)
	if err != nil || l == nil || l.AgentRunID != r.ID {
		t.Fatalf("claim: %+v %v", l, err)
	}
	if err := p.worker.BindSandbox(t.Context(), *l, sandbox); err != nil {
		t.Fatal(err)
	}
	return c, *l
}

func reviewResult(l workerapi.Lease) sandboxsupervisor.ExecutePythonResult {
	return sandboxsupervisor.ExecutePythonResult{ExecutionID: l.ExecutionID, TerminalReason: "exited", Stdout: "37\n",
		ResourceUsage: sandboxsupervisor.ExecutionResourceUsage{WallNS: int64(37 * time.Millisecond)}}
}

func (p *reviewPlane) report(t *testing.T, l workerapi.Lease) {
	t.Helper()
	if err := p.worker.Complete(t.Context(), l, reviewResult(l)); err != nil {
		t.Fatal(err)
	}
}

func TestOperatorLostWorkerFencesModel(t *testing.T) {
	for _, action := range []string{"answer", "tool"} {
		t.Run(action, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			p := reviewServer(t, modelsim.Handler(func(req modelsim.Request) modelsim.Reply {
				if req.Messages[len(req.Messages)-1].Role == "user" {
					return reviewCall()
				}
				entered <- struct{}{}
				select {
				case <-release:
				case <-t.Context().Done():
				}
				if action == "tool" {
					return reviewCall()
				}
				return modelsim.Reply{Content: "late answer"}
			}))
			c, l := p.claim(t)
			p.report(t, l)
			select {
			case <-entered:
			case <-time.After(4 * time.Second):
				t.Fatal("second decision never started")
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				list, err := p.worker.Outstanding(t.Context())
				if err != nil || len(list) != 1 || time.Now().After(deadline) {
					t.Fatalf("expected worker_lost: %+v %v", list, err)
				}
				if list[0].State == "worker_lost" {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			close(release)
			var run observedRun
			for {
				operatorRequest(t, "GET", p.api+"/runs/"+l.AgentRunID, "", 200, &run)
				if run.State == "failed" || run.State == "succeeded" || run.ToolCalls > 1 || time.Now().After(deadline) {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if run.State != "failed" || run.Reason != "worker_lost" || run.ToolCalls != 1 || run.ExecutionNS != 37000000 {
				t.Fatalf("Worker API already reports worker_lost, Run=%+v", run)
			}
			var messages []struct{ Role string }
			operatorRequest(t, "GET", c+"/messages", "", 200, &messages)
			if len(messages) != 1 || messages[0].Role != "user" {
				t.Fatalf("published a stale response: %+v", messages)
			}
			events := readEvents(t, p.api, l.AgentRunID, 0, "")
			if events[len(events)-1].Reason != "worker_lost" {
				t.Fatalf("lost outcome: %+v", events)
			}
		})
	}
}

func TestOperatorToolResultUTF8Boundaries(t *testing.T) {
	const limit = 4096
	for _, tc := range []struct {
		name, stdout, stderr, wantOut, wantErr string
		cut                                    bool
	}{
		{"split", strings.Repeat("a", limit-1) + "中", strings.Repeat("b", limit-3) + "🍎", strings.Repeat("a", limit-1), strings.Repeat("b", limit-3), true},
		{"exact", strings.Repeat("中", 1365) + "!", strings.Repeat("🍎", 1024), strings.Repeat("中", 1365) + "!", strings.Repeat("🍎", 1024), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			received := make(chan string, 1)
			p := reviewServer(t, modelsim.Handler(func(r modelsim.Request) modelsim.Reply {
				last := r.Messages[len(r.Messages)-1]
				if last.Role == "user" {
					return reviewCall()
				}
				received <- last.Content
				return modelsim.Reply{Content: "done"}
			}))
			_, lease := p.claim(t)
			res := reviewResult(lease)
			res.Stdout, res.Stderr = tc.stdout, tc.stderr
			if err := p.worker.Complete(t.Context(), lease, res); err != nil {
				t.Fatal(err)
			}
			waitForState(t, p.api, lease.AgentRunID, "succeeded")
			var eventText string
			for _, e := range readEvents(t, p.api, lease.AgentRunID, 0, "") {
				if e.Type == "result" {
					eventText = e.Text
				}
			}
			select {
			case text := <-received:
				if text == "" || text != eventText {
					t.Fatal("model and SSE must see the same tool result")
				}
			default:
				t.Fatal("model did not receive tool output")
			}
			var got sandboxsupervisor.ExecutePythonResult
			if err := json.Unmarshal([]byte(eventText), &got); err != nil {
				t.Fatal(err)
			}
			if got.Stdout != tc.wantOut || got.Stderr != tc.wantErr || got.Truncated != tc.cut || got.StdoutTruncated != tc.cut || got.StderrTruncated != tc.cut {
				t.Fatalf("invalid excerpts, stdout=%d stderr=%d truncated=%t", len(got.Stdout), len(got.Stderr), got.Truncated)
			}
		})
	}
}

func TestOperatorCancelAfterAcknowledgedResult(t *testing.T) {
	p := reviewServer(t, modelsim.Handler(func(modelsim.Request) modelsim.Reply { return reviewCall() }))
	_, l := p.claim(t)
	// Pause the observer so cancellation is guaranteed to precede its next poll.
	p.stopLoop()
	p.report(t, l)
	p.report(t, l)
	path := p.api + "/runs/" + l.AgentRunID
	var before, after observedRun
	operatorRequest(t, "GET", path, "", 200, &before)
	operatorRequest(t, "POST", path+"/cancel", "{}", 200, &after)
	p.report(t, l)
	operatorRequest(t, "POST", path+"/cancel", "{}", 200, &after)
	events := readEvents(t, p.api, l.AgentRunID, 0, "")
	var results, finished int
	for _, e := range events {
		switch e.Type {
		case "result":
			var result sandboxsupervisor.ExecutePythonResult
			if err := json.Unmarshal([]byte(e.Text), &result); err != nil || result.Stdout != "37\n" || result.ExecutionID != l.ExecutionID || finished != 0 {
				t.Fatalf("invalid result: %+v", e)
			}
			results++
		case "finished":
			finished++
		}
	}
	if before.ExecutionNS != 37000000 || after.ExecutionNS != 37000000 || after.State != "cancelled" || results != 1 || finished != 1 {
		t.Fatalf("37 ms acknowledged, before=%+v after=%+v results=%d finished=%d", before, after, results, finished)
	}
}

func TestOperatorLateCancelDoesNotOverrideWorkerLoss(t *testing.T) {
	p := reviewServer(t, modelsim.Handler(func(modelsim.Request) modelsim.Reply { return reviewCall() }))
	_, lease := p.claim(t)
	p.stopLoop()
	p.report(t, lease)
	deadline := time.Now().Add(4 * time.Second)
	for {
		entries, err := p.worker.Outstanding(t.Context())
		if err != nil || len(entries) != 1 || time.Now().After(deadline) {
			t.Fatalf("original reservation: %+v %v", entries, err)
		}
		if entries[0].State == "worker_lost" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	for range 2 {
		var r observedRun
		operatorRequest(t, "POST", p.api+"/runs/"+lease.AgentRunID+"/cancel", "{}", 200, &r)
		if r.State != "failed" || r.Reason != "worker_lost" || r.ExecutionNS != 37000000 {
			t.Fatalf("cancel after deadline: %+v", r)
		}
	}
	events := readEvents(t, p.api, lease.AgentRunID, 0, "")
	if events[len(events)-1].Reason != "worker_lost" {
		t.Fatalf("terminal reason: %+v", events)
	}
}

func TestOperatorRejectsDuplicateModelFieldsBeforeClaim(t *testing.T) {
	const call1 = `[{"index":0,"id":"c1","type":"function","function":{"name":"execute_python","arguments":"{\"source\":\"print(1)\"}"}}]`
	const call2 = `[{"index":0,"id":"c2","type":"function","function":{"name":"execute_python","arguments":"{\"source\":\"print(2)\"}"}}]`
	p := reviewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, `data: {"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":%s,"tool_calls":%s},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n", call1, call2)
	}))
	run := submitMessage(t, createConversation(t, p.api), "test duplicate fields")
	lease, err := p.worker.Claim(t.Context(), 900*time.Millisecond)
	if err != nil || lease != nil {
		t.Fatalf("ambiguous tool reached Worker: %+v %v", lease, err)
	}
	end := waitForState(t, p.api, run.ID, "failed")
	if end.Reason != "model_protocol" || end.ToolCalls != 0 || end.Attempts != 1 {
		t.Fatal(end)
	}
}
