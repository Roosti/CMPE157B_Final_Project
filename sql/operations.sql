-- Apply after schema.sql, using psql --single-transaction -v ON_ERROR_STOP=1.
-- Functions participate in the caller's transaction and use its privileges.

CREATE OR REPLACE FUNCTION create_server(p_server_name TEXT, p_owner_user_id BIGINT)
RETURNS servers LANGUAGE plpgsql AS $$
DECLARE
    new_server servers%ROWTYPE;
BEGIN
    INSERT INTO servers (server_name, owner_user_id)
    VALUES (p_server_name, p_owner_user_id)
    RETURNING * INTO new_server;

    INSERT INTO server_memberships (server_id, user_id)
    VALUES (new_server.server_id, p_owner_user_id);

    RETURN new_server;
END;
$$;

CREATE OR REPLACE FUNCTION send_message(
    p_channel_id BIGINT, p_author_user_id BIGINT, p_message_body TEXT
)
RETURNS messages LANGUAGE plpgsql AS $$
DECLARE
    new_message messages%ROWTYPE;
BEGIN
    -- Compatible sends can proceed together; deletion/key changes wait until
    -- this transaction finishes, preventing a check-then-insert membership race.
    PERFORM 1
    FROM channels AS c
    JOIN server_memberships AS sm ON sm.server_id = c.server_id
    WHERE c.channel_id = p_channel_id AND sm.user_id = p_author_user_id
    FOR KEY SHARE OF c, sm;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'Channel does not exist or author is not a server member'
            USING ERRCODE = '42501';
    END IF;

    INSERT INTO messages (channel_id, author_user_id, message_body)
    VALUES (p_channel_id, p_author_user_id, p_message_body)
    RETURNING * INTO new_message;

    RETURN new_message;
END;
$$;

-- A regular view: no duplicated rows or stored author names, and no implicit order.
CREATE OR REPLACE VIEW message_details AS
SELECT m.message_id, m.channel_id, m.author_user_id,
       u.username, u.display_name, m.message_body, m.created_at
FROM messages AS m
JOIN users AS u ON u.user_id = m.author_user_id;
