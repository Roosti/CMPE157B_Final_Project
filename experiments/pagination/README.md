# Pagination Experiment

Compare OFFSET with keyset pagination at equivalent positions in message history.
Both methods use the same `(channel_id, created_at DESC, message_id DESC)` B-tree
index and return up to 50 full message rows in deterministic descending order.
The reference datasets remain unchanged. No HTTP API changes are required.

## Measured results

The completed `pagination_v1` run used PostgreSQL 15.19 on the same local AMD
Ryzen 5 PRO 4650U host as Experiment 1, with 128 MB shared_buffers and durability
enabled. [environment.json](environment.json) records current hardware/container
details, source hashes, and before/after checks. Each cell below pools 300 warmed
client-query observations across three rounds; HTTP and cursor setup are excluded.

| Total messages | Channel | Rows skipped | OFFSET mean ms | Keyset mean ms | OFFSET/keyset |
|---:|---|---:|---:|---:|---:|
| 100,000 | Hot (27,826 messages) | 0 | 0.247 | 0.243 | 1.0× |
| 100,000 | Hot | 27,750 | 21.444 | 0.499 | 43.0× |
| 1,000,000 | Hot (277,877 messages) | 0 | 0.211 | 0.211 | 1.0× |
| 1,000,000 | Hot | 5,000 | 1.114 | 0.291 | 3.8× |
| 1,000,000 | Hot | 100,000 | 19.933 | 0.351 | 56.9× |
| 1,000,000 | Hot | 250,000 | 159.383 | 0.486 | 328.1× |
| 1,000,000 | Hot | 277,800 | 158.649 | 0.463 | 342.8× |
| 1,000,000 | Middle-ranked (2,509 messages) | 2,450 | 2.982 | 0.406 | 7.3× |
| 1,000,000 | Quiet (1,045 messages) | 950 | 0.624 | 0.250 | 2.5× |

![Mean client latency versus pagination depth, with observed round ranges.](pagination-mean.png)

At depth 100,000 in the million-row hot channel, both methods used an Index Scan,
but round one's OFFSET scan produced **100,050 rows** for the Limit node to skip
100,000 and return 50. Keyset's scan produced **50 rows**. That plan execution
reported 9,285 shared-buffer hits for OFFSET versus 8 for keyset. These are
representative instrumented executions, not pooled buffer statistics or counts
of physical disk reads.

The available index did not force PostgreSQL to use an ordered scan. At depths
250,000 and 277,800, hot-channel OFFSET used parallel sequential scanning, sorting,
and Gather Merge; keyset retained its ordered Index Scan. The 100,000-message hot
channel also switched at deep offsets. The million-row middle-ranked channel's
oldest tested OFFSET page used a bitmap scan and sort. The raw plans show these
changes rather than assuming latency grows smoothly with offset.

For the million-row hot channel at depth 277,800 (page 5,557), p95 was **187.605 ms
for OFFSET versus 0.678 ms for keyset**. OFFSET round means were 156.153, 160.486,
and 159.308 ms; keyset means were 0.458, 0.468, and 0.462 ms. First-page means were
essentially equal, and the smaller channels show much smaller absolute savings.
The roughly 343× deep-page ratio applies to this particular warmed query, not
the whole backend or every page.

![p95 client latency versus pagination depth.](pagination-p95.png)

Keyset's initial cursor is not free: at depth 277,800, the artificial cursor lookup
took 23.865, 24.569, and 26.206 ms across rounds, outside the timed page queries.
It selected only timestamp/ID columns and could use an Index Only Scan; this is
different work from fetching full message rows. Its three timings are setup
diagnostics, not a comparable 300-query benchmark. In sequential scrolling, the
preceding page already supplies the cursor. Arbitrary page-number jumps need
another way to obtain that boundary, or must pay preparation cost.

All six cases passed: 13 page positions at 100,000 rows and 21 at 1,000,000 rows,
both methods, three rounds, for **20,400 measured queries** plus 2,040 warm-ups.
All original table counts and seven-index baselines were unchanged; stored
100,000-row prefix checksums still matched the seed verification. All six clones
were removed. Full p50/p95, individual observations, query arguments, and plans
are preserved in [raw-v1.jsonl](raw-v1.jsonl), [summary.csv](summary.csv), and
[summary.json](summary.json).

## Method

- The existing 100,000- and 1,000,000-message reference databases supply the hot,
  middle-ranked, and quiet channels, using the same selection as Experiment 1.
- Each dataset gets three rounds, each on a fresh database clone with only the
  history index added to the seven constraint indexes. There are no writes.
  Cloning, checkpointing, index construction, and reference preparation are untimed.
