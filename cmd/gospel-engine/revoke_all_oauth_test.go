package main

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cpuchip/gospel-engine/internal/db"
	"github.com/cpuchip/gospel-engine/internal/mcpoauth"
	"github.com/cpuchip/gospel-engine/internal/testdb"
)

// TestRevokeAllOAuthPostAndPre008 verifies revoke-all-oauth against a real
// Postgres database both after migration 008 (revoking live grants/tokens and
// deleting pending codes) and on a pre-008 schema without mcp_oauth_grants.
func TestRevokeAllOAuthPostAndPre008(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	database, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	if _, err := database.Pool.Exec(ctx, `
		TRUNCATE mcp_oauth_tokens, mcp_oauth_codes, mcp_oauth_grants, mcp_oauth_clients, sessions, users RESTART IDENTITY CASCADE
	`); err != nil {
		t.Fatal(err)
	}

	var userID int64
	if err := database.Pool.QueryRow(ctx, `INSERT INTO users (google_sub, email) VALUES ('sub-r', 'r@example.org') RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}

	store := mcpoauth.NewPGStore(database)
	now := time.Now().UTC()
	if err := store.RegisterClient(ctx, now, mcpoauth.Client{
		ClientID:     "mcp_c_revtest",
		ClientName:   "Test",
		RedirectURIs: []string{"http://127.0.0.1:41000/cb"},
		CreatedAt:    now,
	}); err != nil {
		t.Fatal(err)
	}
	// Seed one live grant (2 tokens) and one pending code.
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789abcdefghijk"
	ch := "c8X6X3_dummy_not_used_here_0123456789012345"
	_ = verifier
	if _, err := database.Pool.Exec(ctx, `
		INSERT INTO mcp_oauth_grants (user_id, client_id, client_name, client_kind, redirect_host, resource, scope, expires_at)
		VALUES ($1, 'mcp_c_revtest', 'Test', 'other', 'a program on this computer (127.0.0.1)', 'https://engine.example/mcp', 'mcp:read', NOW() + INTERVAL '30 days')
	`, userID); err != nil {
		t.Fatal(err)
	}
	var grantID int64
	_ = database.Pool.QueryRow(ctx, `SELECT id FROM mcp_oauth_grants LIMIT 1`).Scan(&grantID)
	if _, err := database.Pool.Exec(ctx, `
		INSERT INTO mcp_oauth_tokens (token_hash, kind, grant_id, user_id, client_id, resource, expires_at) VALUES
		('hash_at_1', 'access', $1, $2, 'mcp_c_revtest', 'https://engine.example/mcp', NOW() + INTERVAL '1 hour'),
		('hash_rt_1', 'refresh', $1, $2, 'mcp_c_revtest', 'https://engine.example/mcp', NOW() + INTERVAL '90 days')
	`, grantID, userID); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateAuthCode(ctx, now, mcpoauth.AuthCode{
		CodeHash: "hash_code_1", UserID: userID, ClientID: "mcp_c_revtest",
		RedirectURI: "http://127.0.0.1:41000/cb", CodeChallenge: ch,
		Resource: "https://engine.example/mcp", Scope: mcpoauth.ScopeRead, ExpiresAt: now.Add(5 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	g, tok, c, pre008, err := revokeAllOAuth(ctx, conn)
	if err != nil || pre008 || g != 1 || tok != 2 || c != 1 {
		t.Fatalf("post-008 revokeAllOAuth = (%d, %d, %d, %v, %v), want (1, 2, 1, false, nil)", g, tok, c, pre008, err)
	}
	// Running a second time is idempotent (0, 0, 0).
	g, tok, c, pre008, err = revokeAllOAuth(ctx, conn)
	if err != nil || pre008 || g != 0 || tok != 0 || c != 0 {
		t.Fatalf("second revokeAllOAuth = (%d, %d, %d, %v, %v), want (0, 0, 0, false, nil)", g, tok, c, pre008, err)
	}

	// Simulate pre-008 backup: drop OAuth tables in a fresh schema-less state, verify exit 0 / pre008=true,
	// then restore migrations cleanly so subsequent tests see the full schema.
	if _, err := conn.Exec(ctx, `
		DROP TABLE mcp_oauth_tokens, mcp_oauth_codes, mcp_oauth_grants, mcp_oauth_clients;
		DELETE FROM schema_migrations WHERE version = 8;
	`); err != nil {
		t.Fatal(err)
	}
	g, tok, c, pre008, err = revokeAllOAuth(ctx, conn)
	if err != nil || !pre008 || g != 0 || tok != 0 || c != 0 {
		t.Fatalf("pre-008 revokeAllOAuth = (%d, %d, %d, %v, %v), want (0, 0, 0, true, nil)", g, tok, c, pre008, err)
	}
	// Re-apply migration 008 cleanly for the shared test DB.
	d2, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("re-open after pre-008 test: %v", err)
	}
	d2.Close()
}
