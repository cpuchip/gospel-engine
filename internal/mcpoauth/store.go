package mcpoauth

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cpuchip/gospel-engine/internal/db"
)

const (
	CodeLifetime        = 5 * time.Minute
	CodeRetention       = 10 * time.Minute
	AccessLifetime      = time.Hour
	RefreshLifetime     = 90 * 24 * time.Hour
	GrantMaxLifetime    = 365 * 24 * time.Hour
	EndedGrantRetention = 30 * 24 * time.Hour
	MaxLiveGrantsUser   = 20
	UnusedClientTTL     = 24 * time.Hour
	MaxUnusedClients    = 5000
	ClientRetention     = 365 * 24 * time.Hour
	GrantRateLimit      = 600
	grantTouchInterval  = time.Minute
)

var (
	ErrInvalidClient = errors.New("invalid_client")
	ErrInvalidGrant  = errors.New("invalid_grant")
	ErrInvalidTarget = errors.New("invalid_target")
	ErrCodeReplay    = errors.New("code_replay")
)

// TokenRejectError carries bounded audit metadata (reason, grant ID, and derived
// client kind) for structured server logging on /oauth/token 400/401 rejections,
// while the HTTP response to the caller remains a standard generic OAuth error.
type TokenRejectError struct {
	Err        error
	Reason     string
	GrantID    int64
	ClientKind string
}

func (e *TokenRejectError) Error() string { return e.Err.Error() + ": " + e.Reason }
func (e *TokenRejectError) Unwrap() error { return e.Err }

// Client is a registered public OAuth client (RFC 7591).
type Client struct {
	ClientID     string
	ClientName   string
	RedirectURIs []string
	CreatedAt    time.Time
	LastUsedAt   *time.Time
}

// Grant represents one user's signed-in app grant.
type Grant struct {
	ID           int64
	UserID       int64
	ClientID     string
	ClientName   string
	ClientKind   string
	RedirectHost string
	Resource     string
	Scope        string
	CreatedAt    time.Time
	LastUsedAt   *time.Time
	ExpiresAt    time.Time
	RevokedAt    *time.Time
}

// AuthCode is a single-use authorization code record (stored hashed).
type AuthCode struct {
	CodeHash      string
	UserID        int64
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	Resource      string
	Scope         string
	ExpiresAt     time.Time
}

// EvictedGrant identifies a live grant ended during code exchange because the
// user reached MaxLiveGrantsUser.
type EvictedGrant struct {
	ID         int64
	ClientKind string
}

// ExchangeResult holds metadata returned after a code or refresh exchange.
type ExchangeResult struct {
	GrantID    int64
	ClientKind string
	Scope      string
	Evicted    []EvictedGrant
}

// Store abstracts Postgres persistence for MCP OAuth (implemented by PGStore
// and MemStore for fast unit tests).
type Store interface {
	RegisterClient(ctx context.Context, now time.Time, c Client) error
	GetClient(ctx context.Context, clientID string) (*Client, error)
	CreateAuthCode(ctx context.Context, now time.Time, code AuthCode) error
	ExchangeAuthCode(ctx context.Context, now time.Time, codeHash, clientID, redirectURI, resource, verifier, accessHash, refreshHash string) (*ExchangeResult, error)
	RefreshToken(ctx context.Context, now time.Time, refreshHash, clientID, resource, newAccessHash string) (*ExchangeResult, error)
	ValidateAccessToken(ctx context.Context, now time.Time, accessHash, expectedResource string) (*Grant, error)
	TouchGrantIfStale(g *Grant, now time.Time)
	RevokeByToken(ctx context.Context, now time.Time, tokenHash, clientID string) (grantID int64, clientKind string, revoked bool, err error)
	ListGrantsByUser(ctx context.Context, userID int64) ([]*Grant, error)
	RevokeGrantByUser(ctx context.Context, now time.Time, grantID, userID int64) (clientKind string, revoked bool, err error)
	RevokeAllGrantsByUser(ctx context.Context, now time.Time, userID int64) (int64, error)
}

// ============================================================================
// PGStore — production PostgreSQL implementation
// ============================================================================

type PGStore struct {
	DB        *db.DB
	AccessTTL time.Duration // optional override for tests; 0 uses AccessLifetime
}

func NewPGStore(database *db.DB) *PGStore {
	return &PGStore{DB: database}
}

func (s *PGStore) accessTTL() time.Duration {
	if s.AccessTTL > 0 {
		return s.AccessTTL
	}
	return AccessLifetime
}

