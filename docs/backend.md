# Go HTTP Backend

The server uses Go 1.25, `net/http`, and pgx v5.13.0. Run it through Docker Compose
after installing the SQL schema and operations, as described in the README.

## Run and test

```sh
docker compose up -d --build api
docker compose logs api

# Unit and PostgreSQL integration tests; no host Go installation needed.
docker compose --profile test run --rm --build test
```

Integration tests create a uniquely named schema, load the real SQL scripts, and
remove only that schema afterward. They leave application data untouched. Tests
cover all six endpoints, invalid input, membership rejection, tied-timestamp
pagination, concurrent sends, and cancellation. This is correctness testing, not
a throughput benchmark.

For local Go development, install Go 1.25 or newer:

```sh
DATABASE_URL='postgres://messaging:messaging_dev@localhost:5432/messaging?sslmode=disable' go run ./cmd/server
go test ./...
```

Native integration tests additionally require `TEST_DATABASE_URL` set to a local
development database whose user can create schemas. Without it, `go test` runs
unit tests and explicitly skips integration tests. `HTTP_ADDR` defaults to
`127.0.0.1:8080`; Compose sets `:8080` inside the container and publishes localhost
only.

## API

POST bodies require `Content-Type: application/json`. Unknown fields, invalid IDs,
blank required text, and multiple JSON values are rejected. Bodies are limited to
64 KiB. Successful POSTs return `201` with the inserted row; history returns `200`
with a JSON array, including `[]` for an empty or exhausted channel.

| Method and path | JSON body or query parameters |
|---|---|
| `POST /users` | `username`, `display_name` |
| `POST /servers` | `server_name`, `owner_user_id` |
| `POST /servers/{id}/members` | `user_id` |
| `POST /servers/{id}/channels` | `channel_name` |
| `POST /channels/{id}/messages` | `author_user_id`, `message_body` |
| `GET /channels/{id}/messages` | `limit`, `offset` OR `before_created_at` + `before_message_id` |

History defaults to 50 messages, with a maximum of 100, newest first. For keyset
pagination, pass both values from the last returned message. Timestamps use RFC3339
with up to six fractional digits, matching PostgreSQL microsecond precision. Do
not combine a cursor with `offset`. Unknown or repeated query parameters fail.

Example history requests:

```sh
curl -sS 'http://localhost:8080/channels/1/messages?limit=2'
curl -sS 'http://localhost:8080/channels/1/messages?limit=2&offset=2'
curl -sS -G 'http://localhost:8080/channels/1/messages' \
  --data-urlencode 'limit=2' \
  --data-urlencode 'before_created_at=2026-12-01T12:00:00.123456Z' \
  --data-urlencode 'before_message_id=42'
```

Application errors use `{"error":"description"}`. Invalid input returns `400`,
missing referenced rows `404`, duplicates `409`, oversized bodies `413`, wrong
content type `415`, and canceled/timed-out database operations `504`. Missing
membership or a missing channel on message insertion returns `403`, matching the
SQL function's combined check. Transaction conflicts return `409` without an
automatic retry. Unexpected database errors are logged and return a generic `500`.
The standard router handles unknown routes (`404`) and wrong methods (`405`).

## Demonstration

These IDs assume an empty database. Otherwise, substitute IDs from the responses.

```sh
curl -sS http://localhost:8080/users -H 'Content-Type: application/json' \
  -d '{"username":"alice","display_name":"Alice"}'
curl -sS http://localhost:8080/users -H 'Content-Type: application/json' \
  -d '{"username":"bob","display_name":"Bob"}'
curl -sS http://localhost:8080/servers -H 'Content-Type: application/json' \
  -d '{"server_name":"Databases","owner_user_id":1}'
curl -sS http://localhost:8080/servers/1/channels -H 'Content-Type: application/json' \
  -d '{"channel_name":"general"}'

# Rejected: Bob has not joined the server yet (403).
curl -sS http://localhost:8080/channels/1/messages -H 'Content-Type: application/json' \
  -d '{"author_user_id":2,"message_body":"Hello"}'

curl -sS http://localhost:8080/servers/1/members -H 'Content-Type: application/json' \
  -d '{"user_id":2}'
curl -sS http://localhost:8080/channels/1/messages -H 'Content-Type: application/json' \
  -d '{"author_user_id":2,"message_body":"Hello"}'
curl -sS 'http://localhost:8080/channels/1/messages?limit=50'
```

## Decisions to defend

- **One server package:** handlers execute explicit SQL; no ORM or service/repository
  layers are needed for six operations.
- **One shared connection pool:** up to eight database connections serve concurrent
  HTTP requests safely. Each query borrows a connection; the code does not share a
  transaction or a raw connection between requests.
- **Database functions for multi-step rules:** server creation calls `create_server`;
  sending calls `send_message`. A function call is one atomic statement in the
  default READ COMMITTED transaction. Go does not duplicate the membership logic.
- **Parameterized SQL:** request values are bound as `$1`, `$2`, etc. Pagination
  selects between two fixed query forms rather than interpolating user SQL.
- **Bounded operations:** request contexts give database work a five-second budget;
  the HTTP server has read/write timeouts and drains requests on shutdown before
  closing the pool.
- **Direct history query:** reads use `messages`, preserving the workload for our
  index/pagination experiments. `message_details` remains available for SQL demos.
  Empty results require a second lookup to distinguish a missing channel from an
  exhausted page; this contributes to end-to-end application latency.
- **Local demonstration scope:** supplied user IDs are not authenticated. The API
  checks membership but cannot verify who made the request. Use synthetic data;
  both published ports bind to localhost. No edit, delete, ownership-transfer, or
  channel-move endpoints are provided.

References: [Go HTTP server](https://pkg.go.dev/net/http),
[pgx connection pooling](https://pkg.go.dev/github.com/jackc/pgx/v5/pgxpool).
