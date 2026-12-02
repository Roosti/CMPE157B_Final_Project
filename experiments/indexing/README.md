# Indexing Experiment

This study compares channel-history retrieval and insert cost under three index
configurations. Reference data and its distribution are documented in
[the dataset guide](../README.md).

| Configuration | Added index | Total indexes |
|---|---|---|
| Baseline | None | 7 |
| Channel | `messages(channel_id)` | 8 |
| History | `messages(channel_id, created_at DESC, message_id DESC)` | 8 |

## Measured results

The completed `indexing_v1` run used PostgreSQL 15.19 on an AMD Ryzen 5 PRO 4650U
(6 cores / 12 logical CPUs). Docker reported 16,087,453,696 bytes of memory, with
no explicit database container CPU/memory caps. PostgreSQL used 128 MB
shared_buffers, 4 MB work_mem, and up to two parallel query workers. fsync,
synchronous_commit, and full_page_writes remained enabled. Full details are in
[environment.txt](environment.txt) and [raw-v1.jsonl](raw-v1.jsonl).

Mean client latency for recent history, in milliseconds; 300 observations per cell:

| Messages | Channel | Baseline | Channel index | History index |
|---|---|---:|---:|---:|
| 100,000 | Hot | 13.685 | 11.335 | 0.210 |
| 100,000 | Median | 6.804 | 0.394 | 0.194 |
| 100,000 | Quiet | 6.746 | 0.244 | 0.207 |
| 1,000,000 | Hot | 72.389 | 122.288 | 0.249 |
| 1,000,000 | Median | 44.861 | 3.131 | 0.229 |
| 1,000,000 | Quiet | 45.177 | 1.347 | 0.203 |

For the million-message hot channel, the history index reduced mean client latency
from 72.389 to 0.249 ms (about 291 times faster for this workload). Its p95 was
0.510 ms versus 81.331 ms at baseline. The channel-only index instead regressed
mean latency by about 69%, despite helping median and quiet channels.

![Mean read latency for recent and time-range history.](read-mean.png)

The plans explain the difference. At one million messages, baseline hot retrieval
used a parallel sequential scan, top-N sorting, and Gather Merge. The channel-only
plan used a bitmap index/heap scan but still required sorting. The channel contains
277,877 messages distributed through the heap, so locating its IDs does not make
the remaining heap work and ordering cheap. The history index used an ordered
Index Scan with no sort, stopping after 50 matching rows.

As representative evidence, round one's hot-query plan reported 10,660 shared
hits and 13,819 shared reads at baseline, versus 9 hits and 0 reads for the history
index. The channel-only plan reported 25 hits and 24,632 reads. These are
PostgreSQL buffer counters from separate instrumented executions, not physical
disk-I/O counts or pooled statistics. Do not add counters from parent and child
nodes, which would double-count cumulative work.

Committed insert measurements, pooled across 3,000 observations per row:

| Messages | Configuration | Mean ms | p95 ms | Commits/second |
|---|---|---:|---:|---:|
| 100,000 | Baseline | 0.561 | 0.924 | 1,782 |
| 100,000 | Channel | 0.630 | 1.023 | 1,586 |
| 100,000 | History | 0.544 | 0.930 | 1,838 |
| 1,000,000 | Baseline | 0.528 | 0.885 | 1,892 |
| 1,000,000 | Channel | 0.540 | 0.917 | 1,849 |
| 1,000,000 | History | 0.551 | 0.899 | 1,813 |

The million-row history case's pooled mean insert latency was 4.3% higher than
baseline, but round ranges overlap: baseline means were 0.546, 0.515, and 0.523 ms;
history means were 0.522, 0.607, and 0.524 ms. At 100,000 rows, history inserts were
slightly faster in the pooled observations. These short sequential trials do not
establish a stable, universal write penalty. The graph exposes round variation;
no outliers were removed.

![Committed insert latency and throughput, with observed round ranges.](write-costs.png)

The storage cost is clear:

| Messages | Added channel index MiB | Added history index MiB |
|---|---:|---:|
| 100,000 | 0.688 | 3.891 |
| 1,000,000 | 6.680 | 38.719 |

At one million rows, average construction times were 591 ms for the channel index
and 1,023 ms for history; history builds ranged from 721 to 1,340 ms. These setup
times were excluded from query and write samples. Storage is measured before
inserts and excludes the seven retained baseline indexes.

All 18 cases passed result-order and committed-row checks. Temporary clones were
removed afterward; reference counts remained 100,000/1,000,000 with seven indexes,
and the demo database remained unchanged. The full timestamp-range results, p50,
p95, round variation, and plans are available in the summaries and raw file.

## Method

- Two reference databases: 100,000 and 1,000,000 messages, seed 157. Their data,
  existing constraints, indexes, and statistics are preserved.
- Three rounds per dataset, rotating configuration order: baseline/channel/history,
  channel/history/baseline, then history/baseline/channel. This balances position;
  it does not eliminate all machine-level variation.
- Each case starts from a fresh PostgreSQL database clone containing identical
  rows and copied statistics. Only the chosen extra index is created. The runner
  removes only its own successfully completed clones; failures retain a clone for
  inspection. Source and demo databases are never cleared or indexed by the runner.
