# Messaging Database System

A DB 157B project using a Discord-inspired messaging backend to evaluate indexing,
query optimization, and transaction concurrency. Stack: Go, pgx v5,
`net/http`, and PostgreSQL 15 through Docker Compose.

**Status:** SQL schema/functions/view and the six-endpoint Go HTTP API are implemented
with correctness tests. Data generation and experiments are pending; no benchmark
results yet.

## Database design

![ER diagram: users, servers, memberships, channels, and messages.](docs/erd.png)

See the [design document](docs/database-design.md) for the relational schema, keys,
constraints, and 3NF explanation; [SVG diagram](docs/erd.svg) for the vector version.

## Setup

Requires Docker Engine, Docker Compose v2 or newer, and available local ports
5432 and 8080. Run from the repository root; no host Go or PostgreSQL installation
is needed.

```sh
# Start PostgreSQL and wait until ready.
docker compose up -d --wait db

# Create tables ONCE in the empty database; skip if already applied.
docker compose exec -T db psql -X -U messaging -d messaging -v ON_ERROR_STOP=1 --single-transaction -f /sql/schema.sql

# Install or update the functions and view after the tables exist.
docker compose exec -T db psql -X -U messaging -d messaging -v ON_ERROR_STOP=1 --single-transaction -f /sql/operations.sql

# Run correctness checks; safe to repeat.
docker compose exec -T db psql -X -U messaging -d messaging -f /sql/schema_test.sql

# Build and start the HTTP API at http://localhost:8080.
docker compose up -d --build api

# Run Go unit and PostgreSQL integration tests in an isolated schema.
docker compose --profile test run --rm --build test
```

Schema creation is explicit and atomic; rerunning it against existing tables fails.
SQL checks roll back their test schema; Go integration tests remove a separate
schema afterward. Both leave application data untouched.

Connection: `localhost:5432`, database/user `messaging`, password `messaging_dev`.
These are public local-demo credentials for synthetic data; never reuse them for
deployment. The published port binds to `127.0.0.1`.

See [docs/backend.md](docs/backend.md) for endpoints, curl examples, pagination,
testing, and architectural decisions. The API checks supplied IDs and membership;
it does not authenticate callers.

To inspect tables:

```sh
docker compose exec db psql -X -U messaging -d messaging
```

Inside `psql`, use `\dt` to list tables, `\d messages` for table details, and `\q`
to exit. Stop containers with `docker compose down`; the `postgres_data` volume
preserves database files. SQL scripts are mounted read-only at `/sql`.

## Planned experiments

Use reproducible datasets of 100,000 and 1,000,000 messages with skewed channel
activity. Keep data and settings comparable, update planner statistics with
`ANALYZE`, and document repeated trials and cache conditions.

| Experiment | Comparison | Evidence |
|---|---|---|
| Indexing (primary study) | Baseline versus `(channel_id)` versus `(channel_id, created_at DESC, message_id DESC)`, testing added indexes separately. | `EXPLAIN (ANALYZE, BUFFERS)`, latency, index storage, and insert overhead. |
| Pagination | OFFSET versus keyset pagination at equivalent shallow and deep positions, using the same history index. | Matching results, execution plans, and latency across channel sizes. |
| Concurrency | READ COMMITTED, REPEATABLE READ, and SERIALIZABLE snapshot visibility; message inserts with 1, 4, 8, and 16 workers. | Visibility of concurrent commits, committed transactions/second, latency, failures/retries, and final row counts. |

The baseline retains seven indexes created by primary keys and unique constraints;
foreign keys do not automatically index referencing columns. Experimental indexes
are absent from the schema script. We create them explicitly, and PostgreSQL's
planner decides whether to use them.

History uses `(created_at DESC, message_id DESC)` for deterministic ordering.
The isolation test repeats a message query while another transaction inserts and
commits: READ COMMITTED can see the new row on the second query; REPEATABLE READ
and SERIALIZABLE retain their snapshot. This schedule need not cause a serialization
failure. No stored message counter is used.

Report mean, p50, and p95 workload latency, distinguishing database execution time
from end-to-end Go latency. Save raw measurements, query plans, and graphs.

## Files and remaining work

- [docker-compose.yml](docker-compose.yml): PostgreSQL service, health check, and storage.
- [sql/schema.sql](sql/schema.sql): Five tables, generated IDs, defaults, and constraints.
- [sql/operations.sql](sql/operations.sql): `create_server`, `send_message`, and `message_details`.
- [sql/schema_test.sql](sql/schema_test.sql): Isolated SQL correctness checks.
- [cmd/server](cmd/server): Go HTTP handlers, startup, and tests.
- [docs/backend.md](docs/backend.md): API usage and backend decisions.
- [docs/database-design.md](docs/database-design.md): Schema rationale and business rules.

Next: data generation and experiments. Use the functions for server
creation and message insertion; direct table writes can bypass membership rules.
Owner departure, ownership transfer, and a frontend are outside scope.
