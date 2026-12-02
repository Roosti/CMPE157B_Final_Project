package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

const selectMessages = `SELECT message_id, channel_id, author_user_id, message_body, created_at FROM messages WHERE channel_id=$1`
const recentSQL = selectMessages + ` ORDER BY created_at DESC, message_id DESC LIMIT $2`
const rangeSQL = selectMessages + ` AND created_at >= $2 AND created_at < $3 ORDER BY created_at DESC, message_id DESC LIMIT $4`
const insertSQL = `INSERT INTO messages(channel_id, author_user_id, message_body, created_at) VALUES ($1,$2,$3,$4)`

type statistics struct {
	Count int     `json:"count"`
	Mean  float64 `json:"mean_ms"`
	P50   float64 `json:"p50_ms"`
	P95   float64 `json:"p95_ms"`
}

func summarize(samples []float64) statistics {
	ordered := slices.Clone(samples)
	slices.Sort(ordered)
	var sum float64
	for _, sample := range samples {
		sum += sample
	}
	return statistics{Count: len(samples), Mean: sum / float64(len(samples)),
		P50: ordered[int(math.Ceil(.50*float64(len(samples))))-1],
		P95: ordered[int(math.Ceil(.95*float64(len(samples))))-1]}
}

type workload struct {
	Name            string  `json:"name"`
	ChannelID       int64   `json:"channel_id"`
	ChannelMessages int64   `json:"channel_messages"`
	SQL             string  `json:"sql"`
	Args            []any   `json:"args"`
	ExpectedIDs     []int64 `json:"expected_ids"`
}

type insertRow struct {
	ChannelID, AuthorID int64
	Body                string
}

type dataset struct {
	Database string            `json:"database"`
	Messages int64             `json:"messages"`
	Version  string            `json:"postgresql_version"`
	Settings map[string]string `json:"postgresql_settings"`
	Reads    []workload        `json:"read_workloads"`
	LastTime time.Time         `json:"last_original_timestamp"`
	Writes   []insertRow       `json:"-"`
}

func readIDs(ctx context.Context, conn *pgx.Conn, w workload) ([]int64, error) {
	rows, err := conn.Query(ctx, w.SQL, w.Args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]int64, 0, 50)
	for rows.Next() {
		var id, channel, author int64
		var body string
		var created time.Time
		if err := rows.Scan(&id, &channel, &author, &body, &created); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func loadDataset(ctx context.Context, conn *pgx.Conn, name string, o options) (dataset, error) {
	d := dataset{Database: name, Settings: make(map[string]string)}
	var indexes int
	var firstTime time.Time
	if err := conn.QueryRow(ctx, `SELECT count(*), min(created_at), max(created_at) FROM messages`).
		Scan(&d.Messages, &firstTime, &d.LastTime); err != nil {
		return d, err
	}
	if d.Messages < int64(o.WriteWarmup+o.Writes) {
		return d, errors.New("reference dataset has too few rows for the fixed write workload")
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema()`).Scan(&indexes); err != nil {
		return d, err
	}
	if indexes != 7 {
		return d, fmt.Errorf("reference %s has %d indexes; expected seven", name, indexes)
	}
	if err := conn.QueryRow(ctx, `SELECT version()`).Scan(&d.Version); err != nil {
		return d, err
	}
	for _, setting := range []string{"shared_buffers", "work_mem", "effective_cache_size", "random_page_cost",
		"max_parallel_workers_per_gather", "max_parallel_maintenance_workers", "max_connections", "maintenance_work_mem",
		"fsync", "synchronous_commit", "full_page_writes", "checkpoint_timeout", "max_wal_size", "autovacuum"} {
		var value string
		if err := conn.QueryRow(ctx, `SELECT current_setting($1)`, setting).Scan(&value); err != nil {
			return d, err
		}
		d.Settings[setting] = value
	}
	rows, err := conn.Query(ctx, `SELECT channel_id, count(*) FROM messages GROUP BY channel_id ORDER BY count(*) DESC, channel_id`)
	if err != nil {
		return d, err
	}
	var channels []struct{ id, count int64 }
	for rows.Next() {
		var c struct{ id, count int64 }
		if err := rows.Scan(&c.id, &c.count); err != nil {
			rows.Close()
			return d, err
		}
		channels = append(channels, c)
	}
	if err := rows.Err(); err != nil {
		return d, err
	}
	for i, position := range []int{0, len(channels) / 2, len(channels) - 1} {
		c := channels[position]
		role := []string{"hot", "median", "quiet"}[i]
		lower := d.LastTime.Add(-d.LastTime.Sub(firstTime) / 4)
		upper := d.LastTime.Add(time.Microsecond)
		for _, w := range []workload{
			{Name: "recent_" + role, ChannelID: c.id, ChannelMessages: c.count, SQL: recentSQL, Args: []any{c.id, int64(50)}},
			{Name: "range_" + role, ChannelID: c.id, ChannelMessages: c.count, SQL: rangeSQL, Args: []any{c.id, lower, upper, int64(50)}},
		} {
			w.ExpectedIDs, err = readIDs(ctx, conn, w)
			if err != nil {
				return d, err
			}
			d.Reads = append(d.Reads, w)
		}
	}
	rows, err = conn.Query(ctx, `SELECT channel_id, author_user_id, message_body FROM messages ORDER BY message_id LIMIT $1`, int64(o.WriteWarmup+o.Writes))
	if err != nil {
		return d, err
	}
	for rows.Next() {
		var row insertRow
		if err := rows.Scan(&row.ChannelID, &row.AuthorID, &row.Body); err != nil {
			rows.Close()
			return d, err
		}
		d.Writes = append(d.Writes, row)
	}
	if err := rows.Err(); err != nil {
		return d, err
	}
	if len(d.Writes) != o.WriteWarmup+o.Writes {
		return d, errors.New("reference dataset changed while preparing write inputs")
	}
	return d, nil
}
