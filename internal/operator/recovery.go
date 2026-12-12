package operator

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/agentrun"
	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/model"
	"github.com/jackc/pgx/v5"
)

// The caller holds the Run. Lock parent before child, as in Next. A queued
// continuation still depends on its parent's Sandbox until the handoff.
func withReservation(ctx context.Context, tx pgx.Tx, r Run, apply func(pgx.Tx, bool) error) (lost bool, err error) {
	if r.ExecutionID == "" {
		return false, apply(tx, false)
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM control_plane.executions
        WHERE id=$1 OR id=(SELECT previous_id FROM control_plane.executions WHERE id=$1 AND state='queued')
        ORDER BY queued_order FOR UPDATE`, r.ExecutionID); err != nil {
		return false, err
	}
	var id, worker, sandbox, state string
	var generation int64
	var expires, until time.Time
	err = tx.QueryRow(ctx, `SELECT id,worker_id,sandbox_id,generation,lease_expires_at,recovery_until,effective_state
        FROM control_plane.execution_status WHERE id=(SELECT CASE WHEN state='queued' THEN previous_id ELSE id END
        FROM control_plane.executions WHERE id=$1)`, r.ExecutionID).Scan(&id, &worker, &sandbox, &generation, &expires, &until, &state)
	if errors.Is(err, pgx.ErrNoRows) { // First step still awaiting a Worker.
		return false, apply(tx, false)
	}
	if err != nil {
		return false, err
	}

	// Writes to Messages, Steps and events can wait beyond either deadline.
	// Keep the locks outside a savepoint. Only the database changes (never
	// the provider request) may be retried, once, in recovery mode.
	recovering := state == "recovering"
	for state != "worker_lost" {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return false, err
		}
		if err = apply(sp, recovering); err != nil {
			return false, err
		}

		// Finish may have closed the Execution in this transaction. Judge
		// its original binding and deadlines, not its newly written state.
		var now time.Time
		err = sp.QueryRow(ctx, `SELECT clock_timestamp() FROM control_plane.executions
            WHERE id=$1 AND worker_id=$2 AND sandbox_id=$3 AND generation=$4
            AND NOT capacity_released AND NOT cleanup_unknown`, id, worker, sandbox, generation).Scan(&now)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		lost = err != nil || !now.Before(until)
		if !lost && (recovering || now.Before(expires)) {
			return false, sp.Commit(ctx)
		}
		if err := sp.Rollback(ctx); err != nil {
			return false, err
		}
		if lost {
			break
		}
		recovering = true
	}
	return true, r.Finish(ctx, tx, "failed", "worker_lost")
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
