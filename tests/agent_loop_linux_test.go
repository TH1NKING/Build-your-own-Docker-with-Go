//go:build linux && sandbox_root && profilebundle_root

package workspace_test

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
)

// The simulator never computes the sum. Only the first invocation gets the
// data. The next invocation has to find the file in the original Workspace.
func sumScenario(r modelsim.Request) modelsim.Reply {
	last := r.Messages[len(r.Messages)-1]
	if last.Role == "user" {
		return pythonReply("save", `import json, sys
values = json.load(sys.stdin)
assert isinstance(values,list) and all(type(n) is int for n in values)
with open("numbers.json", "x") as f:
    json.dump(values, f)
print(len(values))`, last.Content)
	}
	result, ok := resultFromRequest(r)
	if !ok || result.ExitCode != 0 || result.TerminalReason != "exited" {
		return modelsim.Reply{Status: 400}
	}
	switch last.ToolCallID {
	case "save":
		if _, err := strconv.Atoi(strings.TrimSpace(result.Stdout)); err != nil {
			return modelsim.Reply{Status: 400}
		}
		return pythonReply("sum", `import json
with open("numbers.json") as f:
    print(sum(json.load(f)))`, "")
	case "sum":
		return modelsim.Reply{Content: "总和为 " + strings.TrimSpace(result.Stdout)}
	default:
		return modelsim.Reply{Status: 400}
	}
}

func TestWorkerExecutionAgentModelAttemptCeiling(t *testing.T) {
	var requests atomic.Int32
	lab := newAgentLab(t, func(r modelsim.Request) modelsim.Reply {
		n := requests.Add(1)
		reply := pythonReply(fmt.Sprintf("request_%d", n),
			"import os\nprint(len(os.listdir('.')))\nopen('step-'+input(),'x').close()", strconv.Itoa(int(n)))
		// Two complete-looking but unterminated tool streams per decision.
		reply.Truncate = n%3 != 0
		return reply
	})
	lab.startWorker()
	run := submitMessage(t, createConversation(t, lab.api), "retry interrupted decisions")
	end := waitForState(t, lab.api, run.ID, "failed")
	if end.Reason != "model_attempt_limit" || requests.Load() != 12 || end.Attempts != 12 || end.ToolCalls != 4 {
		t.Fatalf("attempt ceiling: %+v, requests=%d", end, requests.Load())
	}
	results := 0
	for _, e := range readEvents(t, lab.api, run.ID, 0, "") {
		if e.Type != "result" {
			continue
		}
		var result struct{ Stdout string }
		if err := json.Unmarshal([]byte(e.Text), &result); err != nil || strings.TrimSpace(result.Stdout) != strconv.Itoa(results) {
			t.Fatalf("a partial decision changed the Workspace: %s", e.Text)
		}
		results++
	}
	if results != 4 {
		t.Fatalf("accepted %d complete decisions, want 4", results)
	}
	lab.cleaned(t)
}

func TestWorkerExecutionAgentBudget(t *testing.T) {
	const budget = 1200 * time.Millisecond
	lab := newAgentLab(t, func(r modelsim.Request) modelsim.Reply {
		last := r.Messages[len(r.Messages)-1]
		if last.Role == "user" {
			reply := pythonReply("first", "import time; time.sleep(0.12); print(1)", "")
			// Provider latency alone exceeds the Run's Execution budget.
			reply.Delay = budget + 50*time.Millisecond
			return reply
		}
		res, ok := resultFromRequest(r)
		if !ok {
			return modelsim.Reply{Status: 400}
		}
		if last.ToolCallID == "first" && res.ExitCode == 0 {
			return pythonReply("failed", "import time; time.sleep(0.12); raise ValueError('correct me')", "")
		}
		if last.ToolCallID == "failed" && res.ExitCode != 0 {
			return pythonReply("long", "import time; time.sleep(4)", "")
		}
		return modelsim.Reply{Content: "unexpected extra decision"}
	}, "--run-execution-budget="+budget.String())
	lab.startWorker()
	run := submitMessage(t, createConversation(t, lab.api), "three timed executions")
	end := waitForState(t, lab.api, run.ID, "failed")
	var elapsed []time.Duration
	events := readEvents(t, lab.api, run.ID, 0, "")
	for _, e := range events {
		if e.Type != "result" {
			continue
		}
		var result struct {
			Reason string `json:"terminal_reason"`
			Usage  struct {
				WallNS        int64  `json:"wall_ns"`
				CPUUsec       uint64 `json:"cpu_usec"`
				ThrottledUsec uint64 `json:"cpu_throttled_usec"`
			} `json:"resource_usage"`
		}
		if err := json.Unmarshal([]byte(e.Text), &result); err != nil {
			t.Fatal(err)
		}
		elapsed = append(elapsed, time.Duration(result.Usage.WallNS))
		t.Logf("step %d: %s, wall=%v CPU=%v throttled=%v", len(elapsed), result.Reason,
			time.Duration(result.Usage.WallNS), time.Duration(result.Usage.CPUUsec)*time.Microsecond,
			time.Duration(result.Usage.ThrottledUsec)*time.Microsecond)
		if len(elapsed) == 3 && result.Reason != "timed_out" {
			t.Fatalf("remaining time was not enforced: %s", result.Reason)
		}
	}
	if end.Reason != "execution_time_limit" || end.ToolCalls != 3 || end.Attempts != 3 || end.ExecutionNS != budget.Nanoseconds() {
		t.Fatalf("cumulative Execution budget: %+v", end)
	}
	if len(elapsed) != 3 || elapsed[0] < 120*time.Millisecond || elapsed[1] < 120*time.Millisecond || elapsed[0]+elapsed[1]+elapsed[2] != budget || events[len(events)-1].Reason != end.Reason {
		t.Fatalf("missing charge or terminal reason: %v", elapsed)
	}
	t.Logf("charges for success, failure, time limit: %v", elapsed)
	lab.cleaned(t)
}

