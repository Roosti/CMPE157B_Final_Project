package main

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

func TestPaginationDepths(t *testing.T) {
	if got := paginationDepths(100); !reflect.DeepEqual(got, []int64{0, 50}) {
		t.Fatalf("100-row channel depths: %v", got)
	}
	for _, count := range []int64{1, 40, 51, 1045, 27826, 277877} {
		depths := paginationDepths(count)
		if len(depths) == 0 || depths[0] != 0 || !slices.IsSorted(depths) {
			t.Fatalf("missing first page or unordered depths: %v", depths)
		}
		for i, depth := range depths {
			if depth%50 != 0 || (depth > 0 && depth+50 > count) || (i > 0 && depth == depths[i-1]) {
				t.Fatalf("invalid/duplicate depth %d for %d rows: %v", depth, count, depths)
			}
		}
	}
}

func TestPaginationIntegration(t *testing.T) {
	conn := fixture(t)
	ctx := context.Background()
	// More than four complete pages have exactly the same timestamp. Omitting
	// message_id from the cursor comparison must fail the equivalence checks.
	if _, err := conn.Exec(ctx, `INSERT INTO messages(channel_id,author_user_id,message_body,created_at)
		SELECT 1,1,'tie','2026-12-01'::timestamptz FROM generate_series(1,213)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, configurations[2].DDL); err != nil {
		t.Fatal(err)
	}
	w := workload{Name: "hot", ChannelID: 1, ChannelMessages: 253}
	pages, err := preparePages(ctx, conn, w, []int64{0, 1, 49, 50, 100, 250, 253})
	if err != nil {
		t.Fatal(err)
	}
	for _, page := range pages {
		for _, method := range []string{"offset", "keyset"} {
			query := page.query(method)
			ids, err := readIDs(ctx, conn, query)
			if err != nil || !slices.Equal(ids, page.ExpectedIDs) {
				t.Fatalf("%s depth %d: got %v, want %v; %v", method, page.Depth, ids, page.ExpectedIDs, err)
			}
		}
	}
	if pages[1].ExpectedIDs[0] != 332 || len(pages[5].ExpectedIDs) != 3 || len(pages[6].ExpectedIDs) != 0 {
		t.Fatal("tie ordering, partial last page, or exhausted page is incorrect")
	}
	result, err := measurePagination(ctx, conn, pages[:4], options{Trials: 3, Warmup: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(result) != 8 {
		t.Fatalf("expected both methods for every page, got %d", len(result))
	}
	for _, r := range result {
		if len(r.SamplesMS) != 3 || r.Stats.Count != 3 || !json.Valid(r.Plan) {
			t.Fatal("incomplete raw samples or EXPLAIN plan")
		}
	}
	pages[0].ExpectedIDs[0] = -1
	if _, err := measurePagination(ctx, conn, pages[:1], options{Trials: 1}, 1); err == nil {
		t.Fatal("accepted incorrect results")
	}
	if _, err := preparePages(ctx, conn, workload{Name: "empty", ChannelID: 999}, []int64{0}); err != nil {
		t.Fatalf("empty channel: %v", err)
	}
}
