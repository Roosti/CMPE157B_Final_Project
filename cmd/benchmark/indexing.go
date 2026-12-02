package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

type indexConfiguration struct{ Name, Index, DDL string }

var configurations = []indexConfiguration{
	{Name: "baseline"},
	{Name: "channel", Index: "experiment_channel_idx", DDL: "CREATE INDEX experiment_channel_idx ON messages(channel_id)"},
	{Name: "history", Index: "experiment_history_idx", DDL: "CREATE INDEX experiment_history_idx ON messages(channel_id, created_at DESC, message_id DESC)"},
}

type readResult struct {
	Name      string          `json:"name"`
	SamplesMS []float64       `json:"samples_ms"`
	Stats     statistics      `json:"stats"`
	Plan      json.RawMessage `json:"explain_analyze_buffers"`
}

type writeResult struct {
	SQL          string     `json:"sql"`
	SamplesMS    []float64  `json:"samples_ms"`
	Stats        statistics `json:"stats"`
	Seconds      float64    `json:"measured_loop_seconds"`
	CommittedTPS float64    `json:"committed_per_second"`
	RowsBefore   int64      `json:"rows_before"`
	RowsAfter    int64      `json:"rows_after"`
}

type caseResult struct {
	Dataset       string       `json:"dataset"`
	Messages      int64        `json:"original_messages"`
	Clone         string       `json:"removed_clone"`
	Round         int          `json:"round"`
	Configuration string       `json:"configuration"`
	IndexDDL      string       `json:"index_ddl"`
	BuildMS       float64      `json:"index_build_ms"`
	IndexBytes    int64        `json:"added_index_bytes_before_writes"`
	Reads         []readResult `json:"reads"`
	Writes        writeResult  `json:"writes"`
}

func measureCase(ctx context.Context, conn *pgx.Conn, d dataset, c indexConfiguration, o options, round int) (caseResult, error) {
	result := caseResult{Dataset: d.Database, Messages: d.Messages, Round: round, Configuration: c.Name, IndexDDL: c.DDL}
	if len(d.Writes) != o.WriteWarmup+o.Writes || o.Writes < 1 || o.Trials < 1 {
		return result, fmt.Errorf("invalid trial counts or write workload")
	}
	var count int64
	var indexes int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM messages`).Scan(&count); err != nil {
		return result, err
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema()`).Scan(&indexes); err != nil {
		return result, err
	}
	if count != d.Messages || indexes != 7 {
		return result, fmt.Errorf("clone did not start with the reference row count and seven indexes")
	}
	if c.DDL != "" {
		start := time.Now()
		if _, err := conn.Exec(ctx, c.DDL); err != nil {
			return result, err
		}
		result.BuildMS = float64(time.Since(start).Nanoseconds()) / 1e6
		if err := conn.QueryRow(ctx, `SELECT pg_relation_size($1::regclass)`, c.Index).Scan(&result.IndexBytes); err != nil {
			return result, err
		}
	}
	for _, w := range d.Reads {
		measurement := readResult{Name: w.Name, SamplesMS: make([]float64, 0, o.Trials)}
		for trial := -o.Warmup; trial < o.Trials; trial++ {
			start := time.Now()
			ids, err := readIDs(ctx, conn, w)
			elapsed := float64(time.Since(start).Nanoseconds()) / 1e6
			if err != nil {
				return result, err
			}
			if !slices.Equal(ids, w.ExpectedIDs) {
				return result, fmt.Errorf("%s: index changed the returned message IDs or ordering", w.Name)
			}
			if trial >= 0 {
				measurement.SamplesMS = append(measurement.SamplesMS, elapsed)
			}
		}
		measurement.Stats = summarize(measurement.SamplesMS)
		// EXPLAIN instrumentation is outside the ordinary query latency samples.
		if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+w.SQL, w.Args...).Scan(&measurement.Plan); err != nil {
			return result, err
		}
		result.Reads = append(result.Reads, measurement)
	}
	result.Writes = writeResult{SQL: insertSQL, RowsBefore: count, SamplesMS: make([]float64, 0, o.Writes)}
	var measuredStart time.Time
	for i, row := range d.Writes {
		if i == o.WriteWarmup {
			measuredStart = time.Now()
		}
		created := d.LastTime.Add(time.Second + time.Duration(i)*time.Millisecond)
		start := time.Now()
		tag, err := conn.Exec(ctx, insertSQL, row.ChannelID, row.AuthorID, row.Body, created)
		elapsed := float64(time.Since(start).Nanoseconds()) / 1e6
		if err != nil {
			return result, err
		}
		if tag.RowsAffected() != 1 {
			return result, fmt.Errorf("insert did not commit one message")
		}
		if i >= o.WriteWarmup {
			result.Writes.SamplesMS = append(result.Writes.SamplesMS, elapsed)
		}
	}
	result.Writes.Seconds = time.Since(measuredStart).Seconds()
	result.Writes.Stats = summarize(result.Writes.SamplesMS)
	result.Writes.CommittedTPS = float64(o.Writes) / result.Writes.Seconds
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM messages`).Scan(&result.Writes.RowsAfter); err != nil {
		return result, err
	}
	if result.Writes.RowsAfter != d.Messages+int64(o.WriteWarmup+o.Writes) {
		return result, fmt.Errorf("committed insert count mismatch")
	}
	return result, nil
}
