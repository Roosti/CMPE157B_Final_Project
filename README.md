# Messaging Database System

A DB 157B: Advanced Database Systems school project studying PostgreSQL indexing,
query optimization, and transaction concurrency through a Discord-inspired
messaging database. The goal is to build a small working messaging backend and
use controlled experiments to explain database correctness and performance.

The intended operations are creating users and servers, joining servers, creating
channels, sending messages, and retrieving recent or historical channel messages.
The current milestone implements and tests the five-table database schema. The Go
backend, synthetic data generator, and performance experiments are planned work;
no benchmark results are available yet.

The planned application uses Go, pgx v5, and the standard library's `net/http` and
`testing` packages. PostgreSQL runs through Docker Compose. The project emphasizes
measurable database behavior and architectural decisions that can be explained
and defended in the final presentation. A frontend is outside scope.

## Database design and ER diagram

![Messaging database ER diagram showing five tables and their relationships.](docs/erd.png)

The [design document](docs/database-design.md) records the relational schema,
primary and foreign keys, cardinalities, business rules, and Third Normal Form
explanation. An [SVG version of the ER diagram](docs/erd.svg) is also available.

| Table | Purpose |
|---|---|
| `users` | User identities and display names. |
| `servers` | Communities, each with one owner. |
| `server_memberships` | Many-to-many association between users and servers. |
| `channels` | Named channels within a server. |
| `messages` | Message content, author, channel, and timestamp. |

The membership primary key `(server_id, user_id)` prevents duplicate memberships.
The unique channel key `(server_id, channel_name)` allows different servers to
each have a `general` channel. Derived message counters are excluded.

## Repository contents

| Path | Contents |
|---|---|
| `docker-compose.yml` | PostgreSQL service, local port binding, health check, and persistent volume. |
| `sql/schema.sql` | Executable definitions for the five tables and their constraints. |
| `sql/schema_test.sql` | Isolated SQL correctness checks with transaction rollback. |
| `docs/database-design.md` | Database design and normalization explanation. |
| `docs/erd.png`, `docs/erd.svg` | ER diagram for documentation and presentation. |

## Requirements

- Docker Engine with Docker Compose v2 or newer.
- Local port 5432 available.

The Compose service uses PostgreSQL 15, which is already available in the initial
development environment. No host PostgreSQL installation is needed.

## Docker setup and schema installation

Run these commands from the repository root:

```sh
docker compose up -d --wait db
```

Compose runs the database service `db`, waits for its health check, and mounts
`./sql` read-only at `/sql` inside the container. The named volume `postgres_data`
stores database files outside the container's writable layer and preserves them
when the container stops or is recreated.

The database is `messaging`, with user `messaging` and password `messaging_dev`.
These are deliberately public credentials for a local demonstration with synthetic
data. The published port is bound to `127.0.0.1`, rather than all host interfaces.
The password must never be reused for a deployed database or another account.
Environment variables do not hide it, and local processes and containers on the
same Docker network may still reach the database. Deployment would require
private credentials and a restricted application role.

Apply the schema once to the empty application database:

```sh
docker compose exec -T db psql -X -U messaging -d messaging -v ON_ERROR_STOP=1 --single-transaction -f /sql/schema.sql
```

`--single-transaction` makes schema creation atomic: either every table is created
or none is. `ON_ERROR_STOP=1` makes SQL errors fail the command. Applying the schema
again fails rather than silently accepting existing tables with potentially
different definitions. Starting the container does not automatically apply SQL.

## Check database correctness

```sh
docker compose exec -T db psql -X -U messaging -d messaging -f /sql/schema_test.sql
```

The checks load the actual schema into a separate `messaging_schema_test` schema,
exercise valid inserts and invalid inputs, and roll back the entire test
transaction. They do not insert into or delete from the application tables.
Failures stop the script and return a nonzero exit status.

Coverage includes unique usernames, composite membership keys, channel names scoped
to servers, all six foreign keys, blank text, NULLs, length limits, referenced-row
deletion, generated IDs, timestamp defaults, empty channels, and tied-timestamp
message ordering.

## Inspect the tables

```sh
docker compose exec db psql -X -U messaging -d messaging
```

Inside `psql`:

```text
\dt
\d messages
\q
```

For a future Go client, the connection string is:

```text
postgres://messaging:messaging_dev@localhost:5432/messaging?sslmode=disable
```

Stop the project containers while preserving the database volume:

```sh
docker compose down
```

## Planned experiment: message-history indexing

