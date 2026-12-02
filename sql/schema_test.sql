\set ON_ERROR_STOP on

-- Test the actual DDL in an isolated schema. Roll back tables, rows, and sequences.
BEGIN;
CREATE SCHEMA messaging_schema_test;
SET LOCAL search_path TO messaging_schema_test;
\ir schema.sql

INSERT INTO users (username, display_name)
VALUES ('alice', 'Alice'), ('bob', 'Bob');

INSERT INTO servers (server_name, owner_user_id)
VALUES ('Database Systems', 1), ('Database Systems', 1);

INSERT INTO server_memberships (server_id, user_id)
VALUES (1, 1), (1, 2), (2, 1);

-- The same channel name is valid in different servers.
INSERT INTO channels (server_id, channel_name)
VALUES (1, 'general'), (2, 'general');

-- Duplicate bodies and timestamps are valid. IDs break timestamp ties.
INSERT INTO messages (channel_id, author_user_id, message_body, created_at)
VALUES (1, 1, 'Hello', '2026-12-01 12:00:00+00'),
       (1, 2, 'Hello', '2026-12-01 12:00:00+00'),
       (1, 1, 'Hello', '2026-12-01 12:00:00+00');

DO $$
BEGIN
    IF (SELECT array_agg(message_id ORDER BY created_at DESC, message_id DESC)
        FROM messages WHERE channel_id = 1) <> ARRAY[3, 2, 1]::BIGINT[] THEN
        RAISE EXCEPTION 'Message ordering is incorrect';
    END IF;
    IF (SELECT count(*) FROM messages WHERE channel_id = 2) <> 0 THEN
        RAISE EXCEPTION 'Expected an empty second channel';
    END IF;
    IF EXISTS (SELECT 1 FROM users WHERE user_id <= 0 OR created_at IS NULL) THEN
        RAISE EXCEPTION 'Expected generated IDs and default timestamps';
    END IF;
END;
$$;

-- Catch only the expected SQLSTATE; unexpected errors fail the test run.
CREATE FUNCTION expect_error(label TEXT, statement TEXT, expected_state TEXT)
RETURNS VOID LANGUAGE plpgsql AS $$
BEGIN
    BEGIN
        EXECUTE statement;
    EXCEPTION WHEN OTHERS THEN
        IF SQLSTATE <> expected_state THEN
            RAISE EXCEPTION '%: expected SQLSTATE %, got % (%)',
                label, expected_state, SQLSTATE, SQLERRM;
        END IF;
        RETURN;
    END;
    RAISE EXCEPTION '%: expected SQLSTATE %, but statement succeeded',
        label, expected_state;
END;
$$;

-- 23505: uniqueness; 23503: foreign key; 23514: CHECK;
-- 23502: NOT NULL; 22001: string length; 428C9: explicit identity value.
SELECT expect_error(label, statement, expected_state)
FROM (VALUES
    ('duplicate username', $$INSERT INTO users (username, display_name) VALUES ('alice', 'Another Alice')$$, '23505'),
    ('duplicate membership', $$INSERT INTO server_memberships (server_id, user_id) VALUES (1, 1)$$, '23505'),
    ('duplicate channel name', $$INSERT INTO channels (server_id, channel_name) VALUES (1, 'general')$$, '23505'),
    ('unknown owner', $$INSERT INTO servers (server_name, owner_user_id) VALUES ('Unknown', 999)$$, '23503'),
    ('unknown membership server', $$INSERT INTO server_memberships (server_id, user_id) VALUES (999, 1)$$, '23503'),
    ('unknown membership user', $$INSERT INTO server_memberships (server_id, user_id) VALUES (1, 999)$$, '23503'),
    ('unknown channel server', $$INSERT INTO channels (server_id, channel_name) VALUES (999, 'general')$$, '23503'),
    ('unknown message channel', $$INSERT INTO messages (channel_id, author_user_id, message_body) VALUES (999, 1, 'Hello')$$, '23503'),
    ('unknown message author', $$INSERT INTO messages (channel_id, author_user_id, message_body) VALUES (1, 999, 'Hello')$$, '23503'),
    ('blank username', $$INSERT INTO users (username, display_name) VALUES ('', 'Blank')$$, '23514'),
    ('blank display name', $$INSERT INTO users (username, display_name) VALUES ('blank', E' \t\n')$$, '23514'),
    ('blank server name', $$INSERT INTO servers (server_name, owner_user_id) VALUES ('   ', 1)$$, '23514'),
    ('blank channel name', $$INSERT INTO channels (server_id, channel_name) VALUES (1, E'\t')$$, '23514'),
    ('blank message', $$INSERT INTO messages (channel_id, author_user_id, message_body) VALUES (1, 1, E' \n\t')$$, '23514'),
    ('null username', $$INSERT INTO users (username, display_name) VALUES (NULL, 'Null')$$, '23502'),
    ('null owner', $$INSERT INTO servers (server_name, owner_user_id) VALUES ('Null', NULL)$$, '23502'),
    ('null membership user', $$INSERT INTO server_memberships (server_id, user_id) VALUES (1, NULL)$$, '23502'),
    ('null channel server', $$INSERT INTO channels (server_id, channel_name) VALUES (NULL, 'Null')$$, '23502'),
    ('null message body', $$INSERT INTO messages (channel_id, author_user_id, message_body) VALUES (1, 1, NULL)$$, '23502'),
    ('long username', $$INSERT INTO users (username, display_name) VALUES (repeat('x', 51), 'Long')$$, '22001'),
    ('long display name', $$INSERT INTO users (username, display_name) VALUES ('long', repeat('x', 101))$$, '22001'),
    ('long server name', $$INSERT INTO servers (server_name, owner_user_id) VALUES (repeat('x', 101), 1)$$, '22001'),
    ('long channel name', $$INSERT INTO channels (server_id, channel_name) VALUES (1, repeat('x', 101))$$, '22001'),
    ('referenced user deletion', $$DELETE FROM users WHERE user_id = 1$$, '23503'),
    ('referenced server deletion', $$DELETE FROM servers WHERE server_id = 1$$, '23503'),
    ('referenced channel deletion', $$DELETE FROM channels WHERE channel_id = 1$$, '23503'),
    ('explicit identity value', $$INSERT INTO users (user_id, username, display_name) VALUES (999, 'manual', 'Manual')$$, '428C9')
) AS cases(label, statement, expected_state);

ROLLBACK;
\echo 'Schema checks passed; test schema and data rolled back.'
