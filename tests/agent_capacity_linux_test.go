//go:build linux && sandbox_root && profilebundle_root

package workspace_test

import (
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/sandboxsupervisor"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
)

func TestWorkerExecutionAgentWaitSurvivesRestart(t *testing.T) {
	var requests atomic.Int32
	lab := newAgentLab(t, func(r modelsim.Request) modelsim.Reply {
		requests.Add(1)
		return sumScenario(r)
	})
	c := createConversation(t, lab.api)
	run := submitMessage(t, c, "[2,3,4]")
	head := readEvents(t, lab.api, run.ID, 0, "waiting")
	waiting := head[len(head)-1]
	if waiting.ExecutionID == "" {
		t.Fatal("waiting event missing persisted Execution")
	}
	lab.stopPlane()
	lab.restartPlane()
	restored := waitForState(t, lab.api, run.ID, "waiting")
	if restored.Attempts != 1 || restored.ToolCalls != 1 || requests.Load() != 1 {
		t.Fatalf("waiting work was repeated: %+v", restored)
	}
	lab.startWorker()
	tail := readEvents(t, lab.api, run.ID, waiting.Cursor, "")
	if len(tail) == 0 || tail[0].Type != "executing" || tail[0].ExecutionID != waiting.ExecutionID ||
		tail[len(tail)-1].State != "succeeded" || requests.Load() != 3 || answer(t, c) != "总和为 9" {
		t.Fatalf("resume did not dispatch the stored decision: requests=%d events=%+v", requests.Load(), tail)
	}
	lab.cleaned(t)
	t.Logf("same queued Execution across restart, observed wait %v", tail[0].At.Sub(waiting.At))
}

func TestWorkerExecutionAgentCapacity(t *testing.T) {
	ready := make(chan struct{}, 3)
	release := make(chan struct{})
	lab := newAgentLab(t, func(r modelsim.Request) modelsim.Reply {
		last := r.Messages[len(r.Messages)-1]
		if last.Role == "tool" && last.ToolCallID == "save" {
			ready <- struct{}{}
			select {
			case <-release:
			case <-t.Context().Done():
			}
		}
		return sumScenario(r)
	})
	lab.startWorker()
	inputs := [][]int{{1, 5, 89}, {17, -123}, {50, 11, 2}}
	type task struct{ conversation, run, want string }
	var tasks []task
	start := time.Now()
	for i, numbers := range inputs {
		if i == 2 {
			for range 2 {
				select {
				case <-ready:
				case <-time.After(10 * time.Second):
					t.Fatal("two Sandboxes did not progress independently")
				}
			}
		}
		c := createConversation(t, lab.api)
		data, _ := json.Marshal(numbers)
		run := submitMessage(t, c, string(data))
		sum := 0
		for _, n := range numbers {
			sum += n
		}
		tasks = append(tasks, task{c, run.ID, fmt.Sprintf("总和为 %d", sum)})
	}
	waitForState(t, lab.api, tasks[2].run, "waiting")
	capacity, err := lab.worker.Capacity(t.Context())
	if err != nil || capacity.Occupied != 2 || capacity.Available != 0 {
		t.Fatalf("capacity: %+v %v", capacity, err)
	}
	inventory, err := lab.worker.Outstanding(t.Context())
	if err != nil || len(inventory) != 2 || inventory[0].SandboxID == "" || inventory[0].SandboxID == inventory[1].SandboxID {
		t.Fatalf("distinct live Sandboxes required: %+v %v", inventory, err)
	}
	close(release)
	for _, task := range tasks {
		run := waitForState(t, lab.api, task.run, "succeeded")
		if run.Attempts != 3 || run.ToolCalls != 2 || answer(t, task.conversation) != task.want {
			t.Fatalf("mixed or repeated decisions for %+v: %+v", task, run)
		}
	}
	elapsed := time.Since(start)
	var queued time.Time
	for _, e := range readEvents(t, lab.api, tasks[2].run, 0, "") {
		if e.Type == "waiting" && queued.IsZero() {
			queued = e.At
		}
		if e.Type == "executing" && !queued.IsZero() {
			t.Logf("third Run observed queue wait %v, 3 two-step Runs in %v (%.2f Run/s including capacity barrier)", e.At.Sub(queued), elapsed, 3/elapsed.Seconds())
			break
		}
	}
	lab.cleaned(t)
}

