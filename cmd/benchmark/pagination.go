package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"runtime"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

const offsetSQL = selectMessages + ` ORDER BY created_at DESC, message_id DESC LIMIT $2 OFFSET $3`
const keysetSQL = selectMessages + ` AND (created_at,message_id) < ($2,$3) ORDER BY created_at DESC, message_id DESC LIMIT $4`

type paginationPage struct {
	Role            string    `json:"role"`
	ChannelID       int64     `json:"channel_id"`
	ChannelMessages int64     `json:"channel_messages"`
	Depth           int64     `json:"depth_rows_skipped"`
	CursorTime      time.Time `json:"cursor_created_at"`
	CursorID        int64     `json:"cursor_message_id"`
	CursorLookupMS  float64   `json:"cursor_lookup_ms_excluded"`
	ExpectedIDs     []int64   `json:"expected_ids"`
}

// Fixed depths allow cross-size comparisons. Relative depths also exercise
// the middle and oldest complete pages of smaller channels. All are page aligned.
func paginationDepths(count int64) []int64 {
	depths := []int64{0}
	for _, depth := range []int64{50, 500, 5000, 50000, 100000, 250000,
		count / 2 / 50 * 50, count * 9 / 10 / 50 * 50, (count - 50) / 50 * 50} {
		if depth > 0 && depth+50 <= count {
			depths = append(depths, depth)
		}
	}
	slices.Sort(depths)
	return slices.Compact(depths)
}

func (p paginationPage) query(method string) workload {
	w := workload{Name: fmt.Sprintf("%s_%d_%s", p.Role, p.Depth, method), ChannelID: p.ChannelID,
		ChannelMessages: p.ChannelMessages, ExpectedIDs: p.ExpectedIDs}
	if method == "offset" {
		w.SQL, w.Args = offsetSQL, []any{p.ChannelID, int64(50), p.Depth}
	} else if p.Depth == 0 {
		// A client has no cursor on the first page.
		w.SQL, w.Args = recentSQL, []any{p.ChannelID, int64(50)}
	} else {
		w.SQL, w.Args = keysetSQL, []any{p.ChannelID, p.CursorTime, p.CursorID, int64(50)}
	}
	return w
}

func preparePages(ctx context.Context, conn *pgx.Conn, channel workload, depths []int64) ([]paginationPage, error) {
	// Build the reference ordering once, independently of either paginated query.
	// Only IDs are retained; no message bodies are materialized in Go here.
	rows, err := conn.Query(ctx, `SELECT message_id FROM messages WHERE channel_id=$1
		ORDER BY created_at DESC,message_id DESC`, channel.ChannelID)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if int64(len(ids)) != channel.ChannelMessages {
		return nil, fmt.Errorf("%s channel count changed", channel.Name)
	}
	var pages []paginationPage
	for _, depth := range depths {
		if depth < 0 || depth > int64(len(ids)) {
			return nil, fmt.Errorf("invalid page depth %d", depth)
		}
		p := paginationPage{Role: channel.Name, ChannelID: channel.ChannelID, ChannelMessages: channel.ChannelMessages,
			Depth: depth, ExpectedIDs: slices.Clone(ids[depth:min(depth+50, int64(len(ids)))])}
		if depth > 0 {
			// This artificial random-position lookup is NOT part of keyset query
			// latency. A real sequential client already has this previous-row cursor.
			start := time.Now()
			err := conn.QueryRow(ctx, `SELECT created_at,message_id FROM messages WHERE channel_id=$1
				ORDER BY created_at DESC,message_id DESC LIMIT 1 OFFSET $2`, p.ChannelID, depth-1).
				Scan(&p.CursorTime, &p.CursorID)
			p.CursorLookupMS = float64(time.Since(start).Nanoseconds()) / 1e6
			if err != nil {
				return nil, err
			}
			if p.CursorID != ids[depth-1] {
				return nil, fmt.Errorf("cursor did not match reference ordering")
			}
		}
		pages = append(pages, p)
	}
	return pages, nil
}

type paginationRead struct {
	readResult
	Role   string `json:"role"`
	Depth  int64  `json:"depth_rows_skipped"`
	Method string `json:"method"`
	SQL    string `json:"sql"`
	Args   []any  `json:"args"`
}

