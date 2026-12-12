package operator

import (
	"context"
	"encoding/json"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/agentrun"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/model"
	"github.com/jackc/pgx/v5"
)

// The caller already holds the Run lock. Acquire the reservation before
// sampling the database clock, so a concurrent sweep, recovery or release
// cannot change ownership between the decision and its publication.
func lockProgress(ctx context.Context, tx pgx.Tx, r Run) (string, error) {
	if r.ExecutionID == "" {
		return "", nil
	}
	// A queued continuation still depends on the preceding reservation.
	// Lock in handoff order, then sample the effective state.
	if _, err := tx.Exec(ctx, `SELECT id FROM control_plane.executions
        WHERE id=$1 OR id=(SELECT previous_id FROM control_plane.executions WHERE id=$1 AND state='queued')
        ORDER BY queued_order FOR UPDATE`, r.ExecutionID); err != nil {
		return "", err
	}
	var state string
	err := tx.QueryRow(ctx, `SELECT progress FROM control_plane.run_executions WHERE id=$1`, r.ExecutionID).Scan(&state)
	return state, err
}

func pauseModel(ctx context.Context, tx pgx.Tx, r Run) error {
	_, err := tx.Exec(ctx, `UPDATE control_plane.agent_runs SET resume_state=state,state='recovering' WHERE id=$1`, r.ID)
	if err != nil {
		return err
	}
	r.State = "recovering"
	return r.Emit(ctx, tx, agentrun.Event{Type: "recovering", ExecutionID: r.ExecutionID})
}

func resumeModel(ctx context.Context, tx pgx.Tx, r Run) error {
	var saved []byte
	if err := tx.QueryRow(ctx, `SELECT deferred_decision FROM control_plane.agent_runs WHERE id=$1`, r.ID).Scan(&saved); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE control_plane.agent_runs SET state=resume_state,resume_state=NULL,
        deferred_decision=NULL WHERE id=$1`, r.ID)
	if err != nil {
		return err
	}
	r.State = r.ResumeState
	if err := r.Emit(ctx, tx, agentrun.Event{Type: "recovered", ExecutionID: r.ExecutionID}); err != nil {
		return err
	}
	if saved == nil {
		return nil
	}
	var reply model.Message
	if err := json.Unmarshal(saved, &reply); err != nil {
		return err
	}
	return publish(ctx, tx, r, reply)
}