func TestWorkerExecutionAgentColdSandbox(t *testing.T) {
	fixture, identity := unprivilegedWorkerFixture(t)
	client := sandboxsupervisor.NewClient(fixture.socketPath)
	start := time.Now()
	created, err := client.CreateSandbox(t.Context(), sandboxsupervisor.CreateSandboxRequest{RequestID: "start", SandboxID: "cold", ProfileIdentity: identity})
	if err != nil || created.Error != nil || created.Result == nil {
		t.Fatalf("cold CreateSandbox: %+v %v", created.Error, err)
	}
	warm := time.Now()
	destroyed, err := client.DestroySandbox(t.Context(), sandboxsupervisor.DestroySandboxRequest{RequestID: "stop", SandboxID: "cold"})
	if err != nil || destroyed.Error != nil {
		t.Fatalf("DestroySandbox: %+v %v", destroyed.Error, err)
	}
	t.Logf("installed profile: first CreateSandbox RPC %v, DestroySandbox RPC %v", warm.Sub(start), time.Since(warm))
	assertNoResourceCgroups(t)
}

func TestWorkerExecutionAgentResultPressure(t *testing.T) {
	// Two legal Runs, with seven decisions each. Each call reserves 16 MiB
	// before launching, so retaining all prior copies would exceed 128 MiB.
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	lab := agentWithSupervisor(t, func(req modelsim.Request) modelsim.Reply {
		input := req.Messages[1].Content
		n := (len(req.Messages) - 2) / 2
		if n == 4 {
			ready <- struct{}{}
			select {
			case <-release:
			case <-t.Context().Done():
			}
		}
		if n > 0 {
			result, ok := resultFromRequest(req)
			if !ok || result.ExitCode != 0 {
				return modelsim.Reply{Status: 400}
			}
			if n == 7 {
				return modelsim.Reply{Content: result.Stdout}
			}
		}
		return pythonReply(fmt.Sprintf("append_%d", n), `with open("series","a") as f:
    f.write(input())
print(open("series").read())`, input)
	}, []string{"--stdout-bytes=8388608", "--stderr-bytes=8388608"})
	lab.startWorker()
	c1, c2 := createConversation(t, lab.api), createConversation(t, lab.api)
	a, b := submitMessage(t, c1, "x"), submitMessage(t, c2, "y")
	for range 2 {
		select {
		case <-ready:
		case <-time.After(12 * time.Second):
			t.Fatal("Runs could not reach four results each")
		}
	}
	close(release)
	for _, r := range []observedRun{a, b} {
		end := waitForState(t, lab.api, r.ID, "succeeded")
		if end.ToolCalls != 7 || end.Attempts != 8 {
			t.Fatalf("unexpected pressure Run: %+v", end)
		}
	}
	if answer(t, c1) != "xxxxxxx\n" || answer(t, c2) != "yyyyyyy\n" {
		t.Fatal("Workspace content changed across handoffs")
	}
	lab.cleaned(t)
}

