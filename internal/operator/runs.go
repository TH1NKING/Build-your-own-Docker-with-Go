package operator

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/agentrun"
	"github.com/jackc/pgx/v5"
)

type Run = agentrun.Run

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
		run, err = agentrun.Scan(tx.QueryRow(ctx, `INSERT INTO control_plane.agent_runs(conversation_id,input_id,budget_ns)
            VALUES($1,$2,$3) RETURNING `+agentrun.Columns, cid, id, s.budget.Nanoseconds()))
		if err != nil {
			return err
		}
		return run.Emit(ctx, tx, agentrun.Event{Type: "submitted"})
	})
	if errors.Is(err, busy) {
		fail(w, 409, "conversation_busy")
		return
	}
	result(w, 202, run, err)
}

func (s *Server) run(w http.ResponseWriter, req *http.Request) {
	r, err := agentrun.Scan(s.db.QueryRow(req.Context(), `SELECT `+agentrun.Columns+` FROM control_plane.agent_runs WHERE id=$1`, req.PathValue("id")))
	result(w, 200, r, err)
}

// Terminal transitions contend for the same Run lock. Even after restart,
// another cancel returns the committed outcome without emitting a new event.
func (s *Server) cancel(w http.ResponseWriter, req *http.Request) {
	var body *struct{}
	if !decode(w, req, &body) {
		return
	}
	if body == nil {
		fail(w, 400, "invalid_request")
		return
	}
	ctx, id := req.Context(), req.PathValue("id")
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		r, err := agentrun.Scan(tx.QueryRow(ctx, `SELECT `+agentrun.Columns+` FROM control_plane.agent_runs WHERE id=$1 FOR UPDATE`, id))
		if err != nil || r.FinishedAt != nil {
			return err
		}
		_, err = withReservation(ctx, tx, r, func(tx pgx.Tx, _ bool) error {
			return r.Finish(ctx, tx, "cancelled", "operator_cancelled")
		})
		return err
	})
	if err != nil {
		result(w, 200, nil, err)
		return
	}
	s.stopRequest(id)
	s.run(w, req)
}

func (s *Server) runs(w http.ResponseWriter, req *http.Request) {
	rows, err := s.db.Query(req.Context(), `SELECT `+agentrun.Columns+` FROM control_plane.agent_runs WHERE conversation_id=$1 ORDER BY input_id`, req.PathValue("id"))
	if err != nil {
		fail(w, 503, "database_unavailable")
		return
	}
	runs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Run])
	if len(runs) == 0 && err == nil {
		err = s.checkConversation(req)
	}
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
	var attempt int
	var answer string
	check := func() error {
		return s.db.QueryRow(ctx, `SELECT r.finished_at IS NOT NULL,r.attempts,COALESCE(m.content,'')
            FROM control_plane.agent_runs r LEFT JOIN control_plane.messages m ON m.id=r.answer_id
            WHERE r.id=$1`, id).Scan(&terminal, &attempt, &answer)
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
			payload, err := s.eventData(id, e.Payload, attempt, answer)
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", e.ID, payload); err != nil {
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

func (s *Server) eventData(run string, data []byte, attempt int, answer string) ([]byte, error) {
	var e agentrun.Event
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, err
	}
	switch e.Type {
	case "delta":
		// Older installations stored the preview itself. Preserve its
		// cursor without replaying abandoned provider output.
		e.Type, e.Text = "model_progress", ""
	case "model_progress":
		// The durable cursor records a byte range only. Its source can be
		// the active attempt or its committed answer, never another attempt.
		var text string
		if e.Attempt == attempt {
			text = answer
		}
		if request, ok := s.requests.Load(run); ok {
			if live := request.(*modelRequest); live.attempt == e.Attempt && text == "" {
				text, _ = live.text.Load().(string)
			}
		}
		if e.From >= 0 && e.From < e.To && e.To <= len(text) {
			e.Type, e.Text = "delta", text[e.From:e.To]
		}
		e.From, e.To = 0, 0
	default:
		return data, nil
	}
	return json.Marshal(e)
}
