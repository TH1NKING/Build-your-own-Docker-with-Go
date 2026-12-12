//go:build linux && sandbox_root && profilebundle_root

package workspace_test

import (
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/sandboxsupervisor"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
)

func (lab *agentLab) running(t *testing.T, run string) string {
	t.Helper()
	waitForState(t, lab.api, run, "executing")
	until := time.Now().Add(6 * time.Second)
	for time.Now().Before(until) {
		entries, err := lab.worker.Outstanding(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Lease.AgentRunID != run || e.SandboxID == "" {
				continue
			}
			response, err := lab.local.GetExecutionResult(t.Context(), sandboxsupervisor.GetExecutionResultRequest{
				RequestID: "observe", SandboxID: e.SandboxID, ExecutionID: e.Lease.ExecutionID})
			if err == nil && response.Error != nil && response.Error.Code == sandboxsupervisor.ErrorCodeResultNotReady {
				return e.SandboxID
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no active Python invocation")
	return ""
}

func (lab *agentLab) cancel(t *testing.T, id string) {
	t.Helper()
	for range 2 {
		var r observedRun
		operatorRequest(t, "POST", lab.api+"/runs/"+id+"/cancel", "{}", 200, &r)
		if r.State != "cancelled" || r.Reason != "operator_cancelled" {
			t.Fatalf("cancel: %+v", r)
		}
	}
	events := readEvents(t, lab.api, id, 0, "")
	count := 0
	for _, e := range events {
		if e.Type == "result" {
			t.Fatal("cancelled Execution committed a result")
		}
		if e.Type == "finished" {
			count++
		}
	}
	if count != 1 || events[len(events)-1].State != "cancelled" {
		t.Fatalf("terminal events: %+v", events)
	}
}

func TestWorkerExecutionAgentCancel(t *testing.T) {
	lab := newAgentLab(t, func(r modelsim.Request) modelsim.Reply {
		last := r.Messages[len(r.Messages)-1]
		if last.Role == "user" && strings.HasPrefix(last.Content, "slow") {
			return pythonReply("slow", "import time; time.sleep(30); print('late')", "")
		}
		return sumScenario(r)
	}, "--lease-duration=800ms", "--recovery-window=6s")
	c := createConversation(t, lab.api)
	waiting := submitMessage(t, c, "slow queued")
	waitForState(t, lab.api, waiting.ID, "waiting")
	lab.cancel(t, waiting.ID)
	lab.stopPlane()
	lab.restartPlane()
	lab.cancel(t, waiting.ID)
	if lease, err := lab.worker.Claim(t.Context(), 0); err != nil || lease != nil {
		t.Fatalf("cancelled queue entry was dispatched: %+v %v", lease, err)
	}
	lab.startWorker()
	for _, stage := range []string{"executing", "recovering"} {
		run := submitMessage(t, c, "slow "+stage)
		lab.running(t, run.ID)
		if stage == "recovering" {
			if err := lab.process.Signal(syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}
			waitForState(t, lab.api, run.ID, "recovering")
		}
		start := time.Now()
		lab.cancel(t, run.ID)
		if stage == "recovering" {
			if err := lab.process.Signal(syscall.SIGCONT); err != nil {
				t.Fatal(err)
			}
		}
		lab.cleaned(t)
		lab.cancel(t, run.ID)
		t.Logf("cancel from %s through confirmed release in %v", stage, time.Since(start))
	}
	replacement := submitMessage(t, c, "[49,2]")
	waitForState(t, lab.api, replacement.ID, "succeeded")
	if answer(t, c) != "总和为 51" {
		t.Fatal("cancelled Run blocked its replacement")
	}
	var unchanged observedRun
	operatorRequest(t, "POST", lab.api+"/runs/"+replacement.ID+"/cancel", "{}", 200, &unchanged)
	if unchanged.State != "succeeded" {
		t.Fatal("late cancel overwrote a committed answer")
	}
	lab.cleaned(t)
}

func TestWorkerExecutionAgentRecover(t *testing.T) {
	lab := newAgentLab(t, func(r modelsim.Request) modelsim.Reply {
		last := r.Messages[len(r.Messages)-1]
		if last.Role == "user" {
			return pythonReply("save", `import time,sys
open('numbers.json','x').write(sys.stdin.read())
time.sleep(2.4)
print(3)`, last.Content)
		}
		return sumScenario(r)
	}, "--lease-duration=800ms", "--recovery-window=6s")
	lab.startWorker()
	c := createConversation(t, lab.api)
	run := submitMessage(t, c, "[33,7,-10]")
	original := lab.running(t, run.ID)
	if err := lab.process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	waitForState(t, lab.api, run.ID, "recovering")
	start := time.Now()
	if err := lab.process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	waitForState(t, lab.api, run.ID, "executing")
	t.Logf("Worker resumed to visible executing state in %s", time.Since(start))
	entries, err := lab.worker.Outstanding(t.Context())
	if err != nil || len(entries) != 1 || entries[0].SandboxID != original {
		t.Fatalf("Workspace changed: %+v %v", entries, err)
	}
	end := waitForState(t, lab.api, run.ID, "succeeded")
	if end.Attempts != 3 || end.ToolCalls != 2 || answer(t, c) != "总和为 30" {
		t.Fatalf("recovery: %+v", end)
	}
	lab.cleaned(t)
}

func TestWorkerExecutionAgentWorkerLost(t *testing.T) {
	lab := newAgentLab(t, func(r modelsim.Request) modelsim.Reply {
		if r.Messages[len(r.Messages)-1].Content == "pause" {
			return pythonReply("sleep", "import time; time.sleep(30)", "")
		}
		return sumScenario(r)
	}, "--lease-duration=650ms", "--recovery-window=1100ms")
	lab.startWorker()
	c := createConversation(t, lab.api)
	run := submitMessage(t, c, "pause")
	lab.running(t, run.ID)
	if err := lab.process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	waitForState(t, lab.api, run.ID, "recovering")
	end := waitForState(t, lab.api, run.ID, "failed")
	if end.Reason != "worker_lost" || end.Attempts != 1 || end.ToolCalls != 1 {
		t.Fatalf("worker loss: %+v", end)
	}
	if err := lab.process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	lab.cleaned(t)
	replacement := submitMessage(t, c, "[8,9]")
	waitForState(t, lab.api, replacement.ID, "succeeded")
	if answer(t, c) != "总和为 17" {
		t.Fatal("Worker did not recover for explicit replacement")
	}
	lab.cleaned(t)
}
