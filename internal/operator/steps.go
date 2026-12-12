package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/agentrun"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/executionqueue"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/model"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/sandboxsupervisor"
	"github.com/jackc/pgx/v5"
)

// The decision, queue entry and visible progress commit or roll back together.
func dispatch(ctx context.Context, tx pgx.Tx, r Run, reply model.Message) error {
	if r.ToolCalls >= 8 {
		return r.Finish(ctx, tx, "failed", "tool_call_limit")
	}
	previous := r.ExecutionID
	r.ToolCalls++
	r.ExecutionID = fmt.Sprintf("exec-%s-%d", r.ID, r.ToolCalls)
	e, inputs, err := python(reply.ToolCalls[0], r.ID, r.ExecutionID)
	if err != nil {
		return r.Finish(ctx, tx, "failed", "invalid_tool_call")
	}
	if len(inputs) > 0 {
		return r.Finish(ctx, tx, "failed", "attachments_unavailable")
	}
	e.RunScoped, e.PreviousID = true, previous
	e.RemainingNS = r.BudgetNS - r.ExecutionNS
	if err = executionqueue.EnqueueTx(ctx, tx, e); errors.Is(err, executionqueue.ErrInvalid) {
		return r.Finish(ctx, tx, "failed", "invalid_tool_call")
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
	if err := r.Emit(ctx, tx, agentrun.Event{Type: "tool_call", ExecutionID: e.ExecutionID, Text: e.Source}); err != nil {
		return err
	}
	return r.Emit(ctx, tx, agentrun.Event{Type: "waiting", ExecutionID: e.ExecutionID})
}

// Observe the durable queue. No Worker can claim a second copy of this step,
// even if the Control Plane restarts while the Run is waiting.
func observe(ctx context.Context, tx pgx.Tx, r Run) error {
	var state string
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT progress,result FROM control_plane.run_executions WHERE id=$1`, r.ExecutionID).Scan(&state, &raw)
	if err != nil {
		return err
	}
	if state == "worker_lost" {
		return r.Finish(ctx, tx, "failed", "worker_lost")
	}
	// Finish a result accepted by an older Control Plane before the upgrade.
	if state == "completed" {
		var outcome sandboxsupervisor.ExecutePythonResult
		if err := json.Unmarshal(raw, &outcome); err != nil {
			return err
		}
		return r.RecordResult(ctx, tx, outcome)
	}
	if state == r.State {
		return nil
	}
	r.State = state
	if err := r.Emit(ctx, tx, agentrun.Event{Type: state, ExecutionID: r.ExecutionID}); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE control_plane.agent_runs SET state=$2 WHERE id=$1`, r.ID, r.State)
	return err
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
