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
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
)

type config struct {
	Database string `json:"database"`
	Messages int    `json:"messages"`
	Seed     int64  `json:"seed"`
}

func (c config) validate() error {
	if len(c.Database) > 63 || !regexp.MustCompile(`^messaging_bench_[a-z0-9_]+$`).MatchString(c.Database) {
		return errors.New("database must start with messaging_bench_ and contain only lowercase letters, digits, and underscores (max 63 characters)")
	}
	if c.Messages < 1 || c.Messages > 10_000_000 {
		return errors.New("messages must be between 1 and 10000000")
	}
	return nil
}

func main() {
	log.SetFlags(0)
	c := config{}
	flag.StringVar(&c.Database, "database", "", "new messaging_bench_* database; existing names are refused")
	flag.IntVar(&c.Messages, "messages", 100_000, "number of messages")
	flag.Int64Var(&c.Seed, "seed", 157, "deterministic random seed")
	sqlDir := flag.String("sql-dir", "sql", "directory containing schema.sql and operations.sql")
	flag.Parse()
	if flag.NArg() != 0 {
		log.Fatal("unexpected positional arguments")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	manifest, err := run(ctx, os.Getenv("DATABASE_URL"), c, *sqlDir)
	if err != nil {
		log.Print(err)
		os.Exit(1)
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(manifest); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run(ctx context.Context, dsn string, c config, sqlDir string) (map[string]any, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	if dsn == "" {
		return nil, errors.New("DATABASE_URL is required")
	}
	scripts := make([][]byte, 0, 2)
	for _, name := range []string{"schema.sql", "operations.sql"} {
		contents, err := os.ReadFile(filepath.Join(sqlDir, name))
		if err != nil {
			return nil, err
		}
		scripts = append(scripts, contents)
	}
	connectionConfig, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	connectionConfig.ConnectTimeout = 5 * time.Second
	admin, err := pgx.ConnectConfig(ctx, connectionConfig)
	if err != nil {
		return nil, err
	}
	defer admin.Close(context.Background())
	// CREATE DATABASE cannot run inside a transaction. Never drop or reuse a name.
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{c.Database}.Sanitize()+" TEMPLATE template0"); err != nil {
		return nil, fmt.Errorf("create fresh benchmark database %q (existing databases are never reused): %w", c.Database, err)
	}
	targetConfig := connectionConfig.Copy()
	targetConfig.Database = c.Database
	targetConfig.RuntimeParams["search_path"] = "public"
	targetConfig.RuntimeParams["timezone"] = "UTC"
	conn, err := pgx.ConnectConfig(ctx, targetConfig)
	if err != nil {
		return nil, fmt.Errorf("database %q was created but connection failed: %w", c.Database, err)
	}
	defer conn.Close(context.Background())
	log.Printf("Loading %d messages into new database %s (seed %d)", c.Messages, c.Database, c.Seed)
	digest, err := load(ctx, conn, c, scripts)
	if err != nil {
		return nil, fmt.Errorf("load failed; benchmark database %q retained for inspection: %w", c.Database, err)
	}
	// Do not classify these initial plans as cold-cache measurements: loading,
	// validation, and ANALYZE have already accessed the data.
	if _, err := conn.Exec(ctx, analyzeSQL); err != nil {
		return nil, fmt.Errorf("dataset committed, ANALYZE failed: %w", err)
	}
	manifest, err := describe(ctx, conn, c, scripts, digest)
	if err != nil {
		return nil, fmt.Errorf("dataset committed, metadata collection failed: %w", err)
	}
	return manifest, nil
}