// cleanupStale prunes expired codes, expired tokens, ended grants older than 30
// days, and unreferenced old/excess clients in its own best-effort transaction.
// Every client DELETE guards with NOT EXISTS on codes and grants so a referenced
// row can never cause a foreign-key violation.
func (s *PGStore) cleanupStale(ctx context.Context, now time.Time) error {
	tx, err := s.DB.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	// 1. Prune expired authorization codes past their retention window.
	if _, err := tx.Exec(ctx, `
		DELETE FROM mcp_oauth_codes
		WHERE expires_at < $1
	`, now.Add(-CodeRetention)); err != nil {
		return fmt.Errorf("prune codes: %w", err)
	}

	// 2. Prune expired access tokens immediately; retain expired refresh tokens
	// for EndedGrantRetention (30 days) so returning idle clients still log
	// token_expired with their real grant_id and client kind.
	endedCutoff := now.Add(-EndedGrantRetention)
	if _, err := tx.Exec(ctx, `
		DELETE FROM mcp_oauth_tokens
		WHERE (kind = 'access' AND expires_at <= $1)
		   OR (kind = 'refresh' AND expires_at < $2)
	`, now, endedCutoff); err != nil {
		return fmt.Errorf("prune tokens: %w", err)
	}

	// 3. Prune ended grants older than 30 days (their tokens cascade).
	if _, err := tx.Exec(ctx, `
		DELETE FROM mcp_oauth_grants
		WHERE (revoked_at IS NOT NULL AND revoked_at < $1)
		   OR expires_at < $1
	`, endedCutoff); err != nil {
		return fmt.Errorf("prune grants: %w", err)
	}

	// 4. Prune never-used clients older than 24 h that have no codes or grants.
	if _, err := tx.Exec(ctx, `
		DELETE FROM mcp_oauth_clients c
		WHERE c.last_used_at IS NULL
		  AND c.created_at < $1
		  AND NOT EXISTS (SELECT 1 FROM mcp_oauth_codes co WHERE co.client_id = c.client_id)
		  AND NOT EXISTS (SELECT 1 FROM mcp_oauth_grants g WHERE g.client_id = c.client_id)
	`, now.Add(-UnusedClientTTL)); err != nil {
		return fmt.Errorf("prune unused clients: %w", err)
	}

	// 5. Prune old once-used clients (> 1 year past last grant activity) with no remaining rows.
	if _, err := tx.Exec(ctx, `
		DELETE FROM mcp_oauth_clients c
		WHERE c.last_used_at IS NOT NULL
		  AND c.last_used_at < $1
		  AND NOT EXISTS (SELECT 1 FROM mcp_oauth_codes co WHERE co.client_id = c.client_id)
		  AND NOT EXISTS (SELECT 1 FROM mcp_oauth_grants g WHERE g.client_id = c.client_id)
	`, now.Add(-ClientRetention)); err != nil {
		return fmt.Errorf("prune old clients: %w", err)
	}

	// 6. Enforce total cap on never-used clients (evict oldest unreferenced rows).
	if _, err := tx.Exec(ctx, `
		DELETE FROM mcp_oauth_clients
		WHERE client_id IN (
			SELECT c.client_id FROM mcp_oauth_clients c
			WHERE c.last_used_at IS NULL
			  AND NOT EXISTS (SELECT 1 FROM mcp_oauth_codes co WHERE co.client_id = c.client_id)
			  AND NOT EXISTS (SELECT 1 FROM mcp_oauth_grants g WHERE g.client_id = c.client_id)
			ORDER BY c.created_at DESC
			OFFSET $1
		)
	`, MaxUnusedClients-1); err != nil {
		return fmt.Errorf("cap unused clients: %w", err)
	}

	return tx.Commit(ctx)
}

func (s *PGStore) RegisterClient(ctx context.Context, now time.Time, c Client) error {
	// Best-effort cleanup in its own transaction: a cleanup fault logs and never
	// blocks new dynamic client registrations.
	if err := s.cleanupStale(ctx, now); err != nil {
		log.Printf("mcp_oauth cleanup error: %v", err)
	}

	_, err := s.DB.Pool.Exec(ctx, `
		INSERT INTO mcp_oauth_clients (client_id, client_name, redirect_uris, created_at)
		VALUES ($1, $2, $3, $4)
	`, c.ClientID, c.ClientName, c.RedirectURIs, now)
	return err
}

