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
