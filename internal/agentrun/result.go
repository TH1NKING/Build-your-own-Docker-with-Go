package agentrun

import (
	"context"
	"encoding/json"
	"slices"
	"unicode/utf8"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/sandboxsupervisor"
	"github.com/jackc/pgx/v5"
)

// RecordResult is called with the Run locked, in the transaction that
// accepts the immutable result. A retry of an accepted report never enters it.
func (r Run) RecordResult(ctx context.Context, tx pgx.Tx, outcome sandboxsupervisor.ExecutePythonResult) error {
	summary, err := toolResult(outcome)
	if err != nil {
		return err
	}
	if r.State != "executing" {
		r.State = "executing"
		if err := r.Emit(ctx, tx, Event{Type: "executing", ExecutionID: r.ExecutionID}); err != nil {
			return err
		}
	}
	r.ExecutionNS += outcome.ResourceUsage.WallNS
	_, err = tx.Exec(ctx, `UPDATE control_plane.agent_steps SET tool_result=$2 WHERE execution_id=$1`, r.ExecutionID, summary)
	if err != nil {
		return err
	}
	r.State = "pending"
	if err := r.Emit(ctx, tx, Event{Type: "result", ExecutionID: r.ExecutionID, Text: string(summary)}); err != nil {
		return err
	}
	if r.ExecutionNS >= r.BudgetNS {
		return r.Finish(ctx, tx, "failed", "execution_time_limit")
	}
	_, err = tx.Exec(ctx, `UPDATE control_plane.agent_runs SET state='pending',execution_ns=$2,
         next_attempt_at=clock_timestamp() WHERE id=$1`, r.ID, r.ExecutionNS)
	return err
}

// Retain the full immutable Execution Result in the queue. The model gets a
// bounded text excerpt and file metadata, never the extracted file bytes.
func toolResult(result sandboxsupervisor.ExecutePythonResult) ([]byte, error) {
	result.Stdout, result.StdoutTruncated = excerpt(result.Stdout, result.StdoutTruncated)
	result.Stderr, result.StderrTruncated = excerpt(result.Stderr, result.StderrTruncated)
	result.Truncated = result.StdoutTruncated || result.StderrTruncated
	result.Outputs = slices.Clone(result.Outputs)
	for i := range result.Outputs {
		result.Outputs[i].Content = nil
	}
	return json.Marshal(result)
}

func excerpt(text string, truncated bool) (string, bool) {
	const limit = 4096
	if len(text) <= limit {
		return text, truncated
	}
	// JSON would expand a split character into replacement runes.
	end := limit
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end], true
}
