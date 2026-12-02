package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestSummarize(t *testing.T) {
	samples := make([]float64, 100)
	for i := range samples {
		samples[i] = float64(100 - i)
	}
	before := append([]float64{}, samples...)
	got := summarize(samples)
	if got.Count != 100 || got.Mean != 50.5 || got.P50 != 50 || got.P95 != 95 || !reflect.DeepEqual(samples, before) {
		t.Fatalf("incorrect nearest-rank statistics or modified raw data: %+v", got)
	}
	if got := summarize([]float64{7}); got.Mean != 7 || got.P50 != 7 || got.P95 != 7 {
		t.Fatalf("single observation: %+v", got)
	}
}

func TestOptions(t *testing.T) {
	valid := options{Run: "unit_test", Rounds: 3, Trials: 100, Warmup: 10, Writes: 1000, WriteWarmup: 100}
	if err := valid.validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*options){
		func(o *options) { o.Run = "" }, func(o *options) { o.Run = "../unsafe" },
		func(o *options) { o.Rounds = 0 }, func(o *options) { o.Trials = 0 },
		func(o *options) { o.Warmup = -1 }, func(o *options) { o.Writes = 0 },
		func(o *options) { o.WriteWarmup = -1 },
	} {
		invalid := valid
		change(&invalid)
		if invalid.validate() == nil {
			t.Fatalf("invalid options accepted: %+v", invalid)
		}
	}
}

func fixture(t *testing.T) *pgx.Conn {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL to run PostgreSQL integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	schema := pgx.Identifier{fmt.Sprintf("index_test_%d", time.Now().UnixNano())}.Sanitize()
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	if _, err := conn.Exec(ctx, "SET search_path TO "+schema); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"schema.sql", "operations.sql"} {
		sql, err := os.ReadFile("../../sql/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, string(sql)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.Exec(ctx, `
		INSERT INTO users(username,display_name) VALUES ('fixture','Fixture');
		SELECT * FROM create_server('Fixture',1);
		INSERT INTO channels(server_id,channel_name) VALUES (1,'a'),(1,'b'),(1,'c');
		INSERT INTO messages(channel_id,author_user_id,message_body,created_at)
		SELECT i%3+1,1,repeat('x',128),'2026-11-01'::timestamptz + (i/10)*interval '1 second'
		FROM generate_series(1,120) AS g(i);
		ANALYZE messages;
	`); err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestIndexingIntegration(t *testing.T) {
	for _, configuration := range configurations {
		t.Run(configuration.Name, func(t *testing.T) {
			conn := fixture(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			o := options{Run: "test", Rounds: 1, Trials: 3, Warmup: 1, Writes: 5, WriteWarmup: 2}
			d, err := loadDataset(ctx, conn, "messaging_bench_fixture", o)
			if err != nil {
				t.Fatal(err)
			}
			result, err := measureCase(ctx, conn, d, configuration, o, 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Reads) != 6 || len(result.Writes.SamplesMS) != 5 ||
				result.Writes.RowsBefore != 120 || result.Writes.RowsAfter != 127 || result.Writes.CommittedTPS <= 0 {
				t.Fatalf("invalid workload measurements: %+v", result)
			}
			for _, read := range result.Reads {
				if len(read.SamplesMS) != 3 || read.Stats.Count != 3 || !json.Valid(read.Plan) {
					t.Fatalf("incomplete raw reads or EXPLAIN plan: %+v", read)
				}
			}
			if (configuration.Name == "baseline" && result.IndexBytes != 0) ||
				(configuration.Name != "baseline" && result.IndexBytes <= 0) {
				t.Fatal("incorrect index storage measurement")
			}
		})
	}
	t.Run("reject changed results before writes", func(t *testing.T) {
		conn := fixture(t)
		ctx := context.Background()
		o := options{Trials: 1, Writes: 1}
		d, err := loadDataset(ctx, conn, "fixture", o)
		if err != nil {
			t.Fatal(err)
		}
		d.Reads[0].ExpectedIDs[0] = -1
		if _, err := measureCase(ctx, conn, d, configurations[0], o, 1); err == nil {
			t.Fatal("benchmark accepted incorrect query results")
		}
		var count int
		if err := conn.QueryRow(ctx, "SELECT count(*) FROM messages").Scan(&count); err != nil || count != 120 {
			t.Fatalf("writes occurred after failed read validation: %d %v", count, err)
		}
	})
}
