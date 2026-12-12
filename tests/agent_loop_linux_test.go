//go:build linux && sandbox_root && profilebundle_root

package workspace_test

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
)

// The simulator never computes the sum. Only the first invocation gets the
// data. The next invocation has to find the file in the original Workspace.
func sumScenario(r modelsim.Request) modelsim.Reply {
	last := r.Messages[len(r.Messages)-1]
	if last.Role == "user" {
		return pythonReply("save", `import json, sys
values = json.load(sys.stdin)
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
