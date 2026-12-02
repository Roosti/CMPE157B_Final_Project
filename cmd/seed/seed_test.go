package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestConfig(t *testing.T) {
	for _, c := range []config{
		{Database: "messaging", Messages: 10},
		{Database: "postgres", Messages: 10},
		{Database: "messaging_bench_", Messages: 10},
		{Database: "messaging_bench_test;DROP DATABASE messaging", Messages: 10},
		{Database: "messaging_bench_" + strings.Repeat("a", 64), Messages: 10},
		{Database: "messaging_bench_test", Messages: 0},
		{Database: "messaging_bench_test", Messages: -1},
		{Database: "messaging_bench_test", Messages: 10_000_001},
	} {
		if err := c.validate(); err == nil {
			t.Fatalf("expected unsafe or invalid configuration to fail: %+v", c)
		}
	}
	if err := (config{Database: "messaging_bench_test", Messages: 1, Seed: -1}).validate(); err != nil {
		t.Fatal(err)
	}
}

func TestDeterministicMessageStream(t *testing.T) {
	memberships, authors := membershipRows()
	if len(memberships) != 2*userCount {
		t.Fatalf("unexpected membership count: %d", len(memberships))
	}
	memberSet := make(map[[2]int64]bool)
	for _, row := range memberships {
		key := [2]int64{row[0].(int64), row[1].(int64)}
		if memberSet[key] {
			t.Fatalf("duplicate membership: %v", key)
		}
		memberSet[key] = true
	}
	for serverID := int64(1); serverID <= serverCount; serverID++ {
		if !memberSet[[2]int64{serverID, serverID}] || len(authors[serverID]) == 0 {
			t.Fatalf("missing owner or author set in server %d", serverID)
		}
	}
	collect := func(c config) ([][]any, string) {
		t.Helper()
		source := newMessageSource(c, authors)
		var result [][]any
		for {
			row, err := source.Next()
			if err != nil {
				t.Fatal(err)
			}
			if row == nil {
				break
			}
			result = append(result, row)
		}
		if row, err := source.Next(); err != nil || row != nil {
			t.Fatal("source must remain exhausted")
		}
		return result, hex.EncodeToString(source.hash.Sum(nil))
	}
	c := config{Messages: 37, Seed: 157}
	a, hashA := collect(c)
	b, hashB := collect(c)
	if !reflect.DeepEqual(a, b) || hashA != hashB || len(a) != c.Messages {
		t.Fatal("same seed and options must reproduce every message and its digest")
	}
	c.Messages = 74
	larger, _ := collect(c)
	if !reflect.DeepEqual(a, larger[:len(a)]) {
		t.Fatal("larger datasets must extend the same stream without changing its prefix")
	}
	c.Seed++
	c.Messages = 37
	_, differentHash := collect(c)
	if differentHash == hashA {
		t.Fatal("a different seed must change the data")
	}
	for i, row := range a {
		id, channelID, authorID := row[0].(int64), row[1].(int64), row[2].(int64)
		if id != int64(i+1) || channelID < 1 || channelID > channelCount ||
			!memberSet[[2]int64{channelServer(channelID), authorID}] || len(row[3].(string)) != bodyBytes ||
			!row[4].(time.Time).Equal(startTime.Add(time.Duration(i/10)*time.Second)) {
			t.Fatalf("invalid generated message: %v", row)
		}
	}
}

func testConnection(t *testing.T) *pgx.Conn {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	schema := pgx.Identifier{fmt.Sprintf("seed_test_%d", time.Now().UnixNano())}.Sanitize()
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	if _, err := conn.Exec(ctx, "SET search_path TO "+schema); err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestLoadIntegration(t *testing.T) {
	conn := testConnection(t)
	scripts := make([][]byte, 0, 2)
	for _, name := range []string{"schema.sql", "operations.sql"} {
		sql, err := os.ReadFile("../../sql/" + name)
		if err != nil {
			t.Fatal(err)
		}
		scripts = append(scripts, sql)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := config{Database: "messaging_bench_test", Messages: 37, Seed: 157}
	digest, err := load(ctx, conn, c, scripts)
	if err != nil {
		t.Fatal(err)
	}
	_, authors := membershipRows()
	expected := newMessageSource(c, authors)
	rows, err := conn.Query(ctx, `SELECT message_id, channel_id, author_user_id, message_body, created_at
		FROM messages ORDER BY message_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, channelID, authorID int64
		var body string
		var created time.Time
		if err := rows.Scan(&id, &channelID, &authorID, &body, &created); err != nil {
			t.Fatal(err)
		}
		want, _ := expected.Next()
		if want == nil || !reflect.DeepEqual(want, []any{id, channelID, authorID, body, created.UTC()}) {
			t.Fatalf("stored message differs from generated message: %v vs %v", want, id)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if expected.nextID != int64(c.Messages) || digest != hex.EncodeToString(expected.hash.Sum(nil)) {
		t.Fatal("stored message count or fingerprint differs")
	}
	if _, err := conn.Exec(ctx, analyzeSQL); err != nil {
		t.Fatal(err)
	}
	manifest, err := describe(ctx, conn, c, scripts, digest)
	if err != nil || len(manifest["baseline_indexes"].(map[string]string)) != 7 ||
		len(manifest["channels_by_activity"].([]channelStat)) != channelCount {
		t.Fatalf("invalid metadata: %v", err)
	}
	// Test normal application writes after explicit-ID COPY, including all four sequences.
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	var userID, serverID, channelID, messageID int64
	if err := tx.QueryRow(ctx, `INSERT INTO users(username, display_name) VALUES ('after_copy', 'After COPY') RETURNING user_id`).
		Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT server_id FROM create_server('After COPY', $1)`, userID).Scan(&serverID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO channels(server_id, channel_name) VALUES ($1, 'after_copy') RETURNING channel_id`, serverID).
		Scan(&channelID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT message_id FROM send_message($1, $2, 'After COPY')`, channelID, userID).Scan(&messageID); err != nil {
		t.Fatal(err)
	}
	if userID != userCount+1 || serverID != serverCount+1 || channelID != channelCount+1 || messageID != int64(c.Messages+1) {
		t.Fatal("identity sequences were not advanced after COPY")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// Force a mid-COPY failure in a fresh schema; all tables and parent rows must roll back.
	failed := testConnection(t)
	badScripts := [][]byte{scripts[0], append(append([]byte{}, scripts[1]...), []byte("\nALTER TABLE messages ADD CHECK (message_id < 20);")...)}
	_, err = load(ctx, failed, c, badScripts)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("expected injected CHECK failure during COPY, got %v", err)
	}
	var empty bool
	if err := failed.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = current_schema())`).Scan(&empty); err != nil || !empty {
		t.Fatalf("failed load left partial tables: %v", err)
	}
}
