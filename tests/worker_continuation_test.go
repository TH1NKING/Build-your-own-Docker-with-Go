package workspace_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/executionqueue"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/sandboxsupervisor"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/workerapi"
)

// A lost /next acknowledgement must neither give the Workspace to an idle
// Worker nor replay the preceding Execution. Expiry still requires recovery.
func TestWorkerAPIContinuationRetainsOneOwner(t *testing.T) {
	queue, credentials := workerQueueFixture(t, 700*time.Millisecond, 5*time.Second)
	server := httptest.NewTLSServer(workerapi.NewHandler(queue))
	defer server.Close()
	ctx := t.Context()
	client := func(id string) *workerapi.Client {
		issued, err := credentials.Provision(ctx, id, time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		c, err := workerapi.NewClient(server.URL, issued.Token, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	owner, other := client("owner"), client("other")
	if err := owner.ConfigureCapacity(ctx, 1); err != nil {
		t.Fatal(err)
	}
	parent := executionqueue.Execution{AgentRunID: "chain", ExecutionID: "create", Source: "pass", RunScoped: true, RemainingNS: int64(time.Second)}
	if err := queue.Enqueue(ctx, parent); err != nil {
		t.Fatal(err)
	}
	held, err := owner.Claim(ctx, 0)
	if err != nil || held == nil {
		t.Fatalf("parent claim: %v", err)
	}
	if err := owner.BindSandbox(ctx, *held, "original"); err != nil {
		t.Fatal(err)
	}
	reported := sandboxsupervisor.ExecutePythonResult{ExecutionID: parent.ExecutionID, TerminalReason: "exited",
		ResourceUsage: sandboxsupervisor.ExecutionResourceUsage{WallNS: int64(20 * time.Millisecond)}}
	if err := owner.Complete(ctx, *held, reported); err != nil {
		t.Fatal(err)
	}
	wait, err := owner.Next(ctx, *held, "original")
	if err != nil || wait.Done || wait.Lease != nil {
		t.Fatalf("unexpected response before the decision: %+v %v", wait, err)
	}
	child := executionqueue.Execution{AgentRunID: "chain", ExecutionID: "read", Source: "print('second')",
		PreviousID: parent.ExecutionID, RunScoped: true, RemainingNS: int64(980 * time.Millisecond)}
	if err := queue.Enqueue(ctx, child); err != nil {
		t.Fatal(err)
	}
	if stolen, err := other.Claim(ctx, 0); err != nil || stolen != nil {
		t.Fatalf("general claimant took continuation: %+v, %v", stolen, err)
	}
	_, err = other.Next(ctx, *held, "original")
	requireWorkerStatus(t, err, http.StatusConflict)
	_, err = owner.Next(ctx, *held, "replacement")
	requireWorkerStatus(t, err, http.StatusConflict)
	next, err := owner.Next(ctx, *held, "original")
	if err != nil || next.Lease == nil || next.Lease.ExecutionID != child.ExecutionID || next.Lease.RemainingNS != child.RemainingNS {
		t.Fatalf("transfer: %+v %v", next, err)
	}
	if err := owner.Complete(ctx, *held, reported); err != nil {
		t.Fatalf("idempotent completion: %v", err)
	}
	for {
		record, err := queue.Get(ctx, child.ExecutionID)
		if err != nil {
			t.Fatal(err)
		}
		if record.State == "recovering" {
			break
		}
		if record.State != "leased" {
			t.Fatalf("unexpected state: %s", record.State)
		}
		time.Sleep(20 * time.Millisecond)
	}
	retry, err := owner.Next(ctx, *held, "original")
	if err != nil || retry.Lease == nil || retry.Lease.ExecutionID != child.ExecutionID || retry.Lease.Generation != next.Lease.Generation {
		t.Fatalf("lost ACK changed grant: %+v %v", retry, err)
	}
	requireWorkerStatus(t, owner.Validate(ctx, *retry.Lease), http.StatusConflict)
	if _, err := owner.Recover(ctx, *retry.Lease, "original"); err != nil {
		t.Fatal(err)
	}
	capacity, err := owner.Capacity(ctx)
	if err != nil || capacity.Occupied != 1 || capacity.Available != 0 {
		t.Fatalf("reservation: %+v %v", capacity, err)
	}
	if err := owner.Release(ctx, *retry.Lease); err != nil {
		t.Fatal(err)
	}
}