func (s *PGStore) GetClient(ctx context.Context, clientID string) (*Client, error) {
	var c Client
	err := s.DB.Pool.QueryRow(ctx, `
		SELECT client_id, client_name, redirect_uris, created_at, last_used_at
		FROM mcp_oauth_clients
		WHERE client_id = $1
	`, clientID).Scan(&c.ClientID, &c.ClientName, &c.RedirectURIs, &c.CreatedAt, &c.LastUsedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *PGStore) CreateAuthCode(ctx context.Context, now time.Time, code AuthCode) error {
	// Best-effort cleanup of codes past their retention window.
	if _, err := s.DB.Pool.Exec(ctx, `DELETE FROM mcp_oauth_codes WHERE expires_at < $1`, now.Add(-CodeRetention)); err != nil {
		log.Printf("mcp_oauth prune codes error: %v", err)
	}
	_, err := s.DB.Pool.Exec(ctx, `
		INSERT INTO mcp_oauth_codes
			(code_hash, user_id, client_id, redirect_uri, code_challenge, resource, scope, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, code.CodeHash, code.UserID, code.ClientID, code.RedirectURI, code.CodeChallenge, code.Resource, code.Scope, code.ExpiresAt)
	return err
}

func (s *PGStore) ExchangeAuthCode(
	ctx context.Context, now time.Time,
	codeHash, clientID, redirectURI, resource, verifier, accessHash, refreshHash string,
) (*ExchangeResult, error) {
	tx, err := s.DB.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var clientName string
	err = tx.QueryRow(ctx, `SELECT client_name FROM mcp_oauth_clients WHERE client_id = $1`, clientID).Scan(&clientName)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &TokenRejectError{Err: ErrInvalidClient, Reason: "unknown_client", ClientKind: "other"}
	}
	if err != nil {
		return nil, err
	}

	var (
		userID        int64
		storedClient  string
		storedRedir   string
		challenge     string
		storedRes     string
		storedScope   string
		expiresAt     time.Time
		usedAt        *time.Time
		issuedGrantID *int64
	)
	err = tx.QueryRow(ctx, `
		SELECT user_id, client_id, redirect_uri, code_challenge, resource, scope, expires_at, used_at, issued_grant_id
		FROM mcp_oauth_codes
		WHERE code_hash = $1
		FOR UPDATE
	`, codeHash).Scan(&userID, &storedClient, &storedRedir, &challenge, &storedRes, &storedScope, &expiresAt, &usedAt, &issuedGrantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "code_unknown", ClientKind: "other"}
	}
	if err != nil {
		return nil, err
	}

	clientKind := ClientKindFromRedirect(storedRedir)

	// Always verify client_id FIRST so another client cannot trigger replay revocation.
	if storedClient != clientID {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "code_wrong_client", ClientKind: clientKind}
	}

	if usedAt != nil {
		var gid int64
		if issuedGrantID != nil {
			gid = *issuedGrantID
			// Lock grant first, then tokens (consistent lock order).
			if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_grants SET revoked_at = $1 WHERE id = $2 AND revoked_at IS NULL`, now, gid); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_tokens SET revoked_at = $1 WHERE grant_id = $2 AND revoked_at IS NULL`, now, gid); err != nil {
				return nil, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return nil, &TokenRejectError{Err: ErrCodeReplay, Reason: "code_replay", GrantID: gid, ClientKind: clientKind}
	}

	if !expiresAt.After(now) {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "code_expired", ClientKind: clientKind}
	}
	// Exact redirect_uri match at /oauth/token (including loopback port).
	if storedRedir != redirectURI {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "code_wrong_redirect", ClientKind: clientKind}
	}
	if resource != "" && resource != storedRes {
		return nil, &TokenRejectError{Err: ErrInvalidTarget, Reason: "foreign_resource", ClientKind: clientKind}
	}
	if !VerifyPKCES256(verifier, challenge) {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "code_bad_verifier", ClientKind: clientKind}
	}

	// Evict least-recently-used live grants if user is already at MaxLiveGrantsUser.
	rows, err := tx.Query(ctx, `
		SELECT id, client_kind FROM mcp_oauth_grants
		WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > $2
		ORDER BY COALESCE(last_used_at, created_at) DESC, id DESC
		OFFSET $3
		FOR UPDATE
	`, userID, now, MaxLiveGrantsUser-1)
	if err != nil {
		return nil, err
	}
	var evicted []EvictedGrant
	for rows.Next() {
		var eg EvictedGrant
		if err := rows.Scan(&eg.ID, &eg.ClientKind); err != nil {
			rows.Close()
			return nil, err
		}
		evicted = append(evicted, eg)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, eg := range evicted {
		if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_grants SET revoked_at = $1 WHERE id = $2`, now, eg.ID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_tokens SET revoked_at = $1 WHERE grant_id = $2 AND revoked_at IS NULL`, now, eg.ID); err != nil {
			return nil, err
		}
	}

	grantExp := now.Add(GrantMaxLifetime)
	refreshExp := now.Add(RefreshLifetime)
	if refreshExp.After(grantExp) {
		refreshExp = grantExp
	}
	accessExp := now.Add(s.accessTTL())

	var grantID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO mcp_oauth_grants
			(user_id, client_id, client_name, client_kind, redirect_host, resource, scope, created_at, last_used_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, $9)
		RETURNING id
	`, userID, clientID, clientName, clientKind, TargetDescription(storedRedir), storedRes, storedScope, now, grantExp).Scan(&grantID)
	if err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE mcp_oauth_codes SET used_at = $1, issued_grant_id = $2 WHERE code_hash = $3
	`, now, grantID, codeHash); err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE mcp_oauth_clients SET last_used_at = $1 WHERE client_id = $2
	`, now, clientID); err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO mcp_oauth_tokens (token_hash, kind, grant_id, user_id, client_id, resource, expires_at)
		VALUES ($1, 'access', $2, $3, $4, $5, $6),
		       ($7, 'refresh', $2, $3, $4, $5, $8)
	`, accessHash, grantID, userID, clientID, storedRes, accessExp, refreshHash, refreshExp); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &ExchangeResult{GrantID: grantID, ClientKind: clientKind, Scope: storedScope, Evicted: evicted}, nil
}

func (s *PGStore) RefreshToken(
	ctx context.Context, now time.Time,
	refreshHash, clientID, resource, newAccessHash string,
) (*ExchangeResult, error) {
	tx, err := s.DB.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	// Verify client_id exists (unknown client -> 401 invalid_client).
	var exists int
	err = tx.QueryRow(ctx, `SELECT 1 FROM mcp_oauth_clients WHERE client_id = $1`, clientID).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &TokenRejectError{Err: ErrInvalidClient, Reason: "unknown_client", ClientKind: "other"}
	}
	if err != nil {
		return nil, err
	}

	// Look up grant_id first without locking so we always lock mcp_oauth_grants
	// BEFORE mcp_oauth_tokens (matching revoke lock order to prevent deadlocks).
	var grantID int64
	err = tx.QueryRow(ctx, `
		SELECT grant_id FROM mcp_oauth_tokens
		WHERE token_hash = $1 AND kind = 'refresh'
	`, refreshHash).Scan(&grantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "token_unknown", ClientKind: "other"}
	}
	if err != nil {
		return nil, err
	}

	var (
		userID      int64
		clientKind  string
		grantScope  string
		grantExp    time.Time
		grantRevAt  *time.Time
	)
	err = tx.QueryRow(ctx, `
		SELECT user_id, client_kind, scope, expires_at, revoked_at
		FROM mcp_oauth_grants
		WHERE id = $1
		FOR UPDATE
	`, grantID).Scan(&userID, &clientKind, &grantScope, &grantExp, &grantRevAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "token_unknown", ClientKind: "other"}
	}
	if err != nil {
		return nil, err
	}

	var (
		tokClientID string
		tokResource string
		tokExp      time.Time
		tokRevAt    *time.Time
	)
	err = tx.QueryRow(ctx, `
		SELECT client_id, resource, expires_at, revoked_at
		FROM mcp_oauth_tokens
		WHERE token_hash = $1 AND kind = 'refresh'
		FOR UPDATE
	`, refreshHash).Scan(&tokClientID, &tokResource, &tokExp, &tokRevAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "token_unknown", GrantID: grantID, ClientKind: clientKind}
	}
	if err != nil {
		return nil, err
	}

	// Check client_id, resource, grant liveness, and token liveness before writing anything.
	if tokClientID != clientID {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "wrong_client", GrantID: grantID, ClientKind: clientKind}
	}
	if resource != "" && resource != tokResource {
		return nil, &TokenRejectError{Err: ErrInvalidTarget, Reason: "foreign_resource", GrantID: grantID, ClientKind: clientKind}
	}
	if grantRevAt != nil {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "grant_revoked", GrantID: grantID, ClientKind: clientKind}
	}
	if !grantExp.After(now) {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "grant_expired", GrantID: grantID, ClientKind: clientKind}
	}
	if tokRevAt != nil {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "token_revoked", GrantID: grantID, ClientKind: clientKind}
	}
	if !tokExp.After(now) {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "token_expired", GrantID: grantID, ClientKind: clientKind}
	}

	// SECURITY NOTE: OAuth 2.1 / MCP recommends rotating refresh tokens for
	// public clients without a client secret. We deliberately do NOT rotate the
	// refresh token on renewal here: this token reads public scripture texts
	// only (600 req/min, no writes, no account or private data), ends 90 days
	// after last use and at 1 year max, Sign out ends it at once, and today's
	// API keys are weaker (fixed values without an end). Keeping the refresh
	// token prevents a sleeping seat sharing a credentials file from signing out
	// an entire box. NOT to be copied to anything that writes or shows private data.
	accessExp := now.Add(s.accessTTL())
	if accessExp.After(grantExp) {
		accessExp = grantExp
	}
	refreshExp := now.Add(RefreshLifetime)
	if refreshExp.After(grantExp) {
		refreshExp = grantExp
	}

	// Slide the refresh token's 90-day idle expiry (never past grant's 1-year hard end).
	if _, err := tx.Exec(ctx, `
		UPDATE mcp_oauth_tokens SET expires_at = $1 WHERE token_hash = $2
	`, refreshExp, refreshHash); err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO mcp_oauth_tokens (token_hash, kind, grant_id, user_id, client_id, resource, expires_at)
		VALUES ($1, 'access', $2, $3, $4, $5, $6)
	`, newAccessHash, grantID, userID, clientID, tokResource, accessExp); err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_grants SET last_used_at = $1 WHERE id = $2`, now, grantID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_clients SET last_used_at = $1 WHERE client_id = $2`, now, clientID); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	// Best-effort cleanup of expired access tokens (immediately) and expired
	// refresh tokens (30 days past expiry) AFTER commit so a cleanup failure can
	// never spoil a renewal transaction and returning idle clients still log
	// token_expired with their real grant_id and client kind.
	if _, err := s.DB.Pool.Exec(ctx, `
		DELETE FROM mcp_oauth_tokens
		WHERE (kind = 'access' AND expires_at <= $1)
		   OR (kind = 'refresh' AND expires_at < $2)
	`, now, now.Add(-EndedGrantRetention)); err != nil {
		log.Printf("mcp_oauth post-refresh prune error: %v", err)
	}

	return &ExchangeResult{GrantID: grantID, ClientKind: clientKind, Scope: grantScope}, nil
}

