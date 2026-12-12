// Package agentrun owns Run state shared by the Operator and Worker
// transactions. All writers lock the Run before its Executions.
package agentrun

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
)

type Run struct {
	ResumeState      string     `json:"-"`
	BudgetNS         int64      `json:"budget_ns"`
	ExecutionNS      int64      `json:"execution_ns"`
	ID               string     `json:"id"`
	ConversationID   string     `json:"conversation_id"`
	InputID          int64      `json:"input_id"`
	AnswerID         *int64     `json:"answer_id,omitempty"`
	State            string     `json:"state"`
	Reason           string     `json:"reason,omitempty"`
	Attempts         int        `json:"attempts"`
	ToolCalls        int        `json:"tool_calls"`
	ExecutionID      string     `json:"execution_id,omitempty"`
	DecisionAttempts int        `json:"-"`
	CreatedAt        time.Time  `json:"created_at"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
}

const Columns = `COALESCE(resume_state,''),budget_ns,execution_ns,id,conversation_id,input_id,answer_id,state,reason,attempts,tool_calls,COALESCE(execution_id,''),decision_attempts,created_at,finished_at`

func Scan(row pgx.Row) (Run, error) {
	var r Run
	err := row.Scan(&r.ResumeState, &r.BudgetNS, &r.ExecutionNS, &r.ID, &r.ConversationID, &r.InputID, &r.AnswerID, &r.State, &r.Reason,
		&r.Attempts, &r.ToolCalls, &r.ExecutionID, &r.DecisionAttempts, &r.CreatedAt, &r.FinishedAt)
	return r, err
}

type Event struct {
	ExecutionNS int64     `json:"execution_ns,omitempty"`
	ExecutionID string    `json:"execution_id,omitempty"`
	Type        string    `json:"type"`
	RunID       string    `json:"run_id"`
	State       string    `json:"state"`
	At          time.Time `json:"at"`
	Attempt     int       `json:"attempt,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	Text        string    `json:"text,omitempty"`
	AnswerID    *int64    `json:"answer_id,omitempty"`
}

func (r Run) Emit(ctx context.Context, tx pgx.Tx, e Event) error {
	_, err := r.AppendEvent(ctx, tx, e)
	return err
}

// AppendEvent returns the durable SSE cursor assigned to this observation.
func (r Run) AppendEvent(ctx context.Context, tx pgx.Tx, e Event) (int64, error) {
	e.RunID, e.State, e.Attempt = r.ID, r.State, r.Attempts
	e.At = time.Now().UTC()
	e.ExecutionNS = r.ExecutionNS
	e.Reason, e.AnswerID = r.Reason, r.AnswerID
	data, err := json.Marshal(e)
	if err != nil {
		return 0, err
	}
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO control_plane.agent_run_events(run_id,payload) VALUES ($1,$2) RETURNING id`, r.ID, data).Scan(&id)
	return id, err
}

func (r Run) Finish(ctx context.Context, tx pgx.Tx, state, reason string) error {
	r.State, r.Reason = state, reason
	if err := r.closeExecutions(ctx, tx); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE control_plane.agent_runs SET state=$2,reason=$3,answer_id=$4,finished_at=clock_timestamp(),execution_ns=$5,resume_state=NULL,deferred_decision=NULL WHERE id=$1`, r.ID, state, reason, r.AnswerID, r.ExecutionNS)
	if err != nil {
		return err
	}
	return r.Emit(ctx, tx, Event{Type: "finished"})
}

// closeExecutions closes queued and active work in the terminal Run transaction.
// An owned reservation remains occupied until the Worker confirms cleanup.
func (r Run) closeExecutions(ctx context.Context, tx pgx.Tx) error {
	// Lock parent before child, in the same order as Next.
	_, err := tx.Exec(ctx, `WITH active AS (
        SELECT id FROM control_plane.executions
        WHERE agent_run_id=$1 AND state IN ('queued','leased','recovering')
        ORDER BY queued_order FOR UPDATE)
        UPDATE control_plane.executions e SET state=CASE
            WHEN $2='worker_lost' AND worker_id IS NOT NULL THEN 'worker_lost'
            WHEN result IS NULL THEN 'cancelled' ELSE 'completed' END
        FROM active WHERE e.id=active.id`, r.ID, r.Reason)
	return err
}
