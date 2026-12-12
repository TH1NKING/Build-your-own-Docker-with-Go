package executionqueue

import (
	"context"
	"errors"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/workercredential"
	"github.com/jackc/pgx/v5"
)

// BindSandbox persists the private Sandbox identity before creation can have
// local effects. A lost acknowledgement can only retry the same binding.
func (s *Store) BindSandbox(ctx context.Context, token, id string, generation int64, sandboxID string) error {
	if !reference.MatchString(id) || generation <= 0 || !reference.MatchString(sandboxID) {
		return ErrInvalid
	}
	conn, err := s.connect(ctx)
	if err != nil {
		return err
	}
	defer closeConnection(conn)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return databaseError(ctx)
	}
	defer rollback(tx)
	worker, err := workercredential.AuthenticateTx(ctx, tx, token)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE control_plane.executions SET sandbox_id=$4 WHERE id=$1 AND worker_id=$2 AND generation=$3 AND state='leased' AND NOT capacity_released AND NOT cleanup_unknown AND lease_expires_at>clock_timestamp() AND $5::timestamptz>clock_timestamp() AND (sandbox_id='' OR sandbox_id=$4)`, id, worker.ID, generation, sandboxID, worker.ExpiresAt)
	if err != nil {
		return databaseError(ctx)
	}
	if tag.RowsAffected() != 1 {
		return ErrLease
	}
	if tx.Commit(ctx) != nil {
		return databaseError(ctx)
	}
	return nil
}

// SweepRecovery durably advances a bounded batch without granting execution
// rights or reclaiming capacity. Deadlines are the ones persisted with a lease.
func (s *Store) SweepRecovery(ctx context.Context) error {
	conn, err := s.connect(ctx)
	if err != nil {
		return err
	}
	defer closeConnection(conn)
	_, err = conn.Exec(ctx, `WITH due AS (SELECT id FROM control_plane.executions WHERE (state='leased' AND lease_expires_at<=clock_timestamp()) OR (state='recovering' AND recovery_until<=clock_timestamp()) ORDER BY lease_expires_at FOR UPDATE SKIP LOCKED LIMIT 256) UPDATE control_plane.executions AS e SET state=CASE WHEN e.recovery_until<=clock_timestamp() THEN 'worker_lost' ELSE 'recovering' END FROM due WHERE e.id=due.id`)
	if err != nil {
		return databaseError(ctx)
	}
	return nil
}

// Outstanding returns a bounded inventory for cleanup, never Workloads that
// another Worker process could mistake for permission to execute again.
func (s *Store) Outstanding(ctx context.Context, token string) ([]OutstandingExecution, error) {
	conn, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer closeConnection(conn)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, databaseError(ctx)
	}
	defer rollback(tx)
	worker, err := workercredential.AuthenticateTx(ctx, tx, token)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT id,agent_run_id,generation,lease_expires_at,sandbox_id,effective_state,cleanup_unknown FROM control_plane.execution_status WHERE worker_id=$1 AND NOT capacity_released ORDER BY queued_order LIMIT 64`, worker.ID)
	if err != nil {
		return nil, databaseError(ctx)
	}
	defer rows.Close()
	entries := make([]OutstandingExecution, 0)
	for rows.Next() {
		var entry OutstandingExecution
		if rows.Scan(&entry.Lease.ExecutionID, &entry.Lease.AgentRunID, &entry.Lease.Generation, &entry.Lease.ExpiresAt, &entry.SandboxID, &entry.State, &entry.CleanupUnknown) != nil {
			return nil, databaseError(ctx)
		}
		entries = append(entries, entry)
	}
	if rows.Err() != nil {
		return nil, databaseError(ctx)
	}
	return entries, nil
}

func (s *Store) Heartbeat(ctx context.Context, token, id string, generation int64, sandboxID string) (Authority, error) {
	return s.renew(ctx, token, id, generation, sandboxID, false)
}

func (s *Store) Recover(ctx context.Context, token, id string, generation int64, sandboxID string) (Authority, error) {
	return s.renew(ctx, token, id, generation, sandboxID, true)
}

func (s *Store) renew(ctx context.Context, token, id string, generation int64, sandboxID string, recovering bool) (Authority, error) {
	var authority Authority
	if !reference.MatchString(id) || generation <= 0 || !reference.MatchString(sandboxID) {
		return authority, ErrInvalid
	}
	conn, err := s.connect(ctx)
	if err != nil {
		return authority, err
	}
	defer closeConnection(conn)
	tx, err := conn.Begin(ctx)
	if err != nil {
		return authority, databaseError(ctx)
	}
	defer rollback(tx)
	worker, err := workercredential.AuthenticateTx(ctx, tx, token)
	if err != nil {
		return authority, err
	}
	// A predicate on UPDATE can be evaluated before a row-lock wait. Lock
	// the exact binding first, then sample one database time for both checks
	// and the new deadlines. A plain heartbeat cannot perform recovery.
	err = tx.QueryRow(ctx, `SELECT id,agent_run_id,generation,lease_expires_at,recovery_until,state
	    FROM control_plane.executions
	    WHERE id=$1 AND worker_id=$2 AND generation=$3 AND sandbox_id=$4
	      AND (NOT capacity_released OR state='completed') AND NOT cleanup_unknown FOR UPDATE`,
		id, worker.ID, generation, sandboxID).Scan(&authority.Lease.ExecutionID,
		&authority.Lease.AgentRunID, &authority.Lease.Generation, &authority.Lease.ExpiresAt,
		&authority.RecoveryUntil, &authority.State)
	if errors.Is(err, pgx.ErrNoRows) {
		return Authority{}, ErrLease
	}
	if err != nil {
		return Authority{}, databaseError(ctx)
	}
	switch authority.State {
	case "completed", "cancelled":
		// A report or handoff may have lost its reply. The old owner can
		// observe completion even after a transfer, never extend it.
		err = tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&authority.ServerTime)
	case "leased", "recovering":
		if !recovering && authority.State != "leased" {
			return Authority{}, ErrLease
		}
		// A table lock can still delay UPDATE after SELECT FOR UPDATE.
		// Sample the clock in the write, against the original deadlines.
		err = tx.QueryRow(ctx, `UPDATE control_plane.executions SET state='leased',
            lease_expires_at=t.at+$2::bigint*interval '1 millisecond',
            recovery_until=t.at+$3::bigint*interval '1 millisecond'
            FROM (SELECT clock_timestamp() AS at) t
            WHERE id=$1 AND recovery_until>t.at AND ($4 OR lease_expires_at>t.at)
            RETURNING t.at,lease_expires_at,recovery_until`, id, s.leaseDuration.Milliseconds(),
			(s.leaseDuration+s.recoveryWindow).Milliseconds(), recovering).Scan(
			&authority.ServerTime, &authority.Lease.ExpiresAt, &authority.RecoveryUntil)
		if errors.Is(err, pgx.ErrNoRows) {
			return Authority{}, ErrLease
		}
		authority.State = "leased"
	default:
		return Authority{}, ErrLease
	}
	if err != nil {
		return Authority{}, databaseError(ctx)
	}
	if !worker.ExpiresAt.After(authority.ServerTime) {
		return Authority{}, workercredential.ErrUnauthenticated
	}
	if authority.State == "cancelled" {
		return Authority{}, ErrCancelled
	}
	if tx.Commit(ctx) != nil {
		return Authority{}, databaseError(ctx)
	}
	return authority, nil
}