func (s *PGStore) ValidateAccessToken(ctx context.Context, now time.Time, accessHash, expectedResource string) (*Grant, error) {
	var (
		g       Grant
		tokRes  string
		tokExp  time.Time
		tokRev  *time.Time
	)
	err := s.DB.Pool.QueryRow(ctx, `
		SELECT g.id, g.user_id, g.client_id, g.client_name, g.client_kind, g.redirect_host,
		       g.resource, g.scope, g.created_at, g.last_used_at, g.expires_at, g.revoked_at,
		       t.resource, t.expires_at, t.revoked_at
		FROM mcp_oauth_tokens t
		JOIN mcp_oauth_grants g ON g.id = t.grant_id
		WHERE t.token_hash = $1 AND t.kind = 'access'
	`, accessHash).Scan(
		&g.ID, &g.UserID, &g.ClientID, &g.ClientName, &g.ClientKind, &g.RedirectHost,
		&g.Resource, &g.Scope, &g.CreatedAt, &g.LastUsedAt, &g.ExpiresAt, &g.RevokedAt,
		&tokRes, &tokExp, &tokRev,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if tokRev != nil || g.RevokedAt != nil || !tokExp.After(now) || !g.ExpiresAt.After(now) {
		return nil, nil
	}
	if tokRes != expectedResource || g.Resource != expectedResource {
		return nil, nil
	}
	return &g, nil
}

func (s *PGStore) TouchGrantIfStale(g *Grant, now time.Time) {
	if g == nil || (g.LastUsedAt != nil && now.Sub(*g.LastUsedAt) < grantTouchInterval) {
		return
	}
	go func(grantID int64, clientID string, ts time.Time) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = s.DB.Pool.Exec(ctx, `UPDATE mcp_oauth_grants SET last_used_at = $1 WHERE id = $2`, ts, grantID)
		_, _ = s.DB.Pool.Exec(ctx, `UPDATE mcp_oauth_clients SET last_used_at = $1 WHERE client_id = $2`, ts, clientID)
	}(g.ID, g.ClientID, now)
}

