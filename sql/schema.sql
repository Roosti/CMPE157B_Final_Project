-- Apply to an empty database with psql --single-transaction -v ON_ERROR_STOP=1.
-- Only constraint indexes belong in this baseline; experiment indexes come later.

CREATE TABLE users (
    user_id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    username VARCHAR(50) NOT NULL UNIQUE
        CHECK (username ~ '[^[:space:]]'),
    display_name VARCHAR(100) NOT NULL
        CHECK (display_name ~ '[^[:space:]]'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE servers (
    server_id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    server_name VARCHAR(100) NOT NULL
        CHECK (server_name ~ '[^[:space:]]'),
    owner_user_id BIGINT NOT NULL REFERENCES users(user_id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE server_memberships (
    server_id BIGINT NOT NULL REFERENCES servers(server_id),
    user_id BIGINT NOT NULL REFERENCES users(user_id),
    joined_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (server_id, user_id)
);

CREATE TABLE channels (
    channel_id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    server_id BIGINT NOT NULL REFERENCES servers(server_id),
    channel_name VARCHAR(100) NOT NULL
        CHECK (channel_name ~ '[^[:space:]]'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (server_id, channel_name)
);

CREATE TABLE messages (
    message_id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    channel_id BIGINT NOT NULL REFERENCES channels(channel_id),
    author_user_id BIGINT NOT NULL REFERENCES users(user_id),
    message_body TEXT NOT NULL
        CHECK (message_body ~ '[^[:space:]]'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);