- Depth means **rows skipped**, not page number. With 50 rows per page, depth 50
  is page 2 and depth 100,000 is page 2,001. We test depths 0, 50, 500, 5,000,
  50,000, 100,000, and 250,000 wherever a full page remains, plus page-aligned
  halfway, 90%, and oldest complete-page positions. Duplicate positions are removed.
- A complete ordered ID list supplies an independent reference for each channel.
  Every warm-up and measured query must return exactly the expected IDs in order.
  Separate integration tests cover tied timestamps across page boundaries, partial
  final pages, an empty channel, and exhausted history.
- OFFSET uses `LIMIT 50 OFFSET depth`. Keyset uses the timestamp/ID pair at
  `depth - 1` with `(created_at, message_id) < (cursor_time, cursor_id)` and
  `LIMIT 50`. At depth zero, keyset uses the ordinary initial-page query.
- To establish equivalent test positions, a separate `OFFSET depth-1 LIMIT 1`
  cursor lookup runs before timing. Its client time is saved for each page/round
  as `cursor_lookup_ms_excluded`. This is setup after reference scanning, not a
  cold-cache measurement or a way to make arbitrary page-number jumps free.
  A sequential application already receives that cursor from its preceding page.
- Each page/method has ten warm-ups and 100 measured queries per round. Requests
  alternate methods, changing which goes first each trial. Page/channel order is
  reversed in round two. Methods therefore share the same clone and cache state,
  though background work and the machine environment can still affect results.
- Separate `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON)` executions follow each pair.
  Plans are evidence of planner choices; no scan strategy is forced.
- Query timing includes Go/pgx, protocol, planning, execution, transfer, and decoding
  through consumed results. It excludes validation, HTTP, cursor preparation, and
  EXPLAIN instrumentation. The pgx query mode matches Experiment 1.
- This is a repeated warmed workload, not a cold-cache test. OS cache is not
  flushed. PostgreSQL shared-buffer reads do not necessarily mean physical disk I/O.
- Summaries pool 300 observations per method/page. p50/p95 use nearest rank;
  figure bands show observed round ranges, not confidence intervals. No outliers
  are removed. Cursor setup has only three observations and is reported separately.
- A clone must retain its original message count and eight indexes before cleanup.
  Only a successfully created/completed clone from this invocation is removed;
  failed clones are retained for inspection, and existing names are refused.

## Reproduce

Generate the reference datasets using [the dataset guide](../README.md) first.
Keep source databases idle while PostgreSQL clones them.

```sh
docker compose --profile experiments build benchmark
mkdir -p experiments/local
(set -C; docker compose --profile experiments run --rm -T benchmark -experiment pagination -run pagination_new > experiments/local/pagination-new.jsonl)
```

Raw JSONL contains metadata, settings, queries/arguments, expected IDs/cursors,
all samples, plans, count checks, and a completion marker. Analysis rejects a
partial run, missing/duplicate cases, mismatched page references, or inconsistent
Go/Python statistics. The indexing runner remains available with its original
command (or explicit `-experiment indexing`). Write flags do not create a write
workload in pagination mode.

With the optional plotting environment from Experiment 1:

```sh
/tmp/messaging-plot-env/bin/python experiments/plot_pagination.py experiments/pagination/raw-v1.jsonl
```

For a new run, supply its JSONL path and `--out experiments/local/new-figures`.
The script regenerates summary tables and PNG/SVG figures, leaving raw data intact.

## Interpretation

The working hypothesis is that OFFSET must process skipped rows, whereas an
indexed keyset condition can seek to the supplied boundary. The measurements and
plans must establish the actual effect; the planner may change strategies at
large offsets. Approximate work is O(depth + page size) for an ordered OFFSET
scan versus O(log N + page size) for an indexed keyset seek, subject to heap
access, visibility checks, caching, and planner choices.

This measures the cost of retrieving one page **given its position/cursor**. It
does not measure navigating every preceding page. OFFSET supports direct page
numbers; keyset naturally supports next/previous-page navigation with known
boundaries. Both methods are logically correct on this fixed dataset. Across
separate HTTP requests, concurrent inserts/deletes may shift OFFSET positions;
keyset avoids that positional shift but does not provide a shared MVCC snapshot
or guarantee visibility of messages committed later with older timestamps.

References: [PostgreSQL LIMIT/OFFSET](https://www.postgresql.org/docs/15/queries-limit.html),
[row comparisons](https://www.postgresql.org/docs/15/functions-comparisons.html),
[B-tree ordering](https://www.postgresql.org/docs/15/indexes-ordering.html).