func (s *PGStore) RevokeByToken(ctx context.Context, now time.Time, tokenHash, clientID string) (int64, string, bool, error) {
	tx, err := s.DB.Pool.Begin(ctx)
	if err != nil {
		return 0, "", false, err
	}
	defer tx.Rollback(ctx)

	var exists int
	err = tx.QueryRow(ctx, `SELECT 1 FROM mcp_oauth_clients WHERE client_id = $1`, clientID).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", false, ErrInvalidClient
	}
	if err != nil {
		return 0, "", false, err
	}

	// Look up grant_id without lock, then lock grant before tokens.
	var grantID int64
	var tokClient string
	err = tx.QueryRow(ctx, `
		SELECT grant_id, client_id FROM mcp_oauth_tokens WHERE token_hash = $1
	`, tokenHash).Scan(&grantID, &tokClient)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	if tokClient != clientID {
		return 0, "", false, nil
	}

	var kind string
	var revAt *time.Time
	err = tx.QueryRow(ctx, `
		SELECT client_kind, revoked_at FROM mcp_oauth_grants WHERE id = $1 FOR UPDATE
	`, grantID).Scan(&kind, &revAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	if revAt != nil {
		return grantID, kind, false, nil
	}

	if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_grants SET revoked_at = $1 WHERE id = $2`, now, grantID); err != nil {
		return 0, "", false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_tokens SET revoked_at = $1 WHERE grant_id = $2 AND revoked_at IS NULL`, now, grantID); err != nil {
		return 0, "", false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, "", false, err
	}
	return grantID, kind, true, nil
}

func (s *PGStore) ListGrantsByUser(ctx context.Context, userID int64) ([]*Grant, error) {
	rows, err := s.DB.Pool.Query(ctx, `
		SELECT id, user_id, client_id, client_name, client_kind, redirect_host,
		       resource, scope, created_at, last_used_at, expires_at, revoked_at
		FROM mcp_oauth_grants
		WHERE user_id = $1
		ORDER BY created_at DESC, id DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Grant
	for rows.Next() {
		var g Grant
		if err := rows.Scan(
			&g.ID, &g.UserID, &g.ClientID, &g.ClientName, &g.ClientKind, &g.RedirectHost,
			&g.Resource, &g.Scope, &g.CreatedAt, &g.LastUsedAt, &g.ExpiresAt, &g.RevokedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, &g)
	}
	return out, rows.Err()
}

func (s *PGStore) RevokeGrantByUser(ctx context.Context, now time.Time, grantID, userID int64) (string, bool, error) {
	tx, err := s.DB.Pool.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback(ctx)

	var kind string
	err = tx.QueryRow(ctx, `
		UPDATE mcp_oauth_grants SET revoked_at = $1
		WHERE id = $2 AND user_id = $3 AND revoked_at IS NULL
		RETURNING client_kind
	`, now, grantID, userID).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_tokens SET revoked_at = $1 WHERE grant_id = $2 AND revoked_at IS NULL`, now, grantID); err != nil {
		return "", false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", false, err
	}
	return kind, true, nil
}