func measurePagination(ctx context.Context, conn *pgx.Conn, pages []paginationPage, o options, round int) ([]paginationRead, error) {
	var results []paginationRead
	for pageIndex, page := range pages {
		log.Printf("  %s channel %d: depth %d of %d", page.Role, page.ChannelID, page.Depth, page.ChannelMessages)
		queries := []workload{page.query("offset"), page.query("keyset")}
		pair := make([]paginationRead, 2)
		for i, method := range []string{"offset", "keyset"} {
			pair[i] = paginationRead{readResult: readResult{Name: queries[i].Name, SamplesMS: make([]float64, 0, o.Trials)},
				Role: page.Role, Depth: page.Depth, Method: method, SQL: queries[i].SQL, Args: queries[i].Args}
		}
		// Interleave methods, alternating which runs first on each trial and round.
		for trial := -o.Warmup; trial < o.Trials; trial++ {
			for position := 0; position < 2; position++ {
				i := (position + trial + o.Warmup + round + pageIndex) % 2
				start := time.Now()
				ids, err := readIDs(ctx, conn, queries[i])
				elapsed := float64(time.Since(start).Nanoseconds()) / 1e6
				if err != nil {
					return nil, err
				}
				if !slices.Equal(ids, page.ExpectedIDs) {
					return nil, fmt.Errorf("%s: page results differ from reference", queries[i].Name)
				}
				if trial >= 0 {
					pair[i].SamplesMS = append(pair[i].SamplesMS, elapsed)
				}
			}
		}
		for i, query := range queries {
			pair[i].Stats = summarize(pair[i].SamplesMS)
			if err := conn.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query.SQL, query.Args...).Scan(&pair[i].Plan); err != nil {
				return nil, err
			}
		}
		results = append(results, pair...)
	}
	return results, nil
}

func runPagination(ctx context.Context, dsn string, sources []string, o options, output *json.Encoder) error {
	admin, err := connect(ctx, dsn, "postgres")
	if err != nil {
		return err
	}
	defer admin.Close(context.Background())
	if err := output.Encode(map[string]any{
		"type": "run", "format_version": 1, "experiment": "pagination", "options": o, "sources": sources,
		"started_at": time.Now().UTC(), "go_version": runtime.Version(), "client_cpus": runtime.NumCPU(),
		"goos": runtime.GOOS, "goarch": runtime.GOARCH,
		"query_mode":        "pgx.QueryExecModeExec (unnamed extended protocol, text results)",
		"latency_scope":     "one Go connection through fully consumed results; excludes HTTP, reference preparation and cursor lookup",
		"cache_conditions":  "repeated reads after preparation and per-pair warmup; OS cache not flushed; not cold-cache",
		"percentile_method": "nearest rank: sorted[ceil(p*n)-1]",
		"clone_strategy":    "FILE_COPY; fresh clone per dataset/round; only history index added; no writes",
		"order":             "channel/depth order reversed on alternate rounds; method order alternates every paired trial",
	}); err != nil {
		return err
	}
	cases := 0
	for di, source := range sources {
		conn, err := connect(ctx, dsn, source)
		if err != nil {
			return err
		}
		d, err := loadDataset(ctx, conn, source, o)
		conn.Close(context.Background())
		if err != nil {
			return err
		}
		if err := output.Encode(map[string]any{"type": "dataset", "dataset": d}); err != nil {
			return err
		}
		for round := 1; round <= o.Rounds; round++ {
			clone := fmt.Sprintf("messaging_page_%s_d%d_r%d", o.Run, di, round)
			log.Printf("%s: pagination round %d/%d", source, round, o.Rounds)
			if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{clone}.Sanitize()+
				" TEMPLATE "+pgx.Identifier{source}.Sanitize()+" STRATEGY FILE_COPY"); err != nil {
				return err // Never remove a pre-existing database.
			}
			conn, err := connect(ctx, dsn, clone)
			if err != nil {
				return fmt.Errorf("clone %s retained: %w", clone, err)
			}
			pages, reads, err := paginationCase(ctx, conn, d, o, round)
			conn.Close(context.Background())
			if err != nil {
				return fmt.Errorf("clone %s retained for inspection: %w", clone, err)
			}
			if _, err := admin.Exec(ctx, "DROP DATABASE "+pgx.Identifier{clone}.Sanitize()); err != nil {
				return err
			}
			if err := output.Encode(map[string]any{"type": "case", "dataset": source, "round": round,
				"removed_clone": clone, "index_ddl": configurations[2].DDL, "messages_before_after": d.Messages,
				"pages": pages, "reads": reads}); err != nil {
				return err
			}
			cases++
		}
	}
	return output.Encode(map[string]any{"type": "complete", "cases": cases, "finished_at": time.Now().UTC()})
}

func paginationCase(ctx context.Context, conn *pgx.Conn, d dataset, o options, round int) ([]paginationPage, []paginationRead, error) {
	if _, err := conn.Exec(ctx, configurations[2].DDL); err != nil {
		return nil, nil, err
	}
	var pages []paginationPage
	for _, w := range d.Reads {
		if len(w.Name) < 7 || w.Name[:7] != "recent_" {
			continue
		}
		w.Name = w.Name[7:]
		prepared, err := preparePages(ctx, conn, w, paginationDepths(w.ChannelMessages))
		if err != nil {
			return nil, nil, err
		}
		pages = append(pages, prepared...)
	}
	if round%2 == 0 {
		slices.Reverse(pages)
	}
	reads, err := measurePagination(ctx, conn, pages, o, round)
	if err != nil {
		return nil, nil, err
	}
	var count int64
	var indexes int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM messages`).Scan(&count); err != nil {
		return nil, nil, err
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema()`).Scan(&indexes); err != nil {
		return nil, nil, err
	}
	if count != d.Messages || indexes != 8 {
		return nil, nil, fmt.Errorf("pagination clone row count or index count changed")
	}
	return pages, reads, nil
}
