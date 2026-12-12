package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

type Run struct {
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

const runColumns = `budget_ns,execution_ns,id,conversation_id,input_id,answer_id,state,reason,attempts,tool_calls,COALESCE(execution_id,''),decision_attempts,created_at,finished_at`

func readRun(row pgx.Row) (Run, error) {
	var r Run
	err := row.Scan(&r.BudgetNS, &r.ExecutionNS, &r.ID, &r.ConversationID, &r.InputID, &r.AnswerID, &r.State, &r.Reason,
		&r.Attempts, &r.ToolCalls, &r.ExecutionID, &r.DecisionAttempts, &r.CreatedAt, &r.FinishedAt)
	return r, err
}

type event struct {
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

func (r Run) emit(ctx context.Context, tx pgx.Tx, e event) error {
	e.RunID, e.State, e.Attempt = r.ID, r.State, r.Attempts
	e.At = time.Now().UTC()
	e.ExecutionNS = r.ExecutionNS
	e.Reason, e.AnswerID = r.Reason, r.AnswerID
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO control_plane.agent_run_events(run_id,payload) VALUES ($1,$2)`, r.ID, data)
	return err
}

func (s *Server) admit(w http.ResponseWriter, req *http.Request, content string) {
	ctx, cid := req.Context(), req.PathValue("id")
	var run Run
	busy := errors.New("conversation already has an active Run")
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// Serialize admission before allocating a Message ID. A previous
		// answer must commit before the next input can enter the history.
		var title string
		if err := tx.QueryRow(ctx, `SELECT title FROM control_plane.conversations WHERE id=$1 FOR NO KEY UPDATE`, cid).Scan(&title); err != nil {
			return err
		}
		var id int64
		err := tx.QueryRow(ctx, `INSERT INTO control_plane.messages(conversation_id,role,content)
            SELECT $1,'user',$2 WHERE NOT EXISTS (
                SELECT 1 FROM control_plane.agent_runs WHERE conversation_id=$1 AND finished_at IS NULL)
            RETURNING id`, cid, content).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return busy
		}
		if err != nil {
			return err
		}
		if title == "" {
			if _, err := tx.Exec(ctx, `UPDATE control_plane.conversations SET title=left(btrim($2),42) WHERE id=$1`, cid, content); err != nil {
				return err
			}
		}
		run, err = readRun(tx.QueryRow(ctx, `INSERT INTO control_plane.agent_runs(conversation_id,input_id,budget_ns)
            VALUES($1,$2,$3) RETURNING `+runColumns, cid, id, s.budget.Nanoseconds()))
		if err != nil {
			return err
		}
		return run.emit(ctx, tx, event{Type: "submitted"})
	})
	if errors.Is(err, busy) {
		fail(w, 409, "conversation_busy")
		return
	}
	result(w, 202, run, err)
}

func (s *Server) run(w http.ResponseWriter, req *http.Request) {
	r, err := readRun(s.db.QueryRow(req.Context(), `SELECT `+runColumns+` FROM control_plane.agent_runs WHERE id=$1`, req.PathValue("id")))
	result(w, 200, r, err)
}

// Terminal transitions contend for the same Run lock. Even after restart,
// another cancel returns the committed outcome without emitting a new event.
func (s *Server) cancel(w http.ResponseWriter, req *http.Request) {
	ctx, id := req.Context(), req.PathValue("id")
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		r, err := readRun(tx.QueryRow(ctx, `SELECT `+runColumns+` FROM control_plane.agent_runs WHERE id=$1 FOR UPDATE`, id))
		if err != nil || r.FinishedAt != nil {
			return err
		}
		return r.finish(ctx, tx, "cancelled", "operator_cancelled")
	})
	if err != nil {
		result(w, 200, nil, err)
		return
	}
	if stop, ok := s.requests.Load(id); ok {
		stop.(context.CancelFunc)()
	}
	s.run(w, req)
}

func (s *Server) runs(w http.ResponseWriter, req *http.Request) {
	rows, err := s.db.Query(req.Context(), `SELECT `+runColumns+` FROM control_plane.agent_runs WHERE conversation_id=$1 ORDER BY input_id`, req.PathValue("id"))
	if err != nil {
		fail(w, 503, "database_unavailable")
		return
	}
	runs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Run])
	result(w, 200, runs, err)
}

func (s *Server) events(w http.ResponseWriter, req *http.Request) {
	ctx, id := req.Context(), req.PathValue("id")
	cursor := req.Header.Get("Last-Event-ID")
	if cursor == "" {
		cursor = req.URL.Query().Get("after")
	}
	var after int64
	if cursor != "" {
		var err error
		after, err = strconv.ParseInt(cursor, 10, 64)
		if err != nil || after < 0 {
			fail(w, 400, "invalid_cursor")
			return
		}
	}
	// Check terminal state before scanning. Once terminal, all events are
	// visible to the following query in commit order, including the last one.
	var terminal bool
	check := func() error {
		return s.db.QueryRow(ctx, `SELECT finished_at IS NOT NULL FROM control_plane.agent_runs WHERE id=$1`, id).Scan(&terminal)
	}
	if err := check(); err != nil {
		result(w, 200, nil, err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		rows, err := s.db.Query(ctx, `SELECT id,payload FROM control_plane.agent_run_events
            WHERE run_id=$1 AND id>$2 ORDER BY id LIMIT 64`, id, after)
		if err != nil {
			return
		}
		type record struct {
			ID      int64
			Payload []byte
		}
		records, err := pgx.CollectRows(rows, pgx.RowToStructByPos[record])
		if err != nil {
			return
		}
		_ = rc.SetWriteDeadline(time.Now().Add(15 * time.Second))
		for _, e := range records {
			if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.ID, e.Payload); err != nil {
				return
			}
			after = e.ID
		}
		if rc.Flush() != nil {
			return
		}
		if len(records) == 64 {
			continue
		}
		if terminal {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if check() != nil {
			return
		}
	}
}
