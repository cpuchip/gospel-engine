-- MCP OAuth 2.1 authorization tables (RFC 9728 / RFC 8414 / RFC 7591 / PKCE S256).
-- Additive only: touches no existing tables, safe to run while an older binary is live.
-- Refresh tokens are non-rotating (sliding 90-day idle expiry, 1-year hard grant cap),
-- so mcp_oauth_tokens carries no used_at/grace_uses and mcp_oauth_grants carries no last_replay_at.

CREATE TABLE IF NOT EXISTS mcp_oauth_clients (
    client_id     TEXT PRIMARY KEY,
    client_name   TEXT NOT NULL,
    redirect_uris TEXT[] NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_used_at  TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_mcp_oauth_clients_created
    ON mcp_oauth_clients (created_at) WHERE last_used_at IS NULL;

CREATE TABLE IF NOT EXISTS mcp_oauth_grants (
    id            BIGSERIAL PRIMARY KEY,
    user_id       BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    client_id     TEXT NOT NULL REFERENCES mcp_oauth_clients(client_id),
    client_name   TEXT NOT NULL,
    client_kind   TEXT NOT NULL,
    redirect_host TEXT NOT NULL,
    resource      TEXT NOT NULL,
    scope         TEXT NOT NULL DEFAULT 'mcp:read',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_used_at  TIMESTAMPTZ,
    expires_at    TIMESTAMPTZ NOT NULL,
    revoked_at    TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_mcp_oauth_grants_user
    ON mcp_oauth_grants (user_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_mcp_oauth_grants_client
    ON mcp_oauth_grants (client_id);

CREATE TABLE IF NOT EXISTS mcp_oauth_codes (
    code_hash       TEXT PRIMARY KEY,
    user_id         BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    client_id       TEXT NOT NULL REFERENCES mcp_oauth_clients(client_id),
    redirect_uri    TEXT NOT NULL,
    code_challenge  TEXT NOT NULL,
    resource        TEXT NOT NULL,
    scope           TEXT NOT NULL DEFAULT 'mcp:read',
    expires_at      TIMESTAMPTZ NOT NULL,
    used_at         TIMESTAMPTZ,
    issued_grant_id BIGINT REFERENCES mcp_oauth_grants(id) ON DELETE SET NULL
);

CREATE INDEX IF NOT EXISTS idx_mcp_oauth_codes_expires
    ON mcp_oauth_codes (expires_at);

CREATE TABLE IF NOT EXISTS mcp_oauth_tokens (
    token_hash TEXT PRIMARY KEY,
    kind       TEXT NOT NULL CHECK (kind IN ('access', 'refresh')),
    grant_id   BIGINT NOT NULL REFERENCES mcp_oauth_grants(id) ON DELETE CASCADE,
    user_id    BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    client_id  TEXT NOT NULL,
    resource   TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_mcp_oauth_tokens_grant
    ON mcp_oauth_tokens (grant_id);

CREATE INDEX IF NOT EXISTS idx_mcp_oauth_tokens_expires
    ON mcp_oauth_tokens (expires_at);
