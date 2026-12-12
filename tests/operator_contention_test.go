package workspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/workerapi"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/workercredential"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
	"github.com/jackc/pgx/v5"
)

// Arrange contention without writing state, generations or timestamps. Wait for
// a real PostgreSQL lock dependency before crossing any deadline.
func (p *reviewPlane) block(t *testing.T, sql string, args ...any) pgx.Tx {
	t.Helper()
	tx, err := p.db.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
	return tx
}

func waitForLock(t *testing.T, tx pgx.Tx) {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for {
		var blocked bool
		err := tx.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks
    WHERE NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		if time.Now().After(until) {
			t.Fatal("no request reached the blocking lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func unblock(t *testing.T, tx pgx.Tx) {
	t.Helper()
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (p *reviewPlane) waitReservation(t *testing.T, state string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		rows, err := p.worker.Outstanding(t.Context())
		if err != nil || len(rows) != 1 || time.Now().After(deadline) {
			t.Fatalf("want %s, got %+v %v", state, rows, err)
		}
		if rows[0].State == state {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestOperatorIndependentHeartbeats(t *testing.T) {
	ctx := t.Context()
	p := reviewServer(t, modelsim.Handler(func(r modelsim.Request) modelsim.Reply {
		if r.Messages[len(r.Messages)-1].Role == "tool" {
			return modelsim.Reply{Content: "done"}
		}
		return reviewCall()
	}))
	if err := p.worker.ConfigureCapacity(ctx, 2); err != nil {
		t.Fatal(err)
	}
	_, a := p.claimSandbox(t, "one")
	_, b := p.claimSandbox(t, "two")
	waitForState(t, p.api, b.AgentRunID, "executing")
	tx := p.block(t, "SELECT id FROM control_plane.agent_runs WHERE id=$1 FOR UPDATE", a.AgentRunID)
	report := make(chan error, 1)
	go func() { report <- p.worker.Complete(ctx, a, reviewResult(a)) }()
	waitForLock(t, tx)
	// Keep both leases alive past the original recovery window. A's report
	// must not hold a credential or an Execution while waiting for its Run.
	for range 12 {
		beat, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		auth, err := p.worker.Heartbeat(beat, b, "two")
		cancel()
		if err != nil || !auth.Lease.ExpiresAt.After(b.ExpiresAt) {
			t.Fatalf("B cannot renew during A's report: %+v %v", auth, err)
		}
		if _, err := p.worker.Heartbeat(ctx, a, "one"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(140 * time.Millisecond)
	}
	waitForState(t, p.api, b.AgentRunID, "executing")
	unblock(t, tx)
	if err := <-report; err != nil {
		t.Fatal(err)
	}
	p.report(t, a)
	end := waitForState(t, p.api, a.AgentRunID, "succeeded")
	var results int
	for _, e := range readEvents(t, p.api, a.AgentRunID, 0, "") {
		if e.Type == "result" {
			results++
		}
	}
	if end.ExecutionNS != 37000000 || end.Attempts != 2 || results != 1 {
		t.Fatalf("replayed report: %+v, results=%d", end, results)
	}
	p.report(t, b)
	waitForState(t, p.api, b.AgentRunID, "succeeded")
}

func TestOperatorRevocationWhileReportWaits(t *testing.T) {
	p := reviewServer(t, modelsim.Handler(func(modelsim.Request) modelsim.Reply { return reviewCall() }))
	_, l := p.claim(t)
	tx := p.block(t, "SELECT id FROM control_plane.agent_runs WHERE id=$1 FOR UPDATE", l.AgentRunID)
	report := make(chan error, 1)
	go func() { report <- p.worker.Complete(t.Context(), l, reviewResult(l)) }()
	waitForLock(t, tx)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	creds := workercredential.NewStore(p.db.Config().ConnString())
	if err := creds.Revoke(ctx, "review-worker"); err != nil {
		t.Fatal(err)
	}
	unblock(t, tx)
	var status *workerapi.HTTPError
	if err := <-report; !errors.As(err, &status) || status.StatusCode != 401 {
		t.Fatalf("revoked report: %v", err)
	}
	var r observedRun
	operatorRequest(t, "GET", p.api+"/runs/"+l.AgentRunID, "", 200, &r)
	if r.ExecutionNS != 0 {
		t.Fatalf("charged a revoked report: %+v", r)
	}
}

func TestOperatorReportCannotOutliveReservation(t *testing.T) {
	p := reviewServer(t, modelsim.Handler(func(modelsim.Request) modelsim.Reply { return reviewCall() }))
	_, l := p.claim(t)
	waitForState(t, p.api, l.AgentRunID, "executing")
	p.stopLoop()
	// A budget-exhausting result closes the reservation in the same transaction.
	// An event INSERT may still be waiting after the result UPDATE.
	tx := p.block(t, "LOCK TABLE control_plane.agent_run_events IN SHARE MODE")
	res := reviewResult(l)
	res.ResourceUsage.WallNS = l.RemainingNS
	res.TerminalReason, res.ExitCode = "timed_out", -1
	report := make(chan error, 1)
	go func() { report <- p.worker.Complete(t.Context(), l, res) }()
	waitForLock(t, tx)
	p.waitReservation(t, "worker_lost")
	unblock(t, tx)
	requireWorkerStatus(t, <-report, http.StatusConflict)
	p.startLoop()
	end := waitForState(t, p.api, l.AgentRunID, "failed")
	if end.ExecutionNS != 0 || end.Reason != "worker_lost" {
		t.Fatalf("stale result escaped rollback: %+v", end)
	}
	for _, e := range readEvents(t, p.api, l.AgentRunID, 0, "") {
		if e.Type == "result" {
			t.Fatal("stale result event")
		}
	}
}

func TestOperatorIndependentHeartbeatDuringStepUpdate(t *testing.T) {
	ctx := t.Context()
	p := reviewServer(t, modelsim.Handler(func(modelsim.Request) modelsim.Reply { return reviewCall() }))
	if err := p.worker.ConfigureCapacity(ctx, 2); err != nil {
		t.Fatal(err)
	}
	_, a := p.claimSandbox(t, "one")
	_, b := p.claimSandbox(t, "two")
	p.stopLoop()
	tx := p.block(t, "SELECT execution_id FROM control_plane.agent_steps WHERE execution_id=$1 FOR UPDATE", a.ExecutionID)
	if _, err := p.worker.Heartbeat(ctx, a, "one"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- p.worker.Complete(ctx, a, reviewResult(a)) }()
	waitForLock(t, tx)
	beat, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	if _, err := p.worker.Heartbeat(beat, b, "two"); err != nil {
		t.Fatalf("slot B during A's update: %v", err)
	}
	unblock(t, tx)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	p.report(t, a)
	var r observedRun
	operatorRequest(t, "GET", p.api+"/runs/"+a.AgentRunID, "", 200, &r)
	if r.ExecutionNS != 37000000 {
		t.Fatalf("duplicate charge: %+v", r)
	}
}

func TestOperatorRenewAfterLockWait(t *testing.T) {
	for _, mode := range []string{"heartbeat", "recover", "heartbeat-in-window", "heartbeat-write", "recover-write"} {
		t.Run(mode, func(t *testing.T) {
			p := reviewServer(t, modelsim.Handler(func(modelsim.Request) modelsim.Reply { return reviewCall() }))
			_, l := p.claim(t)
			waitForState(t, p.api, l.AgentRunID, "executing")
			p.stopLoop()
			recovering := strings.HasPrefix(mode, "recover")
			if recovering {
				p.waitReservation(t, "recovering")
			}
			var tx pgx.Tx
			if strings.HasSuffix(mode, "-write") {
				// A SHARE table lock admits SELECT FOR UPDATE but holds
				// the following UPDATE until the original grant expires.
				tx = p.block(t, "LOCK TABLE control_plane.executions IN SHARE MODE")
			} else {
				tx = p.block(t, "SELECT id FROM control_plane.executions WHERE id=$1 FOR UPDATE", l.ExecutionID)
			}
			renew := p.worker.Heartbeat
			if recovering {
				renew = p.worker.Recover
			}
			result := make(chan error, 1)
			go func() { _, err := renew(t.Context(), l, "original"); result <- err }()
			waitForLock(t, tx)
			var before string
			if err := tx.QueryRow(t.Context(), "SELECT effective_state FROM control_plane.execution_status WHERE id=$1", l.ExecutionID).Scan(&before); err != nil {
				t.Fatal(err)
			}
			if before != "leased" && !(recovering && before == "recovering") {
				t.Fatalf("request arrived late: %s", before)
			}
			want := "worker_lost"
			if mode == "heartbeat-in-window" {
				want = "recovering"
			}
			for until := time.Now().Add(4 * time.Second); ; {
				var state string
				err := tx.QueryRow(t.Context(), "SELECT effective_state FROM control_plane.execution_status WHERE id=$1", l.ExecutionID).Scan(&state)
				if err != nil || time.Now().After(until) {
					t.Fatalf("before unlock: %s %v", state, err)
				}
				if state == want {
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
			unblock(t, tx)
			var status *workerapi.HTTPError
			if err := <-result; !errors.As(err, &status) || status.StatusCode != http.StatusConflict {
				t.Fatalf("renewed after %s: %v", want, err)
			}
			p.waitReservation(t, want)
			if want == "recovering" {
				if _, err := p.worker.Recover(t.Context(), l, "original"); err != nil {
					t.Fatal(err)
				}
				p.waitReservation(t, "leased")
			}
		})
	}
}

func (p *reviewPlane) requestCancel(t *testing.T, run string) <-chan observedRun {
	t.Helper()
	cancelled := make(chan observedRun, 1)
	go func() {
		var r observedRun
		resp, err := http.Post(p.api+"/runs/"+run+"/cancel", "application/json", strings.NewReader("{}"))
		if err == nil {
			defer resp.Body.Close()
			err = json.NewDecoder(resp.Body).Decode(&r)
		}
		if err != nil {
			t.Error(err)
		}
		cancelled <- r
	}()
	return cancelled
}

// Hold the first writer inside its event INSERT. The other transaction
// contends for the same Run. Neither order can leave a partial charge.
func TestOperatorContendedReportAndCancel(t *testing.T) {
	for _, first := range []string{"report", "cancel"} {
		t.Run(first, func(t *testing.T) {
			p := reviewServer(t, modelsim.Handler(func(modelsim.Request) modelsim.Reply { return reviewCall() }))
			_, l := p.claim(t)
			waitForState(t, p.api, l.AgentRunID, "executing")
			p.stopLoop()
			tx := p.block(t, "LOCK TABLE control_plane.agent_run_events IN SHARE MODE")
			report := make(chan error, 1)
			var cancelled <-chan observedRun
			send := func() { report <- p.worker.Complete(t.Context(), l, reviewResult(l)) }
			if first == "report" {
				go send()
			} else {
				cancelled = p.requestCancel(t, l.AgentRunID)
			}
			waitForLock(t, tx)
			if first == "report" {
				cancelled = p.requestCancel(t, l.AgentRunID)
			} else {
				go send()
			}
			for deadline := time.Now().Add(3 * time.Second); ; {
				var waiting bool
				err := tx.QueryRow(t.Context(), `SELECT EXISTS (SELECT FROM pg_locks a JOIN pg_locks b
				    ON a.pid=ANY(pg_blocking_pids(b.pid)) WHERE NOT a.granted AND NOT b.granted
				    AND pg_backend_pid()=ANY(pg_blocking_pids(a.pid)))`).Scan(&waiting)
				if err != nil || time.Now().After(deadline) {
					t.Fatalf("missing second writer: %v", err)
				}
				if waiting {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			unblock(t, tx)
			end, err := <-cancelled, <-report
			want := 0
			if first == "report" {
				if err != nil {
					t.Fatal(err)
				}
				p.report(t, l)
				want = 1
			} else {
				requireWorkerStatus(t, err, http.StatusGone)
			}
			results, finished := 0, 0
			for _, e := range readEvents(t, p.api, l.AgentRunID, 0, "") {
				if e.Type == "result" {
					results++
				}
				if e.Type == "finished" {
					finished++
				}
			}
			if end.State != "cancelled" || end.ExecutionNS != int64(want)*37000000 || results != want || finished != 1 {
				t.Fatalf("end=%+v results=%d finished=%d", end, results, finished)
			}
		})
	}
}

func TestOperatorLostWhilePreviewIsBlocked(t *testing.T) {
	ready, send, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	p := reviewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			modelsim.Handler(func(modelsim.Request) modelsim.Reply { return reviewCall() }).ServeHTTP(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		close(ready)
		select {
		case <-send:
		case <-t.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"role":"assistant","content":"preview"}}]}`+"\n\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
			close(stopped)
		case <-t.Context().Done():
		}
	}))
	_, l := p.claim(t)
	p.report(t, l)
	select {
	case <-ready:
	case <-time.After(4 * time.Second):
		t.Fatal("missing streaming request")
	}
	tx := p.block(t, "LOCK TABLE control_plane.agent_run_events IN SHARE MODE")
	close(send)
	waitForLock(t, tx)
	p.waitReservation(t, "worker_lost")
	unblock(t, tx)
	end := waitForState(t, p.api, l.AgentRunID, "failed")
	if end.Reason != "worker_lost" {
		t.Fatal(end)
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("terminal Run left the provider transport open")
	}
}

func TestOperatorPublishAfterLockWait(t *testing.T) {
	for _, tc := range []struct{ action, table string }{
		{"answer", "messages"}, {"tool", "agent_steps"}, {"cancel", "agent_run_events"}, {"hold", "messages"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			ctx := t.Context()
			ready, reply := make(chan struct{}, 1), make(chan struct{})
			var calls atomic.Int32
			p := reviewServer(t, modelsim.Handler(func(r modelsim.Request) modelsim.Reply {
				if calls.Add(1) == 1 {
					return reviewCall()
				}
				ready <- struct{}{}
				select {
				case <-reply:
				case <-ctx.Done():
				}
				if tc.action == "tool" {
					r := reviewCall()
					r.Call.ID = "second"
					return r
				}
				return modelsim.Reply{Content: "complete reply"}
			}))
			c, l := p.claim(t)
			p.report(t, l)
			select {
			case <-ready:
			case <-time.After(4 * time.Second):
				t.Fatal("missing second decision")
			}
			tx := p.block(t, "LOCK TABLE control_plane."+tc.table+" IN SHARE MODE")
			var cancelled <-chan observedRun
			if tc.action == "cancel" {
				cancelled = p.requestCancel(t, l.AgentRunID)
			} else {
				close(reply)
			}
			waitForLock(t, tx)
			rows, err := p.worker.Outstanding(ctx)
			if err != nil || len(rows) != 1 || rows[0].State != "leased" {
				t.Fatalf("publication did not start with a live lease: %+v %v", rows, err)
			}
			if tc.action == "hold" {
				p.waitReservation(t, "recovering")
				unblock(t, tx)
				readEvents(t, p.api, l.AgentRunID, 0, "decision_held")
				var messages []struct{ Content string }
				operatorRequest(t, "GET", c+"/messages", "", 200, &messages)
				if len(messages) != 1 {
					t.Fatal("published during recovery")
				}
				if _, err := p.worker.Recover(ctx, l, "original"); err != nil {
					t.Fatal(err)
				}
				waitForState(t, p.api, l.AgentRunID, "succeeded")
				operatorRequest(t, "GET", c+"/messages", "", 200, &messages)
				if len(messages) != 2 || messages[1].Content != "complete reply" || calls.Load() != 2 {
					t.Fatalf("messages=%+v requests=%d", messages, calls.Load())
				}
				return
			}
			p.waitReservation(t, "worker_lost")
			unblock(t, tx)
			if tc.action == "cancel" {
				r := <-cancelled
				close(reply)
				if r.State != "failed" || r.Reason != "worker_lost" {
					t.Fatalf("late cancellation: %+v", r)
				}
			}
			end := waitForState(t, p.api, l.AgentRunID, "failed")
			var history []struct{ Role string }
			operatorRequest(t, "GET", c+"/messages", "", 200, &history)
			if end.Reason != "worker_lost" || end.ExecutionNS != 37000000 || end.ToolCalls != 1 || len(history) != 1 {
				t.Fatalf("after worker_lost: %+v history=%+v", end, history)
			}
			p.waitReservation(t, "worker_lost")
			var tools, finished int
			for _, e := range readEvents(t, p.api, l.AgentRunID, 0, "") {
				switch e.Type {
				case "tool_call":
					tools++
				case "finished":
					finished++
				}
			}
			if tools != 1 || finished != 1 || calls.Load() != 2 {
				t.Fatalf("tools=%d terminal events=%d requests=%d", tools, finished, calls.Load())
			}
		})
	}
}
