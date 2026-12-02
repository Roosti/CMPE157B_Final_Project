package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type User struct {
	UserID      int64     `json:"user_id"`
	Username    string    `json:"username"`
	DisplayName string    `json:"display_name"`
	CreatedAt   time.Time `json:"created_at"`
}

type Server struct {
	ServerID    int64     `json:"server_id"`
	ServerName  string    `json:"server_name"`
	OwnerUserID int64     `json:"owner_user_id"`
	CreatedAt   time.Time `json:"created_at"`
}

type Membership struct {
	ServerID int64     `json:"server_id"`
	UserID   int64     `json:"user_id"`
	JoinedAt time.Time `json:"joined_at"`
}

type Channel struct {
	ChannelID   int64     `json:"channel_id"`
	ServerID    int64     `json:"server_id"`
	ChannelName string    `json:"channel_name"`
	CreatedAt   time.Time `json:"created_at"`
}

type Message struct {
	MessageID    int64     `json:"message_id"`
	ChannelID    int64     `json:"channel_id"`
	AuthorUserID int64     `json:"author_user_id"`
	MessageBody  string    `json:"message_body"`
	CreatedAt    time.Time `json:"created_at"`
}

type api struct{ db *pgxpool.Pool }

func newHandler(db *pgxpool.Pool) http.Handler {
	a := &api{db: db}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /users", a.createUser)
	mux.HandleFunc("POST /servers", a.createServer)
	mux.HandleFunc("POST /servers/{id}/members", a.joinServer)
	mux.HandleFunc("POST /servers/{id}/channels", a.createChannel)
	mux.HandleFunc("POST /channels/{id}/messages", a.sendMessage)
	mux.HandleFunc("GET /channels/{id}/messages", a.listMessages)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (a *api) createUser(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if strings.TrimSpace(input.Username) == "" || strings.TrimSpace(input.DisplayName) == "" {
		writeError(w, http.StatusBadRequest, "username and display_name are required")
		return
	}
	var result User
	err := a.db.QueryRow(r.Context(), `
		INSERT INTO users (username, display_name) VALUES ($1, $2)
		RETURNING user_id, username, display_name, created_at`, input.Username, input.DisplayName).
		Scan(&result.UserID, &result.Username, &result.DisplayName, &result.CreatedAt)
	if err != nil {
		writeDBError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (a *api) createServer(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ServerName  string `json:"server_name"`
		OwnerUserID int64  `json:"owner_user_id"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if strings.TrimSpace(input.ServerName) == "" || input.OwnerUserID <= 0 {
		writeError(w, http.StatusBadRequest, "server_name and a positive owner_user_id are required")
		return
	}
	var result Server
	err := a.db.QueryRow(r.Context(), `
		SELECT server_id, server_name, owner_user_id, created_at FROM create_server($1, $2)`,
		input.ServerName, input.OwnerUserID).
		Scan(&result.ServerID, &result.ServerName, &result.OwnerUserID, &result.CreatedAt)
	if err != nil {
		writeDBError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (a *api) joinServer(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var input struct {
		UserID int64 `json:"user_id"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if input.UserID <= 0 {
		writeError(w, http.StatusBadRequest, "a positive user_id is required")
		return
	}
	var result Membership
	err := a.db.QueryRow(r.Context(), `
		INSERT INTO server_memberships (server_id, user_id) VALUES ($1, $2)
		RETURNING server_id, user_id, joined_at`, id, input.UserID).
		Scan(&result.ServerID, &result.UserID, &result.JoinedAt)
	if err != nil {
		writeDBError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (a *api) createChannel(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var input struct {
		ChannelName string `json:"channel_name"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if strings.TrimSpace(input.ChannelName) == "" {
		writeError(w, http.StatusBadRequest, "channel_name is required")
		return
	}
	var result Channel
	err := a.db.QueryRow(r.Context(), `
		INSERT INTO channels (server_id, channel_name) VALUES ($1, $2)
		RETURNING channel_id, server_id, channel_name, created_at`, id, input.ChannelName).
		Scan(&result.ChannelID, &result.ServerID, &result.ChannelName, &result.CreatedAt)
	if err != nil {
		writeDBError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (a *api) sendMessage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var input struct {
		AuthorUserID int64  `json:"author_user_id"`
		MessageBody  string `json:"message_body"`
	}
	if !readJSON(w, r, &input) {
		return
	}
	if input.AuthorUserID <= 0 || strings.TrimSpace(input.MessageBody) == "" {
		writeError(w, http.StatusBadRequest, "a positive author_user_id and message_body are required")
		return
	}
	var result Message
	err := a.db.QueryRow(r.Context(), `
		SELECT message_id, channel_id, author_user_id, message_body, created_at
		FROM send_message($1, $2, $3)`, id, input.AuthorUserID, input.MessageBody).
		Scan(&result.MessageID, &result.ChannelID, &result.AuthorUserID, &result.MessageBody, &result.CreatedAt)
	if err != nil {
		writeDBError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

type page struct {
	Limit      int
	Offset     int64
	BeforeTime time.Time
	BeforeID   int64
}

func parsePage(q url.Values) (page, error) {
	p := page{Limit: 50}
	for key, values := range q {
		if len(values) != 1 || (key != "limit" && key != "offset" &&
			key != "before_created_at" && key != "before_message_id") {
			return p, errors.New("unknown or repeated pagination parameter")
		}
	}
	var err error
	if q.Has("limit") {
		p.Limit, err = strconv.Atoi(q.Get("limit"))
		if err != nil || p.Limit < 1 || p.Limit > 100 {
			return p, errors.New("limit must be between 1 and 100")
		}
	}
	if q.Has("offset") {
		p.Offset, err = strconv.ParseInt(q.Get("offset"), 10, 64)
		if err != nil || p.Offset < 0 {
			return p, errors.New("offset must be a nonnegative integer")
		}
	}
	if q.Has("before_created_at") != q.Has("before_message_id") ||
		(q.Has("before_created_at") && q.Has("offset")) {
		return p, errors.New("provide both cursor fields, without offset")
	}
	if q.Has("before_created_at") {
		p.BeforeTime, err = time.Parse(time.RFC3339Nano, q.Get("before_created_at"))
		if err != nil || p.BeforeTime.Nanosecond()%1000 != 0 {
			return p, errors.New("before_created_at must be RFC3339 with at most microsecond precision")
		}
		p.BeforeID, err = strconv.ParseInt(q.Get("before_message_id"), 10, 64)
		if err != nil || p.BeforeID <= 0 {
			return p, errors.New("before_message_id must be a positive integer")
		}
	}
	return p, nil
}

func (a *api) listMessages(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	p, err := parsePage(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	query := `SELECT message_id, channel_id, author_user_id, message_body, created_at
		FROM messages WHERE channel_id = $1`
	args := []any{id, p.Limit, p.Offset}
	if p.BeforeID > 0 {
		query += ` AND (created_at, message_id) < ($2, $3)
			ORDER BY created_at DESC, message_id DESC LIMIT $4`
		args = []any{id, p.BeforeTime, p.BeforeID, p.Limit}
	} else {
		query += ` ORDER BY created_at DESC, message_id DESC LIMIT $2 OFFSET $3`
	}
	rows, err := a.db.Query(r.Context(), query, args...)
	if err != nil {
		writeDBError(w, err)
		return
	}
	defer rows.Close()
	result := make([]Message, 0)
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.MessageID, &m.ChannelID, &m.AuthorUserID, &m.MessageBody, &m.CreatedAt); err != nil {
			writeDBError(w, err)
			return
		}
		result = append(result, m)
	}
	if err := rows.Err(); err != nil {
		writeDBError(w, err)
		return
	}
	if len(result) == 0 {
		// Distinguish an empty/exhausted channel from a nonexistent channel.
		if err := a.db.QueryRow(r.Context(), `SELECT channel_id FROM channels WHERE channel_id = $1`, id).
			Scan(&id); err != nil {
			writeDBError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "path id must be a positive integer")
		return 0, false
	}
	return id, true
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(dst); err == nil {
		var extra any
		err = decoder.Decode(&extra)
		if err == io.EOF {
			return true
		}
		if err == nil {
			err = errors.New("multiple JSON values")
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "JSON body exceeds 64 KiB")
	} else {
		writeError(w, http.StatusBadRequest, "invalid JSON object or unknown fields")
	}
	return false
}

func writeDBError(w http.ResponseWriter, err error) {
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		writeError(w, http.StatusGatewayTimeout, "database request timed out or was canceled")
	case errors.Is(err, pgx.ErrNoRows):
		writeError(w, http.StatusNotFound, "resource not found")
	case errors.As(err, &pgErr):
		switch pgErr.Code {
		case "23505":
			writeError(w, http.StatusConflict, "resource already exists")
		case "23503":
			writeError(w, http.StatusNotFound, "referenced user, server, or channel does not exist")
		case "42501":
			writeError(w, http.StatusForbidden, "channel unavailable or author is not a server member")
		case "23502", "23514", "22001":
			writeError(w, http.StatusBadRequest, "input violates database constraints")
		case "40001", "40P01":
			writeError(w, http.StatusConflict, "transaction conflict; retry the request")
		default:
			log.Printf("database error: %v", err)
			writeError(w, http.StatusInternalServerError, "database operation failed")
		}
	default:
		log.Printf("database error: %v", err)
		writeError(w, http.StatusInternalServerError, "database operation failed")
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		log.Printf("encode response: %v", err)
		http.Error(w, "response encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(append(body, '\n')); err != nil {
		log.Printf("write response: %v", err)
	}
}
