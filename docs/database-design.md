# Database Design: Messaging Database System

## 1. Design Overview

This project models a Discord-inspired messaging system using five tables: **Users, Servers, Server Memberships, Channels, and Messages**.

The database supports creating users and servers, joining servers, creating channels, sending messages, and retrieving message history. The design provides a normalized foundation for experiments involving indexing, query optimization, and transaction concurrency.

Features such as attachments, reactions, direct messages, and permission hierarchies are outside the project scope.

## 2. Entity-Relationship Diagram

![Entity-relationship diagram showing the five tables, their keys, and relationship cardinalities.](erd.png)

[Editable SVG diagram](erd.svg)

The diagram shows primary keys, foreign keys, uniqueness constraints, and relationship cardinalities.

| Relationship | Cardinality and meaning |
|---|---|
| Users → Servers | One user can own zero or more servers. Each server has exactly one owner. |
| Users → Server Memberships | One user can have zero or more memberships. Each membership identifies exactly one user. |
| Servers → Server Memberships | Each server has one or more memberships, including its owner. Each membership belongs to exactly one server. |
| Servers → Channels | One server can contain zero or more channels. Each channel belongs to exactly one server. |
| Channels → Messages | One channel can contain zero or more messages. Each message belongs to exactly one channel. |
| Users → Messages | One user can author zero or more messages. Each message has exactly one author. |

Users and servers therefore have a many-to-many membership relationship, represented by the Server Memberships table.

## 3. Relational Schema

Notation: **PK** means primary key, **FK** means foreign key, and **UNIQUE** identifies an additional uniqueness constraint. All attributes are required (`NOT NULL`).

The following is relational schema notation, not executable SQL. The executable `CREATE TABLE` statements are in [sql/schema.sql](../sql/schema.sql).

```text
USERS (
    user_id          BIGINT         PK,
    username         VARCHAR(50)    UNIQUE,
    display_name     VARCHAR(100),
    created_at       TIMESTAMPTZ
)

SERVERS (
    server_id        BIGINT         PK,
    server_name      VARCHAR(100),
    owner_user_id    BIGINT         FK → USERS.user_id,
    created_at       TIMESTAMPTZ
)

SERVER_MEMBERSHIPS (
    server_id        BIGINT         FK → SERVERS.server_id,
    user_id          BIGINT         FK → USERS.user_id,
    joined_at        TIMESTAMPTZ,

    PK (server_id, user_id)
)

CHANNELS (
    channel_id       BIGINT         PK,
    server_id        BIGINT         FK → SERVERS.server_id,
    channel_name     VARCHAR(100),
    created_at       TIMESTAMPTZ,

    UNIQUE (server_id, channel_name)
)

MESSAGES (
    message_id       BIGINT         PK,
    channel_id       BIGINT         FK → CHANNELS.channel_id,
    author_user_id   BIGINT         FK → USERS.user_id,
    message_body     TEXT,
    created_at       TIMESTAMPTZ
)
```

### Keys and integrity constraints

Each entity uses a database-generated numeric primary key. Server Memberships uses the composite primary key `(server_id, user_id)`, preventing duplicate membership in the same server.

Usernames are globally unique. Display names and server names may repeat. Channel names are unique within their server, allowing different servers to each contain a channel named `general`.

Foreign keys prevent references to nonexistent users, servers, and channels. Additional `CHECK` constraints will reject blank usernames, display names, server names, channel names, and message bodies.

Two business rules require enforcement beyond these foreign keys:

1. A server's owner must also be a member of that server.
2. A message's author must belong to the server containing its channel when the message is sent.

The `create_server` and `send_message` functions implement these rules for the supported write path. Direct table writes can bypass them. Existing messages remain valid historical records if an author later leaves the server.

An owner would need to transfer ownership or delete the server before leaving it. Owner-departure enforcement and ownership-transfer operations are outside the project scope and will not be implemented.

## 4. Third Normal Form — No transitive dependencies

Non-key attributes do not determine other non-key attributes under the project's business rules.

For example:

- Usernames and display names are stored in Users rather than copied into Messages.
- Server names are stored in Servers rather than copied into Channels.
- Messages reference their channel rather than redundantly storing the channel's server.
- Derived message counts and membership counts are not stored in the baseline schema.

The principal functional dependencies are:

```text
user_id → username, display_name, created_at
username → user_id, display_name, created_at

server_id → server_name, owner_user_id, created_at

(server_id, user_id) → joined_at

channel_id → server_id, channel_name, created_at
(server_id, channel_name) → channel_id, created_at

message_id → channel_id, author_user_id,
             message_body, created_at
```

Each determinant listed above is a candidate key for its relation. Consequently, the design satisfies Third Normal Form.

This organization avoids update anomalies. For example, changing a user's display name requires updating one Users row instead of modifying every message that user has written.

## 5. Message Ordering and Experimental Considerations

Message history will use the ordering:

```text
created_at DESC, message_id DESC
```

The unique message ID breaks ties when messages share a timestamp. This provides deterministic ordering for recent-message retrieval and historical pagination. It defines display order rather than guaranteeing transaction commit order.

The planned indexing experiment will evaluate a composite index on:

```text
(channel_id, created_at DESC, message_id DESC)
```

Indexes are physical access structures and do not change the logical normalization of the tables.

## 6. Database Operations

[sql/operations.sql](../sql/operations.sql) defines two functions and a regular view:

- `create_server(server_name, owner_user_id)` returns the created server and inserts its owner's membership in the same transaction. A failure in either insert rolls back the operation.
- `send_message(channel_id, author_user_id, message_body)` checks membership in the channel's server, inserts the message, and returns it. An unknown channel or missing membership raises SQLSTATE `42501`; existing table constraints validate the message body.
- `message_details` joins each message to its author's current username and display name. It stores no additional data and guarantees no ordering; callers must specify `ORDER BY`.

The functions participate in the caller's transaction, so several operations can be committed or rolled back together. They use the caller's privileges; they do not implement authentication or prevent a privileged client from writing directly to tables.

The membership check acquires `FOR KEY SHARE` row locks on the matching channel and membership until the transaction ends. These locks allow simultaneous sends while blocking deletion or key changes to the checked rows. This prevents membership removal between the check and insert. The application does not support moving channels between servers.

The SQL checks in [sql/schema_test.sql](../sql/schema_test.sql) use an isolated schema and roll back afterward. They include a forced failure on the owner-membership insert to verify that no partial server remains, plus checks for rejected messages, caller rollback, and live author information in the view.