// Fill the entire store with standalone snapshots. A managed Run must
// keep its lease and retry admission only after an explicit pre-launch refusal.
func TestWorkerExecutionAgentWaitsForResultSpace(t *testing.T) {
	lab := agentWithSupervisor(t, sumScenario, []string{"--stdout-bytes=8388608", "--stderr-bytes=8388608"}, "--lease-duration=900ms")
	ctx := t.Context()
	created, err := lab.local.CreateSandbox(ctx, sandboxsupervisor.CreateSandboxRequest{RequestID: "create", SandboxID: "holder", ProfileIdentity: lab.identity})
	if err != nil || created.Error != nil {
		t.Fatalf("create: %+v %v", created.Error, err)
	}
	for i := range 8 {
		id := fmt.Sprintf("held-%d", i)
		res, err := lab.local.ExecutePython(ctx, sandboxsupervisor.ExecutePythonRequest{RequestID: id, SandboxID: "holder", ExecutionID: id, Source: "print(7)"})
		if err != nil || res.Error != nil || res.Result == nil || res.Result.Stdout != "7\n" {
			t.Fatalf("fill: %+v %v", res, err)
		}
	}
	checkRejected := func(id string, code sandboxsupervisor.ErrorCode) {
		t.Helper()
		res, err := lab.local.ExecutePython(ctx, sandboxsupervisor.ExecutePythonRequest{RequestID: "check", SandboxID: "holder", ExecutionID: id, Source: "raise AssertionError()"})
		if err != nil || res.Result != nil || res.Error == nil || res.Error.Code != code {
			t.Fatalf("expected %s, got %+v %v", code, res, err)
		}
	}
	checkRejected("overflow", sandboxsupervisor.ErrorCodeResultCapacity)
	lab.startWorker()
	c := createConversation(t, lab.api)
	waitWhileFull := func(run observedRun) {
		t.Helper()
		waitForState(t, lab.api, run.ID, "executing")
		// Wait for renewal while capacity is exhausted. A stopped Worker or
		// a failed Run cannot satisfy this condition.
		until := time.Now().Add(5 * time.Second)
		var first time.Time
		for {
			entries, err := lab.worker.Outstanding(ctx)
			if err != nil || len(entries) != 1 || entries[0].Lease.AgentRunID != run.ID || time.Now().After(until) {
				t.Fatalf("lost reservation: %+v %v", entries, err)
			}
			if first.IsZero() {
				first = entries[0].Lease.ExpiresAt
			}
			if entries[0].Lease.ExpiresAt.After(first.Add(350 * time.Millisecond)) {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	// Cancelling a waiter must not charge a Workload or evict the
	// unacknowledged snapshots belonging to the other Sandbox.
	cancelled := submitMessage(t, c, "[12,8]")
	waitWhileFull(cancelled)
	var endCancel observedRun
	operatorRequest(t, "POST", lab.api+"/runs/"+cancelled.ID+"/cancel", "{}", 200, &endCancel)
	if endCancel.State != "cancelled" || endCancel.ExecutionNS != 0 {
		t.Fatalf("cancelled waiter: %+v", endCancel)
	}
	for _, e := range readEvents(t, lab.api, cancelled.ID, 0, "") {
		if e.Type == "result" {
			t.Fatal("executed while the result pool was full")
		}
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		capacity, err := lab.worker.Capacity(ctx)
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("cancelled waiter retained a slot: %+v %v", capacity, err)
		}
		if capacity.Occupied == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	checkRejected("still-full", sandboxsupervisor.ErrorCodeResultCapacity)
	run := submitMessage(t, c, "[4,9,-6]")
	waitWhileFull(run)
	for range 2 {
		if err := lab.local.AcknowledgeResult(ctx, sandboxsupervisor.AcknowledgeResultRequest{RequestID: "ack", SandboxID: "holder", ExecutionID: "held-0"}); err != nil {
			t.Fatal(err)
		}
	}
	checkRejected("held-0", sandboxsupervisor.ErrorCodeExecutionExists)
	dropped, err := lab.local.GetExecutionResult(ctx, sandboxsupervisor.GetExecutionResultRequest{RequestID: "read-acked", SandboxID: "holder", ExecutionID: "held-0"})
	if err != nil || dropped.Error == nil || dropped.Error.Code != sandboxsupervisor.ErrorCodeResultNotFound {
		t.Fatalf("acknowledged local bytes still present: %+v %v", dropped, err)
	}
	original, err := lab.local.GetExecutionResult(ctx, sandboxsupervisor.GetExecutionResultRequest{RequestID: "read", SandboxID: "holder", ExecutionID: "held-1"})
	if err != nil || original.Result == nil || original.Result.Stdout != "7\n" {
		t.Fatalf("evicted unacknowledged result: %+v %v", original, err)
	}
	end := waitForState(t, lab.api, run.ID, "succeeded")
	if end.ToolCalls != 2 || end.Attempts != 3 || answer(t, c) != "总和为 7" {
		t.Fatalf("capacity retry: %+v", end)
	}
	destroyed, err := lab.local.DestroySandbox(ctx, sandboxsupervisor.DestroySandboxRequest{RequestID: "destroy", SandboxID: "holder"})
	if err != nil || destroyed.Error != nil {
		t.Fatalf("destroy: %+v %v", destroyed.Error, err)
	}
	lab.cleaned(t)
}
