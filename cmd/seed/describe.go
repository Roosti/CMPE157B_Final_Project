package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"runtime"
	"time"

	"github.com/jackc/pgx/v5"
)

type channelStat struct {
	ChannelID int64 `json:"channel_id"`
	ServerID  int64 `json:"server_id"`
	Messages  int64 `json:"messages"`
}

type baselinePlan struct {
	Name      string          `json:"name"`
	ChannelID int64           `json:"channel_id"`
	SQL       string          `json:"sql"`
	Limit     int             `json:"limit"`
	Plan      json.RawMessage `json:"explain_analyze_buffers"`
}

func describe(ctx context.Context, conn *pgx.Conn, c config, scripts [][]byte, digest string) (map[string]any, error) {
	manifest := map[string]any{
		"generator_version": "1", "config": c, "recorded_at": time.Now().UTC(),
		"go_version": runtime.Version(), "generated_message_sha256": digest,
		"rows": map[string]int{"users": userCount, "servers": serverCount,
			"server_memberships": 2 * userCount, "channels": channelCount, "messages": c.Messages},
		"distribution": map[string]any{"model": "Zipf", "s": 1.2, "v": 1,
			"body_bytes": bodyBytes, "first_timestamp": startTime,
			"last_timestamp":  startTime.Add(time.Duration((c.Messages-1)/10) * time.Second),
			"timestamp_model": "10 messages share each simulated second"},
		"validation":            "passed: row counts, owner/author memberships, 128-byte bodies, seven indexes; foreign keys enforced during COPY",
		"plan_cache_conditions": "initial diagnostic plans after load, validation, and ANALYZE; not cold-cache or repeated benchmark results",
	}
	for i, name := range []string{"schema_sha256", "operations_sha256"} {
		hash := sha256.Sum256(scripts[i])
		manifest[name] = hex.EncodeToString(hash[:])
	}
	var version string
	if err := conn.QueryRow(ctx, "SELECT version()").Scan(&version); err != nil {
		return nil, err
	}
	manifest["postgresql_version"] = version
	settings := make(map[string]string)
	for _, name := range []string{"shared_buffers", "work_mem", "effective_cache_size", "max_connections",
		"synchronous_commit", "fsync", "full_page_writes", "default_transaction_isolation", "TimeZone"} {
		var value string
		if err := conn.QueryRow(ctx, "SELECT current_setting($1)", name).Scan(&value); err != nil {
			return nil, err
		}
		settings[name] = value
	}
	manifest["postgresql_settings"] = settings
	rows, err := conn.Query(ctx, `SELECT c.channel_id, c.server_id, count(m.message_id)
		FROM channels c LEFT JOIN messages m ON m.channel_id = c.channel_id
		GROUP BY c.channel_id, c.server_id ORDER BY count(m.message_id) DESC, c.channel_id`)
	if err != nil {
		return nil, err
	}
	channels, err := pgx.CollectRows(rows, pgx.RowToStructByPos[channelStat])
	if err != nil {
		return nil, err
	}
	manifest["channels_by_activity"] = channels
	indexes := make(map[string]string)
	rows, err = conn.Query(ctx, "SELECT indexname, indexdef FROM pg_indexes WHERE schemaname = current_schema() ORDER BY indexname")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name, definition string
		if err := rows.Scan(&name, &definition); err != nil {
			rows.Close()
			return nil, err
		}
		indexes[name] = definition
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	manifest["baseline_indexes"] = indexes
	var databaseBytes, tableBytes, indexBytes int64
	if err := conn.QueryRow(ctx, `SELECT pg_database_size(current_database()),
		pg_relation_size('messages'), pg_indexes_size('messages')`).
		Scan(&databaseBytes, &tableBytes, &indexBytes); err != nil {
		return nil, err
	}
	manifest["storage_bytes"] = map[string]int64{"database": databaseBytes,
		"messages_heap": tableBytes, "messages_indexes": indexBytes}
	var plans []baselinePlan
	for i, position := range []int{0, len(channels) / 2, len(channels) - 1} {
		query := `SELECT message_id, channel_id, author_user_id, message_body, created_at
FROM messages WHERE channel_id = $1 ORDER BY created_at DESC, message_id DESC LIMIT $2`
		plan := baselinePlan{Name: []string{"hot", "median", "quiet"}[i], ChannelID: channels[position].ChannelID, SQL: query, Limit: 50}
		if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, plan.ChannelID, plan.Limit).
			Scan(&plan.Plan); err != nil {
			return nil, fmt.Errorf("baseline plan: %w", err)
		}
		plans = append(plans, plan)
	}
	manifest["baseline_plans"] = plans
	return manifest, nil
}
