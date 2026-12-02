package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"math/rand"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	userCount    = 1000
	serverCount  = 10
	channelCount = 100
	bodyBytes    = 128
	analyzeSQL   = "ANALYZE users; ANALYZE servers; ANALYZE server_memberships; ANALYZE channels; ANALYZE messages;"
)

var startTime = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
var bodyPadding = strings.Repeat("synthetic channel message ", 6)

func channelServer(channelID int64) int64 { return (channelID-1)%serverCount + 1 }

func membershipRows() ([][]any, [][]int64) {
	rows := make([][]any, 0, 2*userCount)
	authors := make([][]int64, serverCount+1)
	for userID := int64(1); userID <= userCount; userID++ {
		for _, serverID := range []int64{(userID-1)%serverCount + 1, userID%serverCount + 1} {
			joinedAt := startTime.Add(-24 * time.Hour)
			if userID == serverID {
				joinedAt = startTime.Add(-48 * time.Hour)
			}
			rows = append(rows, []any{serverID, userID, joinedAt})
			authors[serverID] = append(authors[serverID], userID)
		}
	}
	return rows, authors
}

type messageSource struct {
	config  config
	nextID  int64
	random  *rand.Rand
	zipf    *rand.Zipf
	authors [][]int64
	hash    hash.Hash
}

func newMessageSource(c config, authors [][]int64) *messageSource {
	random := rand.New(rand.NewSource(c.Seed))
	return &messageSource{
		config: c, random: random, authors: authors, hash: sha256.New(),
		zipf: rand.NewZipf(random, 1.2, 1, channelCount-1),
	}
}

func (s *messageSource) Next() ([]any, error) {
	if s.nextID >= int64(s.config.Messages) {
		return nil, nil
	}
	s.nextID++
	channelID := int64(s.zipf.Uint64()) + 1
	authors := s.authors[channelServer(channelID)]
	authorID := authors[s.random.Intn(len(authors))]
	body := fmt.Sprintf("Message %010d from user %06d: ", s.nextID, authorID) + bodyPadding
	body = body[:bodyBytes]
	createdAt := startTime.Add(time.Duration((s.nextID-1)/10) * time.Second)
	// Canonical fingerprint: four little-endian int64s followed by 128 body bytes.
	var fields [32]byte
	for i, value := range []int64{s.nextID, channelID, authorID, createdAt.UnixMicro()} {
		binary.LittleEndian.PutUint64(fields[i*8:], uint64(value))
	}
	s.hash.Write(fields[:])
	s.hash.Write([]byte(body))
	return []any{s.nextID, channelID, authorID, body, createdAt}, nil
}

func load(ctx context.Context, conn *pgx.Conn, c config, scripts [][]byte) (string, error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(context.Background())
	for _, script := range scripts {
		if _, err := tx.Exec(ctx, string(script)); err != nil {
			return "", err
		}
	}
	users := make([][]any, 0, userCount)
	servers := make([][]any, 0, serverCount)
	channels := make([][]any, 0, channelCount)
	for id := int64(1); id <= userCount; id++ {
		users = append(users, []any{id, fmt.Sprintf("user_%06d", id), fmt.Sprintf("User %d", id), startTime.Add(-72 * time.Hour)})
	}
	for id := int64(1); id <= serverCount; id++ {
		servers = append(servers, []any{id, fmt.Sprintf("Server %02d", id), id, startTime.Add(-48 * time.Hour)})
	}
	memberships, authors := membershipRows()
	for id := int64(1); id <= channelCount; id++ {
		channels = append(channels, []any{id, channelServer(id), fmt.Sprintf("channel_%03d", id), startTime.Add(-12 * time.Hour)})
	}
	for _, table := range []struct {
		name    string
		columns []string
		rows    [][]any
	}{
		{"users", []string{"user_id", "username", "display_name", "created_at"}, users},
		{"servers", []string{"server_id", "server_name", "owner_user_id", "created_at"}, servers},
		{"server_memberships", []string{"server_id", "user_id", "joined_at"}, memberships},
		{"channels", []string{"channel_id", "server_id", "channel_name", "created_at"}, channels},
	} {
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{table.name}, table.columns, pgx.CopyFromRows(table.rows)); err != nil {
			return "", err
		}
	}
	source := newMessageSource(c, authors)
	copied, err := tx.CopyFrom(ctx, pgx.Identifier{"messages"},
		[]string{"message_id", "channel_id", "author_user_id", "message_body", "created_at"},
		pgx.CopyFromFunc(source.Next))
	if err != nil {
		return "", err
	}
	if copied != int64(c.Messages) {
		return "", fmt.Errorf("copied %d messages, expected %d", copied, c.Messages)
	}
	// COPY accepts explicit identity values but does not advance their sequences.
	for _, sequence := range []struct {
		table, column string
		maximum       int64
	}{
		{"users", "user_id", userCount}, {"servers", "server_id", serverCount},
		{"channels", "channel_id", channelCount}, {"messages", "message_id", int64(c.Messages)},
	} {
		if _, err := tx.Exec(ctx, `SELECT setval(pg_get_serial_sequence($1, $2)::regclass, $3, true)`,
			sequence.table, sequence.column, sequence.maximum); err != nil {
			return "", err
		}
	}
	var valid bool
	err = tx.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM users) = $1 AND
		(SELECT count(*) FROM servers) = $2 AND
		(SELECT count(*) FROM server_memberships) = $3 AND
		(SELECT count(*) FROM channels) = $4 AND
		(SELECT count(*) FROM messages) = $5 AND
		(SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema()) = 7 AND
		NOT EXISTS (
		    SELECT 1 FROM servers s LEFT JOIN server_memberships sm
		    ON sm.server_id = s.server_id AND sm.user_id = s.owner_user_id
		    WHERE sm.user_id IS NULL
		) AND NOT EXISTS (
		    SELECT 1 FROM messages m JOIN channels c ON c.channel_id = m.channel_id
		    LEFT JOIN server_memberships sm ON sm.server_id = c.server_id AND sm.user_id = m.author_user_id
		    WHERE sm.user_id IS NULL
		) AND NOT EXISTS (SELECT 1 FROM messages WHERE octet_length(message_body) <> $6)`,
		userCount, serverCount, 2*userCount, channelCount, c.Messages, bodyBytes).Scan(&valid)
	if err != nil {
		return "", err
	}
	if !valid {
		return "", errors.New("dataset validation failed: counts, membership, body size, or baseline indexes")
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return hex.EncodeToString(source.hash.Sum(nil)), nil
}
