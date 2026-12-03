# Synthetic Datasets

The Go loader creates a **new** `messaging_bench_*` database for each dataset,
installs the existing SQL schema/functions, and streams messages through pgx COPY.
It never drops, truncates, or reuses an existing database. The demonstration
database `messaging` is not a valid target.

## Generate data

Run from the repository root. Docker Compose starts PostgreSQL if needed; no host
Go installation is required.

```sh
docker compose --profile data run --rm --build seed -database messaging_bench_100k -messages 100000 -seed 157
docker compose --profile data run --rm --build seed -database messaging_bench_1m -messages 1000000 -seed 157
```

Successful commands emit a JSON manifest on stdout; progress/errors go to stderr.
To preserve a new run without overwriting existing output:

```sh
mkdir -p experiments/local
(set -C; docker compose --profile data run --rm --build seed -database messaging_bench_100k_new -messages 100000 -seed 157 > experiments/local/100k-new.json)
```

The subshell's `set -C` refuses an existing output file. Existing database names
also fail; choose a new name rather than resetting data. If loading fails, the
database is retained for inspection. Normal pre-commit failures roll back the
load transaction, including its tables. A failure after commit may leave a valid
dataset without a completed manifest; inspect the error before taking action.

## Dataset model

| Property | Definition |
|---|---|
| Users / servers / channels | 1,000 / 10 / 100 |
| Memberships | 2,000; each user joins two neighboring servers |
| Owners | User IDs 1–10 own the corresponding server and are members |
| Channel placement | Round-robin across servers |
| Channel activity | Zipf distribution, exponent 1.2; lower channel IDs are busier in expectation |
| Authors | Uniformly chosen from the selected channel's server members |
| Message bodies | Exactly 128 ASCII bytes, including message and author IDs |
| Message timestamps | Start at November 1, 2026 UTC; each group of ten messages shares one second |
| Default random seed | 157, using a local seeded Go random source |

These are controlled synthetic choices, not measurements of real Discord traffic.
The larger dataset extends the same deterministic stream: its first 100,000
messages match the smaller dataset when the seed, generator, and Go toolchain
are the same. Parent data is identical at both scales. Timestamp ties exercise
the `(created_at, message_id)` ordering without randomizing physical load order.

Small parent tables are held in memory; messages are generated one row at a time,
so Go-side data buffering is bounded independently of the requested message count.
PostgreSQL still incurs transaction, WAL, and storage costs. The CLI permits
1–10,000,000 messages, but current experiment targets are 100,000 and 1,000,000.

## Validation and manifests

Schema creation, all COPY operations, identity-sequence repair, and validation
execute in one transaction. PostgreSQL enforces foreign keys during loading.
Before commit, the loader verifies all five table counts, every server's owner
membership, every message author's membership, body length, and the seven-index
baseline. Bulk loading bypasses the message function, so the membership validation
is essential. Sequence repair allows ordinary application inserts after COPY.

After commit, the loader runs ANALYZE on its five tables and records:

- Dataset parameters, row counts, and actual activity for every channel.
- A SHA-256 fingerprint of the generated messages and hashes of both SQL scripts.
- Go/PostgreSQL versions, selected database settings, and storage sizes in bytes.
- All seven index definitions and JSON EXPLAIN (ANALYZE, BUFFERS) plans for recent
  history in the busiest, median-ranked, and quietest channels (ties use channel ID).

The message fingerprint covers ID, channel, author, timestamp as Unix microseconds
(four little-endian 64-bit integers), then the 128 body bytes, in message-ID order.
It identifies generated logical message content; it is not a checksum of the
database files. Recorded times, storage, and execution-plan measurements may vary
between runs even when the logical data is identical.

Plans are captured after loading, validation, and statistics collection have
accessed the data. They are **initial diagnostic evidence**, not cold-cache tests
or repeated performance results. Indexing comparisons, latency distributions,
throughput measurements, and graphs require separate controlled experiments.
The completed [indexing study](indexing/README.md) provides those measurements for
the three index configurations; it does not replace these original seed manifests.
The [pagination study](pagination/README.md) compares equivalent OFFSET/keyset
pages with the history index held fixed, using the same reference datasets.

Reference manifests for this milestone are stored in `experiments/datasets/`.
The message rows remain in the local PostgreSQL volume and are reproduced from
the generator, rather than committing large dumps. Store new local run output in
`experiments/local/`.

Both reference datasets have been generated and validated with seed 157:

| Database | Messages | Busiest channel | Quietest channel | Manifest |
|---|---|---|---|---|
| `messaging_bench_100k` | 100,000 | Channel 1: 27,826 | Channel 95: 100 | [100k.json](datasets/100k.json) |
| `messaging_bench_1m` | 1,000,000 | Channel 1: 277,877 | Channel 99: 1,045 | [1m.json](datasets/1m.json) |

An independent checksum of the first 100,000 stored message rows matches across
both databases; the query and checksum are saved in
[verification.json](datasets/verification.json). This verifies the stored-data
prefix, separately from the generator's binary-format fingerprint.

## Tests and inspection

```sh
docker compose --profile test run --rm --build test
docker compose exec db psql -X -U messaging -d messaging_bench_100k
```

Loader integration tests use disposable schemas. They check actual stored rows
against the deterministic source, verify that normal user/server/channel/message
inserts receive fresh IDs, and inject a mid-COPY failure to verify rollback. They
do not load into or clear the application tables.

References: [pgx COPY](https://pkg.go.dev/github.com/jackc/pgx/v5#CopyFromFunc),
[PostgreSQL COPY](https://www.postgresql.org/docs/15/sql-copy.html),
[sequence functions](https://www.postgresql.org/docs/15/functions-sequence.html).
