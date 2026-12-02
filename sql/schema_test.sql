\set ON_ERROR_STOP on

-- Test the actual DDL in an isolated schema. Roll back tables, rows, and sequences.
BEGIN;
CREATE SCHEMA messaging_schema_test;
SET LOCAL search_path TO messaging_schema_test;
\ir schema.sql
\ir operations.sql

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

DO $operations_test$
DECLARE
    new_server servers;
    new_channel_id BIGINT;
    new_message messages;
    messages_before BIGINT;
BEGIN
    SELECT * INTO new_server FROM create_server('Function test', 1);
    IF new_server.owner_user_id IS DISTINCT FROM 1
       OR new_server.server_name IS DISTINCT FROM 'Function test'
       OR new_server.created_at IS NULL
       OR NOT EXISTS (
           SELECT 1 FROM server_memberships
           WHERE server_id = new_server.server_id AND user_id = 1
       ) THEN
        RAISE EXCEPTION 'Server creation must return the server and add its owner';
    END IF;

    INSERT INTO channels (server_id, channel_name)
    VALUES (new_server.server_id, 'general') RETURNING channel_id INTO new_channel_id;

    SELECT * INTO new_message FROM send_message(new_channel_id, 1, 'Authorized');
    IF new_message.channel_id IS DISTINCT FROM new_channel_id
       OR new_message.author_user_id IS DISTINCT FROM 1
       OR new_message.message_body IS DISTINCT FROM 'Authorized'
       OR new_message.created_at IS NULL
       OR NOT EXISTS (SELECT 1 FROM messages WHERE message_id = new_message.message_id) THEN
        RAISE EXCEPTION 'Message insertion must return and persist the inserted row';
    END IF;

    SELECT count(*) INTO messages_before FROM messages;
    -- Bob belongs to another server, but not to this channel's server.
    PERFORM expect_error('nonmember',
        format('SELECT send_message(%s, 2, %L)', new_channel_id, 'Unauthorized'), '42501');
    PERFORM expect_error('missing author',
        format('SELECT send_message(%s, 999, %L)', new_channel_id, 'Unknown'), '42501');
    PERFORM expect_error('missing channel', $$SELECT send_message(999, 1, 'Unknown')$$, '42501');
    PERFORM expect_error('blank function message',
        format('SELECT send_message(%s, 1, %L)', new_channel_id, E' \t\n'), '23514');
    PERFORM expect_error('null function message',
        format('SELECT send_message(%s, 1, NULL)', new_channel_id), '23502');
    IF (SELECT count(*) FROM messages) <> messages_before THEN
        RAISE EXCEPTION 'Rejected messages must not leave rows';
    END IF;

    PERFORM expect_error('missing server owner',
        $$SELECT create_server('Missing owner', 999)$$, '23503');
    PERFORM expect_error('blank function server name',
        $$SELECT create_server('   ', 1)$$, '23514');

    -- Inject a failure on the SECOND insert, only in the disposable test schema.
    ALTER TABLE server_memberships ADD CONSTRAINT test_owner_rejection
        CHECK (user_id <> 1) NOT VALID;
    PERFORM expect_error('owner membership failure rolls back server',
        $$SELECT create_server('Must roll back', 1)$$, '23514');
    ALTER TABLE server_memberships DROP CONSTRAINT test_owner_rejection;
    IF EXISTS (SELECT 1 FROM servers WHERE server_name IN ('Must roll back', 'Missing owner')) THEN
        RAISE EXCEPTION 'Failed server creation must not leave a partial server';
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM message_details
        WHERE message_id = new_message.message_id AND channel_id = new_channel_id
          AND author_user_id = 1 AND username = 'alice' AND display_name = 'Alice'
          AND message_body = 'Authorized' AND created_at = new_message.created_at
    ) OR (SELECT count(*) FROM message_details) <> (SELECT count(*) FROM messages) THEN
        RAISE EXCEPTION 'Message view must join each message to exactly one correct author';
    END IF;
    UPDATE users SET display_name = 'Alice Updated' WHERE user_id = 1;
    IF (SELECT display_name FROM message_details WHERE message_id = new_message.message_id)
       IS DISTINCT FROM 'Alice Updated' THEN
        RAISE EXCEPTION 'Message view must reflect current author information';
    END IF;

    -- A caller can roll back successful function calls together.
    BEGIN
        PERFORM create_server('Caller rollback', 1);
        PERFORM send_message(new_channel_id, 1, 'Caller rollback');
        RAISE EXCEPTION USING ERRCODE = 'ZX001', MESSAGE = 'Force caller rollback';
    EXCEPTION WHEN SQLSTATE 'ZX001' THEN
        NULL;
    END;
    IF EXISTS (SELECT 1 FROM servers WHERE server_name = 'Caller rollback')
       OR EXISTS (SELECT 1 FROM messages WHERE message_body = 'Caller rollback') THEN
        RAISE EXCEPTION 'Functions must participate in the caller transaction';
    END IF;
END;
$operations_test$;

ROLLBACK;
\echo 'Schema and operation checks passed; test schema and data rolled back.'
