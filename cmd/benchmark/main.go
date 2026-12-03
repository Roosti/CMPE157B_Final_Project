package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
)

type options struct {
	Experiment  string `json:"experiment,omitempty"`
	Run         string `json:"run"`
	Rounds      int    `json:"rounds"`
	Trials      int    `json:"read_trials"`
	Warmup      int    `json:"read_warmup_per_workload"`
	Writes      int    `json:"write_trials"`
	WriteWarmup int    `json:"write_warmup"`
}

func (o options) validate() error {
	if o.Experiment != "" && o.Experiment != "indexing" && o.Experiment != "pagination" {
		return errors.New("experiment must be indexing or pagination")
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9_]{0,19}$`).MatchString(o.Run) {
		return errors.New("run must be 1-20 lowercase letters/digits/underscores, starting with a letter")
	}
	if o.Rounds < 1 || o.Rounds > 9 || o.Trials < 1 || o.Trials > 100_000 || o.Writes < 1 || o.Writes > 100_000 ||
		o.Warmup < 0 || o.Warmup > 100_000 || o.WriteWarmup < 0 || o.WriteWarmup > 100_000 {
		return errors.New("rounds must be 1-9, trials/writes 1-100000, and warmups 0-100000")
	}
	return nil
}

func main() {
	log.SetFlags(0)
	o := options{}
	flag.StringVar(&o.Experiment, "experiment", "indexing", "indexing or pagination")
	flag.StringVar(&o.Run, "run", "", "required run label")
	flag.IntVar(&o.Rounds, "rounds", 3, "rounds; three rotates each configuration through every position")
	flag.IntVar(&o.Trials, "trials", 100, "measured reads per workload per round")
	flag.IntVar(&o.Warmup, "warmup", 10, "unmeasured reads per workload")
	flag.IntVar(&o.Writes, "writes", 1000, "measured committed inserts per round")
	flag.IntVar(&o.WriteWarmup, "write-warmup", 100, "unmeasured committed inserts")
	sources := flag.String("databases", "messaging_bench_100k,messaging_bench_1m", "comma-separated reference databases")
	flag.Parse()
	if flag.NArg() != 0 {
		log.Fatal("unexpected positional arguments")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if err := run(ctx, os.Getenv("DATABASE_URL"), strings.Split(*sources, ","), o, json.NewEncoder(os.Stdout)); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func connect(ctx context.Context, dsn, database string) (*pgx.Conn, error) {
	c, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	c.Database = database
	c.ConnectTimeout = 5 * time.Second
	// Use unnamed extended-protocol statements, avoiding automatic generic-plan
	// selection after repeated executions of a cached prepared statement.
	c.DefaultQueryExecMode = pgx.QueryExecModeExec
	c.RuntimeParams["search_path"] = "public"
	c.RuntimeParams["timezone"] = "UTC"
	c.RuntimeParams["application_name"] = "messaging_index_benchmark"
	c.RuntimeParams["statement_timeout"] = "30000"
	c.RuntimeParams["lock_timeout"] = "5000"
	return pgx.ConnectConfig(ctx, c)
}

func run(ctx context.Context, dsn string, sources []string, o options, output *json.Encoder) error {
	if err := o.validate(); err != nil {
		return err
	}
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}
	seen := make(map[string]bool)
	for _, source := range sources {
		if !regexp.MustCompile(`^messaging_bench_[a-z0-9_]+$`).MatchString(source) || len(source) > 63 || seen[source] {
			return errors.New("sources must be distinct messaging_bench_* database names")
		}
		seen[source] = true
	}
	if o.Experiment == "pagination" {
		return runPagination(ctx, dsn, sources, o, output)
	}
	admin, err := connect(ctx, dsn, "postgres")
	if err != nil {
		return err
	}
	defer admin.Close(context.Background())
	if err := output.Encode(map[string]any{
		"type": "run", "format_version": 1, "options": o, "sources": sources,
		"started_at": time.Now().UTC(), "go_version": runtime.Version(),
		"client_cpus": runtime.NumCPU(), "goos": runtime.GOOS, "goarch": runtime.GOARCH,
		"query_mode":        "pgx.QueryExecModeExec (unnamed extended protocol, text results)",
		"latency_scope":     "one Go client connection through fully consumed PostgreSQL results; not HTTP latency",
		"cache_conditions":  "repeated reads after per-workload warmup; OS cache not flushed; not cold-cache",
		"percentile_method": "nearest rank: sorted[ceil(p*n)-1]",
		"clone_strategy":    "FILE_COPY; cloning/checkpoints/index construction outside timed workloads",
	}); err != nil {
		return err
	}
	cases := 0
	for datasetIndex, source := range sources {
		conn, err := connect(ctx, dsn, source)
		if err != nil {
			return err
		}
		d, err := loadDataset(ctx, conn, source, o)
		conn.Close(context.Background()) // A template must have no active connections.
		if err != nil {
			return err
		}
		if err := output.Encode(map[string]any{"type": "dataset", "dataset": d}); err != nil {
			return err
		}
		for round := 0; round < o.Rounds; round++ {
			for position := range configurations {
				c := configurations[(position+round)%len(configurations)]
				clone := fmt.Sprintf("messaging_index_%s_d%d_r%d_%s", o.Run, datasetIndex, round+1, c.Name)
				log.Printf("%s: round %d/%d, %s", source, round+1, o.Rounds, c.Name)
				if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{clone}.Sanitize()+
					" TEMPLATE "+pgx.Identifier{source}.Sanitize()+" STRATEGY FILE_COPY"); err != nil {
					return err // Never remove a pre-existing database with this name.
				}
				conn, err := connect(ctx, dsn, clone)
				if err != nil {
					return fmt.Errorf("clone %s retained: %w", clone, err)
				}
				result, err := measureCase(ctx, conn, d, c, o, round+1)
				conn.Close(context.Background())
				if err != nil {
					return fmt.Errorf("clone %s retained for inspection: %w", clone, err)
				}
				// Only a clone successfully created by THIS invocation is removed.
				if _, err := admin.Exec(ctx, "DROP DATABASE "+pgx.Identifier{clone}.Sanitize()); err != nil {
					return fmt.Errorf("cleanup clone %s: %w", clone, err)
				}
				result.Clone = clone
				if err := output.Encode(map[string]any{"type": "case", "result": result}); err != nil {
					return err
				}
				cases++
			}
		}
	}
	return output.Encode(map[string]any{"type": "complete", "cases": cases, "finished_at": time.Now().UTC()})
}
