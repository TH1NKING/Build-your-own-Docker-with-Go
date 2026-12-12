package workspace_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
	"github.com/jackc/pgx/v5"
)

func TestOperatorEmptyAndMissingRunHistory(t *testing.T) {
	p := reviewServer(t, modelsim.Handler(func(modelsim.Request) modelsim.Reply { return reviewCall() }))
	var runs []observedRun
	operatorRequest(t, "GET", createConversation(t, p.api)+"/runs", "", 200, &runs)
	if runs == nil || len(runs) != 0 {
		t.Fatalf("expected an empty array, got %#v", runs)
	}
	operatorRequest(t, "GET", p.api+"/conversations/missing/runs", "", 404, nil)
}

func TestOperatorCancelRequiresEmptyObject(t *testing.T) {
	p := reviewServer(t, modelsim.Handler(func(modelsim.Request) modelsim.Reply { return reviewCall() }))
	_, l := p.claim(t)
	before := waitForState(t, p.api, l.AgentRunID, "executing")
	p.stopLoop()
	path := p.api + "/runs/" + l.AgentRunID
	count := func() int {
		var n int
		if err := p.db.QueryRow(t.Context(), "SELECT count(*) FROM control_plane.agent_run_events WHERE run_id=$1", l.AgentRunID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	initial := count()
	for _, body := range []string{"not json", "{{", "null", "", "[]", "1", `{"id":"other"}`, "{} {}", "{} trailing"} {
		operatorRequest(t, "POST", path+"/cancel", body, 400, nil)
	}
	resp, err := http.Post(path+"/cancel", "text/plain", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatal(resp.Status)
	}
	var after observedRun
	operatorRequest(t, "GET", path, "", 200, &after)
	if after != before || count() != initial {
		t.Fatalf("invalid cancellation changed Run or events: %+v", after)
	}
	if err := p.worker.Validate(t.Context(), l); err != nil {
		t.Fatalf("lease withdrawn: %v", err)
	}
	for _, body := range []string{" { } ", "{}"} {
		operatorRequest(t, "POST", path+"/cancel", body, 200, &after)
		if after.State != "cancelled" || after.Reason != "operator_cancelled" || count() != initial+1 {
			t.Fatalf("valid cancellation: %+v", after)
		}
	}
	requireWorkerStatus(t, p.worker.Validate(t.Context(), l), 410)
}

func TestOperatorToolIDsAreUniqueWithinRun(t *testing.T) {
	var calls atomic.Int32
	p := reviewServer(t, modelsim.Handler(func(req modelsim.Request) modelsim.Reply {
		calls.Add(1)
		return reviewCall()
	}))
	// The very same provider ID is legal again in the next Run.
	for range 2 {
		_, l := p.claim(t)
		p.report(t, l)
		for until := time.Now().Add(4 * time.Second); ; {
			next, err := p.worker.Next(t.Context(), l, "original")
			if err != nil || next.Lease != nil || time.Now().After(until) {
				t.Fatalf("a duplicate call must not be leased: %+v %v", next, err)
			}
			if next.Done {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		end := waitForState(t, p.api, l.AgentRunID, "failed")
		if end.Reason != "invalid_tool_call" || end.Attempts != 2 || end.ToolCalls != 1 || end.ExecutionNS != 37000000 {
			t.Fatal(end)
		}
		var steps int
		if err := p.db.QueryRow(t.Context(), "SELECT count(*) FROM control_plane.agent_steps WHERE run_id=$1", l.AgentRunID).Scan(&steps); err != nil || steps != 1 {
			t.Fatalf("steps=%d %v", steps, err)
		}
		if err := p.worker.Release(t.Context(), l); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("provider received %d requests", calls.Load())
	}
}

func TestOperatorRetryAfterOnWire(t *testing.T) {
	for _, status := range []int{503, 502, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			calls := make(chan time.Time, 3)
			var count atomic.Int32
			var earliest time.Time
			p := reviewServer(t, modelsim.Handler(func(modelsim.Request) modelsim.Reply {
				now := time.Now()
				if count.Add(1) == 1 {
					delay := "1"
					earliest = now.Add(time.Second)
					if status == 502 {
						earliest = now.Add(2 * time.Second).Truncate(time.Second)
						delay = earliest.UTC().Format(http.TimeFormat)
					}
					calls <- now
					return modelsim.Reply{Status: status, RetryAfter: delay}
				}
				calls <- now
				return modelsim.Reply{Content: "recovered"}
			}))
			run := submitMessage(t, createConversation(t, p.api), "wait")
			end := waitForState(t, p.api, run.ID, "succeeded")
			if end.Attempts != 2 || count.Load() != 2 {
				t.Fatal(end)
			}
			first, second := <-calls, <-calls
			t.Logf("HTTP %d request interval %v (minimum %v)", status, second.Sub(first), earliest.Sub(first))
			if second.Before(earliest) {
				t.Fatal("retried before Retry-After")
			}
		})
	}
	t.Run("cancel", func(t *testing.T) {
		var requests atomic.Int32
		p := reviewServer(t, modelsim.Handler(func(modelsim.Request) modelsim.Reply {
			requests.Add(1)
			return modelsim.Reply{Status: 503, RetryAfter: "1"}
		}))
		run := submitMessage(t, createConversation(t, p.api), "stop")
		readEvents(t, p.api, run.ID, 0, "model_retry")
		operatorRequest(t, "POST", p.api+"/runs/"+run.ID+"/cancel", "{}", 200, nil)
		time.Sleep(1200 * time.Millisecond)
		end := waitForState(t, p.api, run.ID, "cancelled")
		if end.Attempts != 1 || requests.Load() != 1 {
			t.Fatalf("retried a cancelled attempt: %+v", end)
		}
	})
}

func TestOperatorReplayUsesOnlyCommittedAnswer(t *testing.T) {
	var calls atomic.Int32
	const answer = "结果是 37，已完成。"
	p := reviewServer(t, modelsim.Handler(func(modelsim.Request) modelsim.Reply {
		if calls.Add(1) == 1 {
			return modelsim.Reply{Content: "wrong", Truncate: true}
		}
		return modelsim.Reply{Content: answer}
	}))
	c := createConversation(t, p.api)
	run := submitMessage(t, c, "try twice")
	waitForState(t, p.api, run.ID, "succeeded")
	var text strings.Builder
	retried := false
	events := readEvents(t, p.api, run.ID, 0, "")
	for _, e := range events {
		if e.Type == "model_retry" {
			retried = true
		}
		if e.Type == "delta" {
			if !retried {
				t.Fatal("replayed text from discarded attempt")
			}
			text.WriteString(e.Text)
		}
	}
	if text.String() != answer || calls.Load() != 2 {
		t.Fatalf("replay=%q calls=%d", text.String(), calls.Load())
	}
	tail := readEvents(t, p.api, run.ID, events[1].Cursor, "")
	if !reflect.DeepEqual(tail, events[2:]) {
		t.Fatal("positive cursor changed the replay")
	}
}

func TestOperatorProvisionalTextIsLiveOnly(t *testing.T) {
	bin := buildControlPlane(t)
	for _, action := range []string{"truncate", "cancel", "restart"} {
		t.Run(action, func(t *testing.T) {
			_, db := workerCredentialStore(t)
			provider := httptest.NewServer(modelsim.Handler(func(req modelsim.Request) modelsim.Reply {
				if action == "truncate" {
					return modelsim.Reply{Content: "discard discard", Truncate: true, Delay: 350 * time.Millisecond}
				}
				return modelsim.Reply{Content: "discard discard", Delay: 30 * time.Second}
			}))
			t.Cleanup(provider.Close)
			api, stop := startOperator(t, bin, db, provider.URL)
			c := createConversation(t, api)
			historyPath := strings.TrimPrefix(c, api) + "/messages"
			run := submitMessage(t, c, "test preview")
			head := readEvents(t, api, run.ID, 0, "delta")
			preview := head[len(head)-1]
			if !strings.Contains(preview.Text, "discard") {
				t.Fatalf("no live text: %+v", preview)
			}
			conn, err := pgx.Connect(t.Context(), db)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(t.Context())
			var stored bool
			if err := conn.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM control_plane.agent_run_events
 WHERE run_id=$1 AND position('discard'::bytea IN payload)>0)`, run.ID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored {
				t.Error("provisional content already persisted while streaming")
			}
			if action == "restart" {
				stop()
				api, stop = startOperator(t, bin, db, provider.URL)
			}
			if action == "truncate" {
				end := waitForState(t, api, run.ID, "failed")
				if end.Attempts != 3 || end.Reason != "model_attempt_limit" {
					t.Fatal(end)
				}
			} else {
				operatorRequest(t, "POST", api+"/runs/"+run.ID+"/cancel", "{}", 200, nil)
			}
			before := readEvents(t, api, run.ID, 0, "")
			stop()
			api, _ = startOperator(t, bin, db, provider.URL)
			replay := readEvents(t, api, run.ID, 0, "")
			tail := readEvents(t, api, run.ID, preview.Cursor, "")
			if len(replay) <= len(head) || !reflect.DeepEqual(replay, before) || !reflect.DeepEqual(tail, replay[len(head):]) {
				t.Fatalf("durable cursor mismatch: %v %v %v", before, replay, tail)
			}
			for i, e := range replay {
				if e.Type == "delta" || strings.Contains(e.Text, "discard") {
					t.Fatalf("replayed abandoned text: %+v", e)
				}
				if i < len(head) && head[i].Cursor != e.Cursor {
					t.Fatal("cursor was renumbered")
				}
			}
			var messages []struct{ Role string }
			operatorRequest(t, "GET", api+historyPath, "", 200, &messages)
			if len(messages) != 1 || messages[0].Role != "user" {
				t.Fatalf("partial assistant message: %+v", messages)
			}
		})
	}
}