The indexing experiment will compare the same channel-history workload with and
without a purpose-built composite B-tree index. The baseline already contains
seven unique B-tree indexes created automatically by primary keys and `UNIQUE`
constraints:

| Table | Baseline indexed columns | Constraint |
|---|---|---|
| `users` | `(user_id)` | Primary key |
| `users` | `(username)` | Unique username |
| `servers` | `(server_id)` | Primary key |
| `server_memberships` | `(server_id, user_id)` | Composite primary key |
| `channels` | `(channel_id)` | Primary key |
| `channels` | `(server_id, channel_name)` | Unique channel name within a server |
| `messages` | `(message_id)` | Primary key |

A foreign key does not automatically create an index on its referencing column.
In particular, the baseline has no index starting with `messages.channel_id`.
The message primary-key index supports lookups by message ID but does not directly
provide filtering by channel and ordering by timestamp.

Once synthetic data is loaded, a representative query to analyze is:

```sql
EXPLAIN (ANALYZE, BUFFERS)
SELECT message_id, author_user_id, message_body, created_at
FROM messages
WHERE channel_id = 42
ORDER BY created_at DESC, message_id DESC
LIMIT 50;
```

The experimental index will be:

```sql
CREATE INDEX messages_channel_history_idx
ON messages (channel_id, created_at DESC, message_id DESC);
```

This groups entries by channel, then orders them by timestamp and message ID. It
is intended to support recent-message retrieval, timestamp ranges within a
channel, and historical keyset pagination. Message ID breaks timestamp ties;
this ordering does not guarantee transaction commit order.

We create the index explicitly. PostgreSQL's planner then estimates whether using
it is cheaper than other execution strategies. It may still choose a sequential
scan, particularly for small tables or queries that retrieve many rows. Performance
improvement is a hypothesis to measure, not an existing project result.

The comparison will retain identical constraints and vary only the added index:

| Configuration | Indexes |
|---|---|
| Baseline | Seven indexes supporting existing constraints. |
| Experimental | The same seven plus `messages_channel_history_idx`. |

Planned evaluation:

- Generate reproducible datasets of 100,000 and 1,000,000 messages with skewed
  channel activity; compare busy and less active channels.
- Keep the data, query parameters, hardware, and PostgreSQL settings comparable,
  and run `ANALYZE messages` after loading data to update planner statistics.
- Save `EXPLAIN (ANALYZE, BUFFERS)` output before and after adding the index,
  including scan choices, sorting, execution time, and buffer activity.
- Use repeated trials with documented warm-up and cache conditions. Distinguish
  PostgreSQL execution time from end-to-end Go latency; report mean, p50, and p95
  latency for the repeated workload.
- Measure additional index storage and message-insert overhead using a separate,
  controlled write workload. The existing message primary-key index is maintained
  in both configurations.
- Compare OFFSET and keyset pagination at equivalent positions in fixed data,
  using the same deterministic ordering.

The experimental index is intentionally absent from `sql/schema.sql` so that the
baseline can be reproduced. Query plans, raw measurements, and graphs will be
added when the experiments are implemented and run.

## Implementation boundaries

- IDs use `GENERATED ALWAYS AS IDENTITY`; callers normally omit them on insert.
- Timestamps default to `CURRENT_TIMESTAMP`; the container uses UTC.
- Text checks reject empty and whitespace-only values. Names are case-sensitive;
  no trimming or case normalization is performed.
- Foreign keys use PostgreSQL's default `NO ACTION` behavior: referenced rows
  cannot be deleted while dependent rows remain. There are no cascading deletes.
- Primary keys and unique constraints create baseline indexes. The message-history
  index is deferred until the indexing experiment; there is no derived counter.
- Membership-aware message insertion, transactional server creation with its owner
  membership, and a demonstration view are follow-up steps. The table constraints
  alone do not enforce these cross-table membership rules. Owner-departure
  enforcement and ownership transfer remain outside scope.

## References

- [PostgreSQL 15 constraints](https://www.postgresql.org/docs/15/ddl-constraints.html)
- [PostgreSQL 15 CREATE TABLE and identity columns](https://www.postgresql.org/docs/15/sql-createtable.html)
- [PostgreSQL 15 multicolumn indexes](https://www.postgresql.org/docs/15/indexes-multicolumn.html)
- [PostgreSQL 15 indexes and ordering](https://www.postgresql.org/docs/15/indexes-ordering.html)
- [Official PostgreSQL Docker image](https://hub.docker.com/_/postgres)
- [Docker port publishing](https://docs.docker.com/engine/network/port-publishing/)
