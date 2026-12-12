package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/executionqueue"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/model"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/sandboxsupervisor"
	"github.com/jackc/pgx/v5"
)

// The decision, queue entry and visible progress commit or roll back together.
func (r Run) dispatch(ctx context.Context, tx pgx.Tx, reply model.Message) error {
	if r.ToolCalls >= 8 {
		return r.finish(ctx, tx, "failed", "tool_call_limit")
	}
	previous := r.ExecutionID
	r.ToolCalls++
	r.ExecutionID = fmt.Sprintf("exec-%s-%d", r.ID, r.ToolCalls)
	e, inputs, err := python(reply.ToolCalls[0], r.ID, r.ExecutionID)
	if err != nil {
		return r.finish(ctx, tx, "failed", "invalid_tool_call")
	}
	if len(inputs) > 0 {
		return r.finish(ctx, tx, "failed", "attachments_unavailable")
	}
	e.RunScoped, e.PreviousID = true, previous
	e.RemainingNS = r.BudgetNS - r.ExecutionNS
	if err = executionqueue.EnqueueTx(ctx, tx, e); errors.Is(err, executionqueue.ErrInvalid) {
		return r.finish(ctx, tx, "failed", "invalid_tool_call")
	} else if err != nil {
		return err
	}
	decision, err := json.Marshal(reply)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO control_plane.agent_steps(run_id,ordinal,execution_id,decision) VALUES ($1,$2,$3,$4)`, r.ID, r.ToolCalls, e.ExecutionID, decision)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE control_plane.agent_runs SET tool_calls=$2,execution_id=$3,
        state='waiting',decision_attempts=0 WHERE id=$1`, r.ID, r.ToolCalls, e.ExecutionID)
	if err != nil {
		return err
	}
	r.State = "waiting"
	if err := r.emit(ctx, tx, event{Type: "tool_call", ExecutionID: e.ExecutionID, Text: e.Source}); err != nil {
		return err
	}
	return r.emit(ctx, tx, event{Type: "waiting", ExecutionID: e.ExecutionID})
}

// Observe the durable queue. No Worker can claim a second copy of this step,
// even if the Control Plane restarts while the Run is waiting.
func (r Run) observe(ctx context.Context, tx pgx.Tx) error {
	var state string
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT progress,result FROM control_plane.run_executions WHERE id=$1`, r.ExecutionID).Scan(&state, &raw)
	if err != nil {
		return err
	}
	if state == "worker_lost" {
		return r.finish(ctx, tx, "failed", "worker_lost")
	}
	next := state
	if state == "completed" {
		next = "executing"
	}
	if next != r.State {
		r.State = next
		if err := r.emit(ctx, tx, event{Type: next, ExecutionID: r.ExecutionID}); err != nil {
			return err
		}
	}
	if state == "completed" {
		var outcome sandboxsupervisor.ExecutePythonResult
		if err := json.Unmarshal(raw, &outcome); err != nil {
			return err
		}
		summary, err := toolResult(outcome)
		if err != nil {
			return err
		}
		r.ExecutionNS += outcome.ResourceUsage.WallNS
		_, err = tx.Exec(ctx, `UPDATE control_plane.agent_steps SET tool_result=$2 WHERE execution_id=$1`, r.ExecutionID, summary)
		if err != nil {
			return err
		}
		r.State = "pending"
		if err := r.emit(ctx, tx, event{Type: "result", ExecutionID: r.ExecutionID, Text: string(summary)}); err != nil {
			return err
		}
		if r.ExecutionNS >= r.BudgetNS {
			return r.finish(ctx, tx, "failed", "execution_time_limit")
		}
	}
	_, err = tx.Exec(ctx, `UPDATE control_plane.agent_runs SET state=$2,execution_ns=$3,next_attempt_at=clock_timestamp() WHERE id=$1`, r.ID, r.State, r.ExecutionNS)
	return err
}

// Retain the full immutable Execution Result in the queue. The model gets a
// bounded text excerpt and file metadata, never the extracted file bytes.
func toolResult(result sandboxsupervisor.ExecutePythonResult) ([]byte, error) {
	const limit = 4096
	if len(result.Stdout) > limit {
		result.Stdout = result.Stdout[:limit]
		result.StdoutTruncated = true
	}
	if len(result.Stderr) > limit {
		result.Stderr = result.Stderr[:limit]
		result.StderrTruncated = true
	}
	result.Truncated = result.StdoutTruncated || result.StderrTruncated
	for i := range result.Outputs {
		result.Outputs[i].Content = nil
	}
	return json.Marshal(result)
}

func (s *Server) withSteps(ctx context.Context, r Run, messages []model.Message) ([]model.Message, error) {
	if r.ToolCalls == 0 {
		return messages, nil
	}
	rows, err := s.db.Query(ctx, `SELECT decision,tool_result FROM control_plane.agent_steps WHERE run_id=$1 ORDER BY ordinal`, r.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw, result []byte
		if err := rows.Scan(&raw, &result); err != nil {
			return nil, err
		}
		var decision model.Message
		if err := json.Unmarshal(raw, &decision); err != nil {
			return nil, err
		}
		messages = append(messages, decision, model.Message{Role: "tool", ToolCallID: decision.ToolCalls[0].ID, Content: string(result)})
	}
	return messages, rows.Err()
}