- `CREATE DATABASE ... TEMPLATE ... STRATEGY FILE_COPY` performs cloning outside
  measured workloads. PostgreSQL checkpoints before and after this copy strategy.
  Index construction is also outside query/insert timings and is recorded separately.
- Six read workloads: recent history and a timestamp range covering the last
  quarter of the dataset's time span, each in hot, median-ranked, and quiet channels.
  Queries request up to 50 full message rows, ordered by timestamp and message ID.
  Exact channel IDs, populations, range bounds, and expected IDs are in the raw file.
- Ten warm-up executions precede 100 measured executions per read workload and
  round. Every returned ID list must match the reference, including its ordering.
  EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) is collected afterward, outside latency samples.
- Writes occur after reads on that case's clone: 100 warm-up commits, then 1,000
  individually committed inserts. Inputs reuse the first 1,100 reference messages'
  channel/author/body values with deterministic new timestamps. All configurations
  therefore insert the same values into the same initial data. Row-count growth
  must equal all 1,100 successful inserts.
- Writes use direct parameterized INSERT, with the existing foreign keys and
  uniqueness constraints enabled. They isolate table/index maintenance and commit
  cost; they do not include the HTTP layer or the `send_message` membership function.

Across three rounds, each read/configuration/size has 300 measured observations;
each write/configuration/size has 3,000. The complete run contains 18 cases,
10,800 measured reads, and 18,000 measured committed inserts, plus warm-ups.

## Timing and interpretation

Latencies measure one Go client's request through fully consumed PostgreSQL
results. They include driver/protocol, planning, execution, result transfer, and
decoding; inserts also include commit acknowledgment. They are not HTTP latency
and must not be confused with PostgreSQL's instrumented EXPLAIN execution time.
EXPLAIN timings are separate executions; subtracting them from independent client
samples would not give an exact network-overhead estimate.

The runner uses `pgx.QueryExecModeExec` with unnamed extended-protocol statements
and text results. This avoids switching to generic cached prepared plans after
repetition. The HTTP backend's default cached-statement behavior is different, so
absolute application timings cannot be inferred directly from these results.

This is a repeated, warmed workload. Loading, cloning, index building, and query
warm-up have accessed data; the OS page cache is not flushed. The million-row heap
can exceed PostgreSQL shared_buffers, so shared buffer reads do not by themselves
prove physical disk reads. Durability and planner switches are not weakened or
forced. The database's settings and client details are saved with the run.

Mean, p50, and p95 are calculated from pooled raw observations. Percentiles use
nearest rank: `sorted[ceil(p*n)-1]`. Throughput is all measured committed inserts
divided by the sum of measured write-loop durations. Graph whiskers show observed
per-round ranges, not confidence intervals. Writes follow different-duration read
phases; warm-up and rotated order reduce, but do not remove, cache/background-I/O
effects. Three rounds on one machine do not establish universal performance.

Added index sizes are measured before writes using `pg_relation_size`; the
baseline adds zero bytes. Build times and sizes are stored for every round.

## Reproduce

Generate the two reference datasets first if they do not already exist. Leave
them idle while cloning; PostgreSQL does not permit other source connections
during template copying.

```sh
docker compose --profile experiments build benchmark
mkdir -p experiments/local
(set -C; docker compose --profile experiments run --rm -T benchmark -run indexing_new > experiments/local/indexing-new.jsonl)
```

The run label must start with a lowercase letter, use only lowercase letters,
digits/underscores, and contain at most 20 characters. Existing clone names are
refused. Each completed case is written immediately as a JSONL record; the final
`complete` record is required before analysis. `set -C` protects existing raw output.

To regenerate summary tables and figures, use a plotting environment separate from
the backend:

```sh
python3 -m venv /tmp/messaging-plot-env
/tmp/messaging-plot-env/bin/pip install -r experiments/requirements.txt
/tmp/messaging-plot-env/bin/python experiments/plot_indexing.py experiments/indexing/raw-v1.jsonl
```

The script rejects incomplete runs and verifies sample counts, Go/Python
statistics, and committed row growth before plotting. It regenerates derived
summary/figure files, leaving the raw input unchanged. For another run, pass its
JSONL path and `--out experiments/local/new-figures`.

## Evidence files

- `raw-v1.jsonl`: run/dataset metadata, all individual timings, plans, sizes, row
  checks, and the final completion marker.
- `environment.txt`: CPU/OS, Docker version/resource limits, and benchmark source hashes.
- `summary.json` and `summary.csv`: pooled statistics and round-level variation.
- `read-mean`, `read-p95`, `write-costs`, `index-storage`: PNG and SVG figures.

References: [PostgreSQL database copying](https://www.postgresql.org/docs/15/sql-createdatabase.html),
[template restrictions](https://www.postgresql.org/docs/15/manage-ag-templatedbs.html),
[index ordering](https://www.postgresql.org/docs/15/indexes-ordering.html),
[pgx execution modes](https://pkg.go.dev/github.com/jackc/pgx/v5#QueryExecMode).