func (s *PGStore) RevokeAllGrantsByUser(ctx context.Context, now time.Time, userID int64) (int64, error) {
	tx, err := s.DB.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `UPDATE mcp_oauth_grants SET revoked_at = $1 WHERE user_id = $2 AND revoked_at IS NULL`, now, userID)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE mcp_oauth_tokens SET revoked_at = $1 WHERE user_id = $2 AND revoked_at IS NULL`, now, userID); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ============================================================================
// MemStore — in-memory Store with identical semantics for fast unit tests
// ============================================================================

type memCode struct {
	AuthCode
	UsedAt        *time.Time
	IssuedGrantID int64
}

type memToken struct {
	Hash      string
	Kind      string
	GrantID   int64
	UserID    int64
	ClientID  string
	Resource  string
	ExpiresAt time.Time
	RevokedAt *time.Time
}

type MemStore struct {
	mu      sync.Mutex
	nextID  int64
	Clients map[string]*Client
	Grants  map[int64]*Grant
	Codes   map[string]*memCode
	Tokens  map[string]*memToken
	// ForceErr, when non-nil, causes store operations to fail (testing 503/500 fail-closed).
	ForceErr  error
	AccessTTL time.Duration
}

func NewMemStore() *MemStore {
	return &MemStore{
		Clients: map[string]*Client{},
		Grants:  map[int64]*Grant{},
		Codes:   map[string]*memCode{},
		Tokens:  map[string]*memToken{},
	}
}

func (m *MemStore) accessTTL() time.Duration {
	if m.AccessTTL > 0 {
		return m.AccessTTL
	}
	return AccessLifetime
}

func (m *MemStore) clientReferencedLocked(cid string) bool {
	for _, co := range m.Codes {
		if co.ClientID == cid {
			return true
		}
	}
	for _, g := range m.Grants {
		if g.ClientID == cid {
			return true
		}
	}
	return false
}

func (m *MemStore) RegisterClient(_ context.Context, now time.Time, c Client) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ForceErr != nil {
		return m.ForceErr
	}
	// 1. Prune expired codes.
	for h, co := range m.Codes {
		if co.ExpiresAt.Before(now.Add(-CodeRetention)) {
			delete(m.Codes, h)
		}
	}
	// 2. Prune expired access tokens immediately; retain expired refresh tokens
	// for EndedGrantRetention (30 days) matching PGStore.
	endedCutoff := now.Add(-EndedGrantRetention)
	for h, tok := range m.Tokens {
		if (tok.Kind == "access" && !tok.ExpiresAt.After(now)) ||
			(tok.Kind == "refresh" && tok.ExpiresAt.Before(endedCutoff)) {
			delete(m.Tokens, h)
		}
	}
	// 3. Prune ended grants > 30 days.
	for id, g := range m.Grants {
		if (g.RevokedAt != nil && g.RevokedAt.Before(endedCutoff)) || g.ExpiresAt.Before(endedCutoff) {
			for th, tok := range m.Tokens {
				if tok.GrantID == id {
					delete(m.Tokens, th)
				}
			}
			delete(m.Grants, id)
		}
	}
	// 4 & 5. Prune old unreferenced clients.
	for id, cl := range m.Clients {
		if m.clientReferencedLocked(id) {
			continue
		}
		if cl.LastUsedAt == nil && cl.CreatedAt.Before(now.Add(-UnusedClientTTL)) {
			delete(m.Clients, id)
		} else if cl.LastUsedAt != nil && cl.LastUsedAt.Before(now.Add(-ClientRetention)) {
			delete(m.Clients, id)
		}
	}
	// 6. Cap never-used unreferenced clients.
	var unused []*Client
	for _, cl := range m.Clients {
		if cl.LastUsedAt == nil && !m.clientReferencedLocked(cl.ClientID) {
			unused = append(unused, cl)
		}
	}
	if len(unused) >= MaxUnusedClients {
		sort.Slice(unused, func(i, j int) bool { return unused[i].CreatedAt.Before(unused[j].CreatedAt) })
		for i := 0; i <= len(unused)-MaxUnusedClients; i++ {
			delete(m.Clients, unused[i].ClientID)
		}
	}
	cp := c
	cp.CreatedAt = now
	m.Clients[c.ClientID] = &cp
	return nil
}

func (m *MemStore) GetClient(_ context.Context, clientID string) (*Client, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ForceErr != nil {
		return nil, m.ForceErr
	}
	c, ok := m.Clients[clientID]
	if !ok {
		return nil, nil
	}
	cp := *c
	return &cp, nil
}

func (m *MemStore) CreateAuthCode(_ context.Context, now time.Time, code AuthCode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ForceErr != nil {
		return m.ForceErr
	}
	for k, v := range m.Codes {
		if v.ExpiresAt.Before(now.Add(-CodeRetention)) {
			delete(m.Codes, k)
		}
	}
	m.Codes[code.CodeHash] = &memCode{AuthCode: code}
	return nil
}

func (m *MemStore) ExchangeAuthCode(
	_ context.Context, now time.Time,
	codeHash, clientID, redirectURI, resource, verifier, accessHash, refreshHash string,
) (*ExchangeResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ForceErr != nil {
		return nil, m.ForceErr
	}
	cl, ok := m.Clients[clientID]
	if !ok {
		return nil, &TokenRejectError{Err: ErrInvalidClient, Reason: "unknown_client", ClientKind: "other"}
	}
	mc, ok := m.Codes[codeHash]
	if !ok {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "code_unknown", ClientKind: "other"}
	}
	kind := ClientKindFromRedirect(mc.RedirectURI)
	if mc.ClientID != clientID {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "code_wrong_client", ClientKind: kind}
	}
	if mc.UsedAt != nil {
		if mc.IssuedGrantID > 0 {
			m.revokeGrantLocked(now, mc.IssuedGrantID)
		}
		return nil, &TokenRejectError{Err: ErrCodeReplay, Reason: "code_replay", GrantID: mc.IssuedGrantID, ClientKind: kind}
	}
	if !mc.ExpiresAt.After(now) {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "code_expired", ClientKind: kind}
	}
	if mc.RedirectURI != redirectURI {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "code_wrong_redirect", ClientKind: kind}
	}
	if resource != "" && resource != mc.Resource {
		return nil, &TokenRejectError{Err: ErrInvalidTarget, Reason: "foreign_resource", ClientKind: kind}
	}
	if !VerifyPKCES256(verifier, mc.CodeChallenge) {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "code_bad_verifier", ClientKind: kind}
	}

	// LRU eviction at MaxLiveGrantsUser.
	var live []*Grant
	for _, g := range m.Grants {
		if g.UserID == mc.UserID && g.RevokedAt == nil && g.ExpiresAt.After(now) {
			live = append(live, g)
		}
	}
	var evicted []EvictedGrant
	if len(live) >= MaxLiveGrantsUser {
		sort.Slice(live, func(i, j int) bool {
			ti, tj := live[i].CreatedAt, live[j].CreatedAt
			if live[i].LastUsedAt != nil {
				ti = *live[i].LastUsedAt
			}
			if live[j].LastUsedAt != nil {
				tj = *live[j].LastUsedAt
			}
			if ti.Equal(tj) {
				return live[i].ID < live[j].ID
			}
			return ti.Before(tj)
		})
		for i := 0; i <= len(live)-MaxLiveGrantsUser; i++ {
			m.revokeGrantLocked(now, live[i].ID)
			evicted = append(evicted, EvictedGrant{ID: live[i].ID, ClientKind: live[i].ClientKind})
		}
	}

	m.nextID++
	gid := m.nextID
	tNow := now
	gExp := now.Add(GrantMaxLifetime)
	rExp := now.Add(RefreshLifetime)
	if rExp.After(gExp) {
		rExp = gExp
	}
	m.Grants[gid] = &Grant{
		ID: gid, UserID: mc.UserID, ClientID: clientID, ClientName: cl.ClientName,
		ClientKind: kind, RedirectHost: TargetDescription(mc.RedirectURI),
		Resource: mc.Resource, Scope: mc.Scope, CreatedAt: now, LastUsedAt: &tNow, ExpiresAt: gExp,
	}
	cl.LastUsedAt = &tNow
	m.Tokens[accessHash] = &memToken{Hash: accessHash, Kind: "access", GrantID: gid, UserID: mc.UserID, ClientID: clientID, Resource: mc.Resource, ExpiresAt: now.Add(m.accessTTL())}
	m.Tokens[refreshHash] = &memToken{Hash: refreshHash, Kind: "refresh", GrantID: gid, UserID: mc.UserID, ClientID: clientID, Resource: mc.Resource, ExpiresAt: rExp}
	mc.UsedAt = &tNow
	mc.IssuedGrantID = gid
	return &ExchangeResult{GrantID: gid, ClientKind: kind, Scope: mc.Scope, Evicted: evicted}, nil
}

func (m *MemStore) RefreshToken(
	_ context.Context, now time.Time,
	refreshHash, clientID, resource, newAccessHash string,
) (*ExchangeResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ForceErr != nil {
		return nil, m.ForceErr
	}
	cl, ok := m.Clients[clientID]
	if !ok {
		return nil, &TokenRejectError{Err: ErrInvalidClient, Reason: "unknown_client", ClientKind: "other"}
	}
	mt, ok := m.Tokens[refreshHash]
	if !ok || mt.Kind != "refresh" {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "token_unknown", ClientKind: "other"}
	}
	g, ok := m.Grants[mt.GrantID]
	if !ok {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "token_unknown", ClientKind: "other"}
	}
	if mt.ClientID != clientID {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "wrong_client", GrantID: g.ID, ClientKind: g.ClientKind}
	}
	if resource != "" && resource != mt.Resource {
		return nil, &TokenRejectError{Err: ErrInvalidTarget, Reason: "foreign_resource", GrantID: g.ID, ClientKind: g.ClientKind}
	}
	if g.RevokedAt != nil {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "grant_revoked", GrantID: g.ID, ClientKind: g.ClientKind}
	}
	if !g.ExpiresAt.After(now) {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "grant_expired", GrantID: g.ID, ClientKind: g.ClientKind}
	}
	if mt.RevokedAt != nil {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "token_revoked", GrantID: g.ID, ClientKind: g.ClientKind}
	}
	if !mt.ExpiresAt.After(now) {
		return nil, &TokenRejectError{Err: ErrInvalidGrant, Reason: "token_expired", GrantID: g.ID, ClientKind: g.ClientKind}
	}

	tNow := now
	aExp := now.Add(m.accessTTL())
	if aExp.After(g.ExpiresAt) {
		aExp = g.ExpiresAt
	}
	rExp := now.Add(RefreshLifetime)
	if rExp.After(g.ExpiresAt) {
		rExp = g.ExpiresAt
	}
	mt.ExpiresAt = rExp
	m.Tokens[newAccessHash] = &memToken{Hash: newAccessHash, Kind: "access", GrantID: g.ID, UserID: g.UserID, ClientID: clientID, Resource: mt.Resource, ExpiresAt: aExp}
	g.LastUsedAt = &tNow
	cl.LastUsedAt = &tNow
	return &ExchangeResult{GrantID: g.ID, ClientKind: g.ClientKind, Scope: g.Scope}, nil
}

func (m *MemStore) ValidateAccessToken(_ context.Context, now time.Time, accessHash, expectedResource string) (*Grant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ForceErr != nil {
		return nil, m.ForceErr
	}
	mt, ok := m.Tokens[accessHash]
	if !ok || mt.Kind != "access" || mt.RevokedAt != nil || !mt.ExpiresAt.After(now) || mt.Resource != expectedResource {
		return nil, nil
	}
	g, ok := m.Grants[mt.GrantID]
	if !ok || g.RevokedAt != nil || !g.ExpiresAt.After(now) || g.Resource != expectedResource {
		return nil, nil
	}
	cp := *g
	return &cp, nil
}

func (m *MemStore) TouchGrantIfStale(g *Grant, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g == nil {
		return
	}
	if stored, ok := m.Grants[g.ID]; ok {
		if stored.LastUsedAt == nil || now.Sub(*stored.LastUsedAt) >= grantTouchInterval {
			tNow := now
			stored.LastUsedAt = &tNow
			if cl, ok := m.Clients[stored.ClientID]; ok {
				cl.LastUsedAt = &tNow
			}
		}
	}
}

func (m *MemStore) revokeGrantLocked(now time.Time, grantID int64) {
	tNow := now
	if g, ok := m.Grants[grantID]; ok && g.RevokedAt == nil {
		g.RevokedAt = &tNow
	}
	for _, mt := range m.Tokens {
		if mt.GrantID == grantID && mt.RevokedAt == nil {
			mt.RevokedAt = &tNow
		}
	}
}

func (m *MemStore) RevokeByToken(_ context.Context, now time.Time, tokenHash, clientID string) (int64, string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ForceErr != nil {
		return 0, "", false, m.ForceErr
	}
	if _, ok := m.Clients[clientID]; !ok {
		return 0, "", false, ErrInvalidClient
	}
	mt, ok := m.Tokens[tokenHash]
	if !ok || mt.ClientID != clientID {
		return 0, "", false, nil
	}
	g, ok := m.Grants[mt.GrantID]
	if !ok || g.RevokedAt != nil {
		return 0, "", false, nil
	}
	m.revokeGrantLocked(now, g.ID)
	return g.ID, g.ClientKind, true, nil
}

func (m *MemStore) ListGrantsByUser(_ context.Context, userID int64) ([]*Grant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ForceErr != nil {
		return nil, m.ForceErr
	}
	var out []*Grant
	for _, g := range m.Grants {
		if g.UserID == userID {
			cp := *g
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID > out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

func (m *MemStore) RevokeGrantByUser(_ context.Context, now time.Time, grantID, userID int64) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ForceErr != nil {
		return "", false, m.ForceErr
	}
	g, ok := m.Grants[grantID]
	if !ok || g.UserID != userID || g.RevokedAt != nil {
		return "", false, nil
	}
	m.revokeGrantLocked(now, grantID)
	return g.ClientKind, true, nil
}

func (m *MemStore) RevokeAllGrantsByUser(_ context.Context, now time.Time, userID int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ForceErr != nil {
		return 0, m.ForceErr
	}
	var n int64
	for _, g := range m.Grants {
		if g.UserID == userID && g.RevokedAt == nil {
			m.revokeGrantLocked(now, g.ID)
			n++
		}
	}
	return n, nil
}
