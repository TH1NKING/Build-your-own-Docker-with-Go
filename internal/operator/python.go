package operator

import (
	"encoding/json"
	"strings"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/executionqueue"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/jsonobject"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/model"
)

var tools = []model.Tool{{Type: "function", Function: model.Definition{
	Name:        "execute_python",
	Description: "Run Python 3 offline in this Run's Sandbox. Use relative paths in the current working directory to share files between calls. Source: 32768 bytes. Stdin: 8192 bytes. Attachments are not yet available.",
	Parameters: json.RawMessage(`{
        "type":"object","additionalProperties":false,"required":["source"],
        "properties":{
            "source":{"type":"string","minLength":1,"maxLength":32768},
            "stdin":{"type":"string","maxLength":8192},
            "attachment_ids":{"type":"array","maxItems":16,"uniqueItems":true,
                "items":{"type":"string","pattern":"^[a-z0-9][a-z0-9_-]{0,63}$"}},
            "output_paths":{"type":"array","maxItems":16,"uniqueItems":true,
                "items":{"type":"string","minLength":1,"maxLength":1024}}
        }
    }`),
}}}

// The adapter already verified one function call with a JSON object. No
// provider-controlled field is copied to the Execution except these inputs.
func python(call model.ToolCall, runID, id string) (executionqueue.Execution, []string, error) {
	e := executionqueue.Execution{ExecutionID: id, AgentRunID: runID}
	var attachments []string
	if call.Function.Name != "execute_python" {
		return e, nil, executionqueue.ErrInvalid
	}
	d := json.NewDecoder(strings.NewReader(call.Function.Arguments))
	err := jsonobject.Decode(d, func(key string) error {
		var field any
		switch key {
		case "source":
			field = &e.Source
		case "stdin":
			field = &e.Stdin
		case "output_paths":
			field = &e.OutputPaths
		case "attachment_ids":
			field = &attachments
		default:
			return executionqueue.ErrInvalid
		}
		// Decode through an interface so JSON null cannot become a zero value.
		if d.Decode(&field) != nil || field == nil {
			return executionqueue.ErrInvalid
		}
		return nil
	})
	if err != nil || len(attachments) > 16 || strings.TrimSpace(e.Source) == "" || !executionqueue.ValidExecution(e) {
		return e, nil, executionqueue.ErrInvalid
	}
	seen := make(map[string]bool)
	for _, id := range attachments {
		if !executionqueue.ValidReference(id) || seen[id] {
			return e, nil, executionqueue.ErrInvalid
		}
		seen[id] = true
	}
	return e, attachments, nil
}
