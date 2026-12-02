package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(context.Background()) })
	schema := fmt.Sprintf("http_test_%d", time.Now().UnixNano())
	identifier := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+identifier+" CASCADE"); err != nil {
			t.Errorf("clean up test schema: %v", err)
		}
	})
	if _, err := admin.Exec(ctx, "SET search_path TO "+identifier); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../../sql/schema.sql", "../../sql/operations.sql"} {
		sql, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(ctx, string(sql)); err != nil {
			t.Fatal(err)
		}
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	config.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestAPIIntegration(t *testing.T) {
	pool := testDatabase(t)
	server := httptest.NewServer(newHandler(pool))
	t.Cleanup(server.Close)
	client := &http.Client{Timeout: 10 * time.Second}
	request := func(t *testing.T, method, path, body string, wantStatus int, result any) {
		t.Helper()
		r, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		response, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != wantStatus || response.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("%s %s: got %d %s, want %d", method, path, response.StatusCode, data, wantStatus)
		}
		if result != nil {
			if err := json.Unmarshal(data, result); err != nil {
				t.Fatal(err)
			}
		}
	}

	var alice, bob User
	request(t, "POST", "/users", `{"username":"alice","display_name":"Alice"}`, 201, &alice)
	request(t, "POST", "/users", `{"username":"bob","display_name":"Bob"}`, 201, &bob)
	if alice.UserID <= 0 || bob.UserID == alice.UserID || alice.CreatedAt.IsZero() {
		t.Fatalf("invalid users: %+v %+v", alice, bob)
	}
	request(t, "POST", "/users", `{"username":"alice","display_name":"Duplicate"}`, 409, nil)
	longName, _ := json.Marshal(map[string]string{"username": strings.Repeat("x", 51), "display_name": "Long"})
	request(t, "POST", "/users", string(longName), 400, nil)
	// A quote and SQL syntax remain ordinary parameter data.
	request(t, "POST", "/users", `{"username":"x'); DROP TABLE messages; --","display_name":"Literal"}`, 201, nil)

	var community Server
	request(t, "POST", "/servers", fmt.Sprintf(`{"server_name":"DB","owner_user_id":%d}`, alice.UserID), 201, &community)
	request(t, "POST", "/servers", `{"server_name":"Unknown owner","owner_user_id":999999}`, 404, nil)
	var ownerMembership bool
	if err := pool.QueryRow(context.Background(), `SELECT EXISTS (
		SELECT 1 FROM server_memberships WHERE server_id=$1 AND user_id=$2)`,
		community.ServerID, alice.UserID).Scan(&ownerMembership); err != nil || !ownerMembership {
		t.Fatalf("missing owner membership: %v", err)
	}
	channelPath := fmt.Sprintf("/servers/%d/channels", community.ServerID)
	var ch Channel
	request(t, "POST", channelPath, `{"channel_name":"general"}`, 201, &ch)
	request(t, "POST", channelPath, `{"channel_name":"general"}`, 409, nil)
	request(t, "POST", "/servers/999999/channels", `{"channel_name":"general"}`, 404, nil)
	historyPath := fmt.Sprintf("/channels/%d/messages", ch.ChannelID)
	var history []Message
	request(t, "GET", historyPath, "", 200, &history)
	if history == nil || len(history) != 0 {
		t.Fatalf("empty history must be [], got %#v", history)
	}
	request(t, "GET", "/channels/999999/messages", "", 404, nil)
	messageBody := fmt.Sprintf(`{"author_user_id":%d,"message_body":"Hello"}`, bob.UserID)
	request(t, "POST", historyPath, messageBody, 403, nil)
	request(t, "POST", "/channels/999999/messages", messageBody, 403, nil)
	memberPath := fmt.Sprintf("/servers/%d/members", community.ServerID)
	request(t, "POST", memberPath, fmt.Sprintf(`{"user_id":%d}`, bob.UserID), 201, nil)
	request(t, "POST", memberPath, fmt.Sprintf(`{"user_id":%d}`, bob.UserID), 409, nil)
	request(t, "POST", memberPath, `{"user_id":999999}`, 404, nil)
	request(t, "POST", "/servers/999999/members", fmt.Sprintf(`{"user_id":%d}`, bob.UserID), 404, nil)
	var sent Message
	request(t, "POST", historyPath, messageBody, 201, &sent)
	if sent.AuthorUserID != bob.UserID || sent.ChannelID != ch.ChannelID || sent.MessageBody != "Hello" {
		t.Fatalf("unexpected sent message: %+v", sent)
	}
	request(t, "GET", historyPath, "", 200, &history)
	if len(history) != 1 || history[0].MessageID != sent.MessageID {
		t.Fatalf("sent message not retrieved: %+v", history)
	}

	t.Run("pagination", func(t *testing.T) {
		var pages Channel
		request(t, "POST", channelPath, `{"channel_name":"pages"}`, 201, &pages)
		path := fmt.Sprintf("/channels/%d/messages", pages.ChannelID)
		// Tied timestamps exercise the ID tie-breaker; use nonzero microseconds.
		_, err := pool.Exec(context.Background(), `
			INSERT INTO messages (channel_id, author_user_id, message_body, created_at)
			SELECT $1, $2, 'same body', '2026-12-01 12:00:00.123456+00'::timestamptz
			    + (i % 2) * interval '1 second'
			FROM generate_series(1, 7) AS g(i)`, pages.ChannelID, alice.UserID)
		if err != nil {
			t.Fatal(err)
		}
		var expected []Message
		request(t, "GET", path+"?limit=100", "", 200, &expected)
		if len(expected) != 7 {
			t.Fatalf("expected 7 seeded messages, got %d", len(expected))
		}
		var keyset, offset []Message
		cursor := ""
		for position := 0; position <= len(expected)+2; position += 2 {
			var a, b []Message
			request(t, "GET", path+"?limit=2"+cursor, "", 200, &a)
			request(t, "GET", fmt.Sprintf("%s?limit=2&offset=%d", path, position), "", 200, &b)
			if !reflect.DeepEqual(a, b) {
				t.Fatalf("pagination mismatch at %d: %+v vs %+v", position, a, b)
			}
			keyset = append(keyset, a...)
			offset = append(offset, b...)
			if len(a) == 0 {
				break
			}
			last := a[len(a)-1]
			cursor = "&" + url.Values{
				"before_created_at": {last.CreatedAt.Format(time.RFC3339Nano)},
				"before_message_id": {fmt.Sprint(last.MessageID)},
			}.Encode()
		}
		if !reflect.DeepEqual(keyset, expected) || !reflect.DeepEqual(offset, expected) {
			t.Fatal("pagination skipped, duplicated, or reordered messages")
		}
		for i, m := range expected {
			if m.ChannelID != pages.ChannelID || m.CreatedAt.Nanosecond() != 123456000 ||
				(i > 0 && (m.CreatedAt.After(expected[i-1].CreatedAt) ||
					(m.CreatedAt.Equal(expected[i-1].CreatedAt) && m.MessageID >= expected[i-1].MessageID))) {
				t.Fatalf("incorrect channel, timestamp precision, or tie ordering: %+v", expected)
			}
		}
	})

	t.Run("concurrent sends", func(t *testing.T) {
		const workers = 16
		var before int
		if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM messages WHERE channel_id=$1", ch.ChannelID).
			Scan(&before); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errors := make(chan error, workers*2)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				response, err := client.Post(server.URL+historyPath, "application/json", strings.NewReader(messageBody))
				if err != nil {
					errors <- err
					return
				}
				defer response.Body.Close()
				if response.StatusCode != 201 {
					errors <- fmt.Errorf("send returned %d", response.StatusCode)
				}
				if _, err := io.Copy(io.Discard, response.Body); err != nil {
					errors <- err
				}
			}()
		}
		wg.Wait()
		close(errors)
		for err := range errors {
			t.Error(err)
		}
		var after int
		if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM messages WHERE channel_id=$1", ch.ChannelID).
			Scan(&after); err != nil || after-before != workers {
			t.Fatalf("expected %d committed sends, got %d: %v", workers, after-before, err)
		}
	})

	t.Run("canceled query", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		r := httptest.NewRequest("GET", historyPath, nil).WithContext(ctx)
		w := httptest.NewRecorder()
		newHandler(pool).ServeHTTP(w, r)
		if w.Code != 504 {
			t.Fatalf("expired request returned %d: %s", w.Code, w.Body)
		}
		if err := pool.Ping(context.Background()); err != nil {
			t.Fatalf("pool unusable after cancellation: %v", err)
		}
	})
}
