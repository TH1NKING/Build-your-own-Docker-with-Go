package executionqueue

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/workercredential"
	"github.com/jackc/pgx/v5"
)

// Continuation holds no lease while the model is deciding. Done means that
// the Worker must destroy the Sandbox and acknowledge release.
type Continuation struct {
	Done  bool   `json:"done"`
	Lease *Lease `json:"lease,omitempty"`
}

// Next transfers an existing reservation. It neither consumes another slot
// nor lets a fresh claimant take over a live Workspace. A lost response can
// only resolve to the same child, never another grant.
func (s *Store) Next(ctx context.Context, token, id string, generation int64, sandboxID string) (Continuation, error) {
	var next Continuation
	if !reference.MatchString(id) || generation <= 0 || !reference.MatchString(sandboxID) {
		return next, ErrInvalid
	}
	conn, err := s.connect(ctx)
	if err != nil {
		return next, err
	}
	defer closeConnection(conn)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return next, databaseError(ctx)
	}
	defer rollback(tx)
	worker, err := workercredential.AuthenticateTx(ctx, tx, token)
	if err != nil {
		return next, err
	}
	var run, state string
	var live, transferred bool
	err = tx.QueryRow(ctx, `SELECT agent_run_id,state,lease_expires_at>clock_timestamp(),capacity_released
        FROM control_plane.executions WHERE id=$1 AND worker_id=$2 AND generation=$3 AND sandbox_id=$4
        AND result IS NOT NULL AND $5::timestamptz>clock_timestamp() FOR UPDATE`,
		id, worker.ID, generation, sandboxID, worker.ExpiresAt).Scan(&run, &state, &live, &transferred)
	if errors.Is(err, pgx.ErrNoRows) {
		return next, ErrLease
	}
	if err != nil {
		return next, databaseError(ctx)
	}
	if state == "worker_lost" || state == "cancelled" || state == "completed" && !transferred {
		return Continuation{Done: true}, nil
	}
	if !transferred && (state != "leased" || !live) {
		return next, ErrLease
	}
	var raw []byte
	var child string
	err = tx.QueryRow(ctx, `SELECT id,workload FROM control_plane.executions
        WHERE previous_id=$1 AND agent_run_id=$2 FOR UPDATE`, id, run).Scan(&child, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return Continuation{Done: transferred}, nil
	}
	if err != nil {
		return next, databaseError(ctx)
	}
	if !transferred {
		tag, err := tx.Exec(ctx, `UPDATE control_plane.executions SET state='completed',capacity_released=true
            WHERE id=$1 AND lease_expires_at>clock_timestamp()`, id)
		if err != nil {
			return next, databaseError(ctx)
		}
		if tag.RowsAffected() != 1 {
			return next, ErrLease
		}
		tag, err = tx.Exec(ctx, `UPDATE control_plane.executions SET state='leased',worker_id=$2,generation=generation+1,
            sandbox_id=$3,lease_expires_at=clock_timestamp()+$4::bigint*interval '1 millisecond',
            recovery_until=clock_timestamp()+$5::bigint*interval '1 millisecond'
            WHERE id=$1 AND state='queued' AND $6::timestamptz>clock_timestamp()`, child, worker.ID, sandboxID,
			s.leaseDuration.Milliseconds(), (s.leaseDuration + s.recoveryWindow).Milliseconds(), worker.ExpiresAt)
		if err != nil {
			return next, databaseError(ctx)
		}
		if tag.RowsAffected() != 1 {
			return next, ErrLease
		}
	}
	lease, err := leaseFor(raw)
	if err != nil {
		return next, databaseError(ctx)
	}
	err = tx.QueryRow(ctx, `SELECT generation,lease_expires_at FROM control_plane.executions
        WHERE id=$1 AND worker_id=$2 AND sandbox_id=$3 AND state IN ('leased','recovering') AND result IS NULL
        AND recovery_until>clock_timestamp() AND NOT capacity_released`, child, worker.ID, sandboxID).Scan(&lease.Generation, &lease.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Continuation{Done: true}, nil
	}
	if err != nil || tx.Commit(ctx) != nil {
		return next, databaseError(ctx)
	}
	return Continuation{Lease: &lease}, nil
}

func leaseFor(raw []byte) (Lease, error) {
	var e Execution
	err := json.Unmarshal(raw, &e)
	return Lease{ExecutionID: e.ExecutionID, AgentRunID: e.AgentRunID, Source: e.Source, Stdin: e.Stdin, OutputPaths: e.OutputPaths, RunScoped: e.RunScoped, RemainingNS: e.RemainingNS}, err
}

// FinishRunTx closes queued and active work in the terminal Run transaction.
// An owned reservation remains occupied until the Worker confirms cleanup.
func FinishRunTx(ctx context.Context, tx pgx.Tx, runID string) error {
	// Lock parent before child, in the same order as Next.
	_, err := tx.Exec(ctx, `WITH active AS (
        SELECT id FROM control_plane.executions
        WHERE agent_run_id=$1 AND state IN ('queued','leased','recovering')
        ORDER BY queued_order FOR UPDATE)
        UPDATE control_plane.executions e SET state=CASE WHEN result IS NULL THEN 'cancelled' ELSE 'completed' END
        FROM active WHERE e.id=active.id`, runID)
	return err
}