func TestWorkerExecutionAgentLoop(t *testing.T) {
	lab := newAgentLab(t, sumScenario)
	lab.startWorker()
	c := createConversation(t, lab.api)
	for _, numbers := range [][]int{{8, -3, 21, 5}, {-12, 0, 4}} {
		data, _ := json.Marshal(numbers)
		want := 0
		for _, n := range numbers {
			want += n
		}
		r := submitMessage(t, c, string(data))
		end := waitForState(t, lab.api, r.ID, "succeeded")
		if end.ToolCalls != 2 || end.Attempts != 3 || answer(t, c) != "总和为 "+strconv.Itoa(want) {
			t.Fatalf("input=%v outcome=%+v answer=%s", numbers, end, answer(t, c))
		}
		lab.cleaned(t)
		t.Logf("%s -> %s via exclusive create, fresh interpreter and shared file", data, answer(t, c))
	}
}

func TestWorkerExecutionAgentCorrectsFailureAndStopsAtLimit(t *testing.T) {
	lab := newAgentLab(t, func(r modelsim.Request) modelsim.Reply {
		last := r.Messages[len(r.Messages)-1]
		if last.Role == "user" && last.Content == "correct" {
			return pythonReply("typo", "open('value','x').write('41')\nprint(valu)", "")
		}
		if last.Role == "tool" {
			result, ok := resultFromRequest(r)
			if !ok {
				return modelsim.Reply{Status: 400}
			}
			switch last.ToolCallID {
			case "typo":
				if result.ExitCode == 0 || !strings.Contains(result.Stderr, "NameError") {
					return modelsim.Reply{Status: 400}
				}
				return pythonReply("fixed", "print(int(open('value').read()) + 1)", "")
			case "fixed":
				return modelsim.Reply{Content: strings.TrimSpace(result.Stdout)}
			}
		}
		return pythonReply(fmt.Sprintf("step_%d", len(r.Messages)), "print('again')", "")
	})
	lab.startWorker()
	c := createConversation(t, lab.api)
	r := submitMessage(t, c, "correct")
	done := waitForState(t, lab.api, r.ID, "succeeded")
	if done.ToolCalls != 2 || answer(t, c) != "42" {
		t.Fatalf("correction: %+v", done)
	}
	lab.cleaned(t)
	r = submitMessage(t, c, "repeat")
	end := waitForState(t, lab.api, r.ID, "failed")
	if end.Reason != "tool_call_limit" || end.ToolCalls != 8 || end.Attempts != 9 {
		t.Fatalf("tool ceiling: %+v", end)
	}
	seen := map[string]int{}
	for _, e := range readEvents(t, lab.api, r.ID, 0, "") {
		if e.Type == "tool_call" || e.Type == "result" {
			seen[e.ExecutionID]++
		}
	}
	if len(seen) != 8 {
		t.Fatalf("expected only eight distinct Executions: %v", seen)
	}
	for id, n := range seen {
		if n != 2 || id == "" {
			t.Errorf("unpaired Execution: %v", seen)
		}
	}
	lab.cleaned(t)
}
