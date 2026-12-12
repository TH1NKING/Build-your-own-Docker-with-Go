// Package operator serves the private, single-operator Control Plane API.
package operator

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/model"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Server struct {
	requests sync.Map // Run ID to in-flight model context.CancelFunc
	budget   time.Duration
	provider *model.Client
	db       *pgxpool.Pool
}

type Conversation struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
}

type Message struct {
	ID             int64     `json:"id"`
	ConversationID string    `json:"conversation_id"`
	Role           string    `json:"role"`
	Content        string    `json:"content"`
	CreatedAt      time.Time `json:"created_at"`
}

func New(db *pgxpool.Pool, provider *model.Client, budget time.Duration) *Server {
	return &Server{db: db, provider: provider, budget: budget}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	serveConsole(mux)
	mux.HandleFunc("POST /operator/v1/conversations", s.create)
	mux.HandleFunc("GET /operator/v1/conversations", s.list)
	mux.HandleFunc("GET /operator/v1/conversations/{id}", s.read)
	mux.HandleFunc("GET /operator/v1/conversations/{id}/messages", s.messages)
	mux.HandleFunc("POST /operator/v1/conversations/{id}/messages", s.submit)
	mux.HandleFunc("GET /operator/v1/conversations/{id}/runs", s.runs)
	mux.HandleFunc("GET /operator/v1/runs/{id}", s.run)
	mux.HandleFunc("GET /operator/v1/runs/{id}/events", s.events)
	mux.HandleFunc("POST /operator/v1/runs/{id}/cancel", s.cancel)
	// A loopback listener alone does not protect against DNS rebinding.
	return http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = strings.Trim(r.Host, "[]")
		}
		if host != "localhost" && !net.ParseIP(host).IsLoopback() {
			fail(w, 403, "local_host_required")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	}))
}

func respond(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

func fail(w http.ResponseWriter, status int, code string) {
	respond(w, status, map[string]string{"error": code})
}

func result(w http.ResponseWriter, status int, data any, err error) {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		fail(w, 404, "not_found")
	case err != nil:
		fail(w, 503, "database_unavailable")
	default:
		respond(w, status, data)
	}
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	d.DisallowUnknownFields()
	if media != "application/json" || d.Decode(dst) != nil || d.Decode(new(any)) != io.EOF {
		fail(w, 400, "invalid_request")
		return false
	}
	return true
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var in *struct {
		Title string `json:"title"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in == nil || len(in.Title) > 256 || strings.ContainsRune(in.Title, 0) {
		fail(w, 400, "invalid_title")
		return
	}
	var c Conversation
	err := s.db.QueryRow(r.Context(), `INSERT INTO control_plane.conversations(title)
        VALUES ($1) RETURNING id,title,created_at`, strings.TrimSpace(in.Title)).Scan(&c.ID, &c.Title, &c.CreatedAt)
	result(w, 201, c, err)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	rows, err := s.db.Query(r.Context(), `SELECT id,title,created_at FROM control_plane.conversations ORDER BY created_at DESC,id`)
	if err != nil {
		fail(w, 503, "database_unavailable")
		return
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Conversation])
	result(w, 200, items, err)
}

func (s *Server) read(w http.ResponseWriter, r *http.Request) {
	var c Conversation
	err := s.db.QueryRow(r.Context(), `SELECT id,title,created_at FROM control_plane.conversations WHERE id=$1`, r.PathValue("id")).Scan(&c.ID, &c.Title, &c.CreatedAt)
	result(w, 200, c, err)
}

func (s *Server) messages(w http.ResponseWriter, r *http.Request) {
	ctx, id := r.Context(), r.PathValue("id")
	rows, err := s.db.Query(ctx, `SELECT id,conversation_id,role,content,created_at FROM control_plane.messages
        WHERE conversation_id=$1 ORDER BY id`, id)
	if err != nil {
		fail(w, 503, "database_unavailable")
		return
	}
	messages, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Message])
	if len(messages) == 0 && err == nil {
		err = s.checkConversation(r)
	}
	result(w, 200, messages, err)
}

func (s *Server) checkConversation(r *http.Request) error {
	var id string
	return s.db.QueryRow(r.Context(), `SELECT id FROM control_plane.conversations WHERE id=$1`, r.PathValue("id")).Scan(&id)
}

func (s *Server) submit(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Content string `json:"content"`
	}
	if !decode(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.Content) == "" || strings.ContainsRune(in.Content, 0) || len(in.Content) > 32<<10 {
		fail(w, 400, "invalid_content")
		return
	}
	s.admit(w, r, in.Content)
}
