package workspace_test

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/model"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/tests/modelsim"
)

func TestOperatorRejectsUnsupportedPythonInputs(t *testing.T) {
	_, db := workerCredentialStore(t)
	cases := []struct{ name, args string }{
		{"execute_python", `{"source":"","stdin":"run"}`},
		{"execute_python", `{"source":"pass","mounts":[]}`},
		{"execute_python", `{"source":"pass","Source":"pass"}`},
		{"execute_python", `{"source":"pass","source":"noop"}`},
		{"execute_python", `{"source":"pass","uid":0}`},
		{"execute_python", `{"source":"pass","network":"host"}`},
		{"execute_python", `{"source":"pass","env":{"secret":"value"}}`},
		{"execute_python", `{"source":"pass","profile":"custom"}`},
		{"execute_python", `{"source":"pass","timeout":9999}`},
		{"execute_python", `{"source":"pass","stdin":null}`},
		{"execute_python", `{"source":"pass","output_paths":["/etc/passwd"]}`},
		{"execute_python", `{"source":"pass","output_paths":["../file"]}`},
		{"execute_python", `{"source":"pass","attachment_ids":["../file"]}`},
		{"execute_python", `{"source":"pass","attachment_ids":["f","f"]}`},
		{"execute_python", fmt.Sprintf(`{"source":"%s"}`, strings.Repeat("a", 32769))},
		{"execute_python", fmt.Sprintf(`{"source":"pass","stdin":"%s"}`, strings.Repeat("b", 8193))},
		{"shell", `{"source":"pass"}`},
		{"execute_python", `{"source":"pass","attachment_ids":["valid_file-id"]}`},
	}
	provider := httptest.NewServer(modelsim.Handler(func(r modelsim.Request) modelsim.Reply {
		if len(r.Tools) != 1 || r.Tools[0].Function.Name != "execute_python" {
			t.Error("unexpected tool schema")
		}
		var index int
		if _, err := fmt.Sscanf(r.Messages[len(r.Messages)-1].Content, "case %d", &index); err != nil {
			t.Error(err)
		}
		tc := cases[index]
		return modelsim.Reply{Call: &model.ToolCall{ID: "call", Type: "function", Function: model.Function{Name: tc.name, Arguments: tc.args}}}
	}))
	defer provider.Close()
	api, _ := startOperator(t, buildControlPlane(t), db, provider.URL)
	c := createConversation(t, api)
	for i := range cases {
		run := submitMessage(t, c, fmt.Sprintf("case %d", i))
		end := waitForState(t, api, run.ID, "failed")
		reason := "invalid_tool_call"
		if i == len(cases)-1 {
			reason = "attachments_unavailable"
		}
		if end.Reason != reason || end.Attempts != 1 || end.ToolCalls != 0 {
			t.Fatalf("case %d: %+v", i, end)
		}
	}
}
