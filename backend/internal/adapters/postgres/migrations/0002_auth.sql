-- 0002_auth.sql — DUC-37 public signup: accounts and server-side sessions.
-- Additive only: 0001 is unchanged and its synthetic seed keeps working.
-- The adapter stores a precomputed salted password hash and a session digest;
-- it never stores a password or a session token value.

CREATE TABLE users (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- Already normalized by the caller; the database is the uniqueness backstop.
    username      text NOT NULL,
    -- PHC string with a non-empty salt segment, supplied by the caller (never a password).
    password_hash text NOT NULL CHECK (
        char_length(password_hash) BETWEEN 4 AND 512
        AND left(password_hash, 1) = '$'
        AND split_part(split_part(password_hash, '$', 5), '$', 1) <> ''
    ),
    created_at    timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT users_username_key UNIQUE (username),
    CONSTRAINT users_username_normalized CHECK (
        username = lower(username)
        AND char_length(username) BETWEEN 1 AND 64
        AND username !~ '[[:space:]]'
        AND username !~ '[[:cntrl:]]'
    )
);

-- Expiring, revocable server-side sessions. Only the digest of the opaque token is stored.
CREATE TABLE auth_sessions (
    digest      bytea PRIMARY KEY CHECK (octet_length(digest) = 32),
    user_id     uuid NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    created_at  timestamptz NOT NULL,
    expires_at  timestamptz NOT NULL,
    revoked_at  timestamptz,
    CONSTRAINT auth_sessions_expiry CHECK (expires_at > created_at),
    CONSTRAINT auth_sessions_revocation CHECK (revoked_at IS NULL OR revoked_at >= created_at)
);

CREATE INDEX auth_sessions_user ON auth_sessions (user_id);
