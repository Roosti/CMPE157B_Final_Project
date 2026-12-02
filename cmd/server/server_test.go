package main

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestParsePage(t *testing.T) {
	valid := []string{
		"", "limit=1", "limit=100&offset=25",
		"limit=2&before_created_at=2026-12-01T12:00:00.123456Z&before_message_id=12",
	}
	for _, query := range valid {
		t.Run(query, func(t *testing.T) {
			q, err := url.ParseQuery(query)
			if err != nil {
				t.Fatal(err)
			}
			p, err := parsePage(q)
			if err != nil {
				t.Fatal(err)
			}
			if query == "" && (p.Limit != 50 || p.Offset != 0 || p.BeforeID != 0) {
				t.Fatalf("unexpected defaults: %+v", p)
			}
			if p.BeforeID != 0 && (p.BeforeID != 12 || p.BeforeTime.Nanosecond() != 123456000) {
				t.Fatalf("cursor changed precision: %+v", p)
			}
		})
	}
	invalid := []string{
		"limit=0", "limit=101", "limit=-1", "limit=x", "limit=", "limit=1&limit=2",
		"offset=-1", "offset=x", "offset=9223372036854775808", "page=1",
		"before_created_at=2026-12-01T12:00:00Z", "before_message_id=1",
		"before_created_at=invalid&before_message_id=1",
		"before_created_at=2026-12-01T12:00:00.123456789Z&before_message_id=1",
		"before_created_at=2026-12-01T12:00:00Z&before_message_id=0",
		"before_created_at=2026-12-01T12:00:00Z&before_message_id=1&offset=0",
	}
	for _, query := range invalid {
		t.Run(query, func(t *testing.T) {
			q, _ := url.ParseQuery(query)
			if _, err := parsePage(q); err == nil {
				t.Fatal("expected invalid pagination to be rejected")
			}
		})
	}
}

func TestRequestValidation(t *testing.T) {
	tests := []struct {
		name, method, path, body, contentType string
		status                                int
	}{
		{"malformed", "POST", "/users", `{`, "application/json", 400},
		{"unknown field", "POST", "/users", `{"username":"a","display_name":"A","admin":true}`, "application/json", 400},
		{"multiple values", "POST", "/users", `{"username":"a","display_name":"A"}{}`, "application/json", 400},
		{"trailing garbage", "POST", "/users", `{"username":"a","display_name":"A"}x`, "application/json", 400},
		{"null", "POST", "/users", `null`, "application/json", 400},
		{"array", "POST", "/users", `[]`, "application/json", 400},
		{"missing fields", "POST", "/users", `{}`, "application/json", 400},
		{"blank name", "POST", "/users", `{"username":" \t","display_name":"A"}`, "application/json", 400},
		{"wrong type", "POST", "/users", `{"username":123,"display_name":"A"}`, "application/json", 400},
		{"missing content type", "POST", "/users", `{}`, "", 415},
		{"wrong content type", "POST", "/users", `{}`, "text/plain", 415},
		{"large body", "POST", "/users", `{"username":"` + strings.Repeat("x", 64<<10) + `"}`, "application/json", 413},
		{"large trailing whitespace", "POST", "/users", `{"username":"a","display_name":"A"}` + strings.Repeat(" ", 64<<10), "application/json", 413},
		{"invalid path", "GET", "/channels/abc/messages", "", "", 400},
		{"negative path", "GET", "/channels/-1/messages", "", "", 400},
		{"overflow path", "GET", "/channels/9223372036854775808/messages", "", "", 400},
		{"bad pagination", "GET", "/channels/1/messages?limit=0", "", "", 400},
		{"invalid owner", "POST", "/servers", `{"server_name":"DB","owner_user_id":0}`, "application/json", 400},
		{"blank server", "POST", "/servers", `{"server_name":" ","owner_user_id":1}`, "application/json", 400},
		{"invalid member", "POST", "/servers/1/members", `{"user_id":-1}`, "application/json", 400},
		{"blank channel", "POST", "/servers/1/channels", `{"channel_name":""}`, "application/json", 400},
		{"blank message", "POST", "/channels/1/messages", `{"author_user_id":1,"message_body":"\n"}`, "application/json", 400},
		{"invalid author", "POST", "/channels/1/messages", `{"author_user_id":0,"message_body":"Hello"}`, "application/json", 400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			r.Header.Set("Content-Type", tt.contentType)
			w := httptest.NewRecorder()
			// Invalid requests must be rejected before touching a database.
			newHandler(nil).ServeHTTP(w, r)
			if w.Code != tt.status || w.Header().Get("Content-Type") != "application/json" {
				t.Fatalf("got %d %s, want %d", w.Code, w.Body, tt.status)
			}
		})
	}
	for _, tt := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/users", 405}, {"DELETE", "/channels/1/messages", 405}, {"GET", "/missing", 404},
	} {
		r := httptest.NewRequest(tt.method, tt.path, nil)
		w := httptest.NewRecorder()
		newHandler(nil).ServeHTTP(w, r)
		if w.Code != tt.status {
			t.Fatalf("%s %s: got %d, want %d", tt.method, tt.path, w.Code, tt.status)
		}
	}
}

func TestDatabaseErrorResponses(t *testing.T) {
	for _, tt := range []struct {
		err    error
		status int
	}{
		{pgx.ErrNoRows, 404},
		{&pgconn.PgError{Code: "23505"}, 409},
		{&pgconn.PgError{Code: "23503"}, 404},
		{&pgconn.PgError{Code: "42501"}, 403},
		{&pgconn.PgError{Code: "23514"}, 400},
		{&pgconn.PgError{Code: "23502"}, 400},
		{&pgconn.PgError{Code: "22001"}, 400},
		{&pgconn.PgError{Code: "40001"}, 409},
		{&pgconn.PgError{Code: "40P01"}, 409},
		{fmt.Errorf("wrapped: %w", context.DeadlineExceeded), 504},
		{context.Canceled, 504},
		{errors.New("private database detail"), 500},
	} {
		w := httptest.NewRecorder()
		writeDBError(w, tt.err)
		if w.Code != tt.status || strings.Contains(w.Body.String(), "private database detail") {
			t.Fatalf("%v: got %d %s, want %d", tt.err, w.Code, w.Body, tt.status)
		}
	}
}
