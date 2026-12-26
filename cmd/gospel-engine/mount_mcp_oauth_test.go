package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cpuchip/gospel-engine/internal/db"
	"github.com/cpuchip/gospel-engine/internal/mcpoauth"
	"github.com/cpuchip/gospel-engine/internal/ratelimit"
	"github.com/cpuchip/gospel-engine/internal/signin"
)

type stubOAuthGate struct {
	enabled  bool
	metaURL  string
	grants   map[string]*mcpoauth.Grant
	err      error
	limiter  *ratelimit.Limiter
	rateLim  int
}

func (g *stubOAuthGate) Enabled() bool               { return g.enabled }
func (g *stubOAuthGate) ResourceMetadataURL() string { return g.metaURL }
func (g *stubOAuthGate) ValidateAccessToken(_ context.Context, raw string) (*mcpoauth.Grant, error) {
	if g.err != nil {
		return nil, g.err
	}
	return g.grants[raw], nil
}
func (g *stubOAuthGate) SpendGrant(w http.ResponseWriter, grantID int64) bool {
	if g.limiter == nil {
		return true
	}
	lim := g.rateLim
	if lim <= 0 {
		lim = mcpoauth.GrantRateLimit
	}
	ok, _ := g.limiter.Allow(grantID, lim)
	if !ok {
		w.Header().Set("Retry-After", "1")
	}
	return ok
}

func TestMountMCPWithOAuthDisabledMatchesLegacy(t *testing.T) {
	api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("api")) })
	mcp := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("mcp")) })
	at := "mcp_at_" + strings.Repeat("a", 64)
	gate := &stubOAuthGate{
		enabled: false,
		metaURL: "https://engine.example/.well-known/oauth-protected-resource/mcp",
		grants:  map[string]*mcpoauth.Grant{at: {ID: 7}},
	}
	h := mountMCPWithOAuth(api, mcp, "legacy-secret", nil, gate, nil)

	// Unauthenticated /mcp gets plain 401 without WWW-Authenticate.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("disabled unauth: status=%d www-auth=%q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	// OAuth bearer token is rejected when disabled.
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+at)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("disabled bearer mcp_at_: status=%d www-auth=%q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	// Legacy key still works.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp?key=legacy-secret", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "mcp" {
		t.Fatalf("disabled legacy key: status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestMountMCPWithOAuthEnabledChallengesAndTokens(t *testing.T) {
	api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("api")) })
	mcp := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("mcp")) })
	goodAT := "mcp_at_" + strings.Repeat("b", 64)
	badAT := "mcp_at_" + strings.Repeat("c", 64)
	goodKey := "stdy_" + strings.Repeat("1", 64)
	badKey := "stdy_" + strings.Repeat("2", 64)

	valKey := func(_ context.Context, raw string) (*db.APIToken, error) {
		if raw == goodKey {
			return &db.APIToken{ID: 1, RateLimit: 600}, nil
		}
		return nil, nil
	}
	gate := &stubOAuthGate{
		enabled: true,
		metaURL: "https://engine.example/.well-known/oauth-protected-resource/mcp",
		grants:  map[string]*mcpoauth.Grant{goodAT: {ID: 42}},
		limiter: ratelimit.New(),
		rateLim: 2,
	}
	h := mountMCPWithOAuth(api, mcp, "legacy-secret", valKey, gate, ratelimit.New())

	// 1. Unauthenticated /mcp returns 401 with WWW-Authenticate and Cache-Control: no-store.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	wantChallenge := `Bearer resource_metadata="https://engine.example/.well-known/oauth-protected-resource/mcp"`
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != wantChallenge || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unauth: code=%d www=%q cc=%q", rec.Code, rec.Header().Get("WWW-Authenticate"), rec.Header().Get("Cache-Control"))
	}

	// 2. Invalid or expired Bearer mcp_at_ returns 401 with invalid_token and Cache-Control: no-store.
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+badAT)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	wantInvalid := `Bearer error="invalid_token", resource_metadata="https://engine.example/.well-known/oauth-protected-resource/mcp"`
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != wantInvalid || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("bad mcp_at_: code=%d www=%q cc=%q", rec.Code, rec.Header().Get("WWW-Authenticate"), rec.Header().Get("Cache-Control"))
	}

	// 3. OAuth access token in ?key= is always rejected without WWW-Authenticate.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp?key="+goodAT, nil))
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("?key=mcp_at_: code=%d www=%q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	// 4. Bad ?key= and bad Bearer stdy_ return plain 401 without WWW-Authenticate.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp?key="+badKey, nil))
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("bad ?key=: code=%d www=%q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+badKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("bad Bearer stdy_: code=%d www=%q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}

	// 5. Existing ?key= and Bearer stdy_ still work while MCP_OAUTH is on.
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/mcp?key="+goodKey, nil),
		httptest.NewRequest(http.MethodPost, "/mcp?key=legacy-secret", nil),
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK || rec.Body.String() != "mcp" {
			t.Fatalf("existing key %s: code=%d", r.URL, rec.Code)
		}
	}

	// 6. Valid Bearer mcp_at_ passes and respects grant rate limit (2 allowed, 3rd -> 429).
	for i := 0; i < 2; i++ {
		req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+goodAT)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "mcp" {
			t.Fatalf("valid mcp_at_ #%d: code=%d", i+1, rec.Code)
		}
	}
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+goodAT)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("rate-limited mcp_at_: code=%d retry-after=%q", rec.Code, rec.Header().Get("Retry-After"))
	}

	// 7. Store failure returns 500 fail-closed.
	gate.err = errors.New("db unreachable")
	req = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+goodAT)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("store error: code=%d, want 500", rec.Code)
	}
}

func TestFormatOAuthGrantsLastUsedAndStatus(t *testing.T) {
	store := mcpoauth.NewMemStore()
	now := time.Date(2026, 12, 26, 15, 0, 0, 0, time.UTC)
	usedAt := time.Date(2026, 12, 26, 14, 32, 0, 0, time.UTC)
	revAt := now.Add(-time.Hour)
	idleUsed := now.Add(-91 * 24 * time.Hour)
	nearHardCapUsed := now.Add(-1 * 24 * time.Hour)

	// 1. Active recent grant: nearer expiry is last_used + 90d (not 1-year hard cap).
	store.Grants[1] = &mcpoauth.Grant{
		ID:           1,
		UserID:       9,
		ClientName:   "Codex",
		RedirectHost: "a program on this computer (127.0.0.1)",
		CreatedAt:    now.Add(-24 * time.Hour),
		LastUsedAt:   &usedAt,
		ExpiresAt:    now.Add(364 * 24 * time.Hour),
	}
	// 2. Revoked grant -> "signed out".
	store.Grants[2] = &mcpoauth.Grant{
		ID:           2,
		UserID:       9,
		ClientName:   "Old App",
		RedirectHost: "claude.ai",
		CreatedAt:    now.Add(-48 * time.Hour),
		ExpiresAt:    now.Add(363 * 24 * time.Hour),
		RevokedAt:    &revAt,
	}
	// 3. Active grant near 1-year hard cap (30 days left): nearer expiry is hard cap, not +90d.
	store.Grants[3] = &mcpoauth.Grant{
		ID:           3,
		UserID:       9,
		ClientName:   "Year Cap App",
		RedirectHost: "claude.ai",
		CreatedAt:    now.Add(-335 * 24 * time.Hour),
		LastUsedAt:   &nearHardCapUsed,
		ExpiresAt:    now.Add(30 * 24 * time.Hour),
	}
	// 4. Grant idle 91 days (hard cap still 274 days away) -> "expired" with the day-90 date.
	store.Grants[4] = &mcpoauth.Grant{
		ID:           4,
		UserID:       9,
		ClientName:   "Idle App",
		RedirectHost: "a program on this computer (127.0.0.1)",
		CreatedAt:    now.Add(-95 * 24 * time.Hour),
		LastUsedAt:   &idleUsed,
		ExpiresAt:    now.Add(270 * 24 * time.Hour),
	}
	// 5. Never-used grant created 91 days ago -> "expired" with created + 90d.
	store.Grants[5] = &mcpoauth.Grant{
		ID:           5,
		UserID:       9,
		ClientName:   "Never Used Idle",
		RedirectHost: "a program on this computer (127.0.0.1)",
		CreatedAt:    now.Add(-91 * 24 * time.Hour),
		ExpiresAt:    now.Add(274 * 24 * time.Hour),
	}

	h := &mcpoauth.Handler{Store: store, Now: func() time.Time { return now }}
	rows, err := formatOAuthGrants(context.Background(), h, 9)
	if err != nil || len(rows) != 5 {
		t.Fatalf("formatOAuthGrants: %v %+v", err, rows)
	}
	byID := map[int64]signin.OAuthGrantRow{}
	for _, rw := range rows {
		byID[rw.ID] = rw
	}
	if r := byID[1]; r.LastUsed != "2026-12-26 14:32 UTC" || r.Status != "live" || !r.Live || r.Expires != usedAt.Add(mcpoauth.RefreshLifetime).UTC().Format("2006-01-02") {
		t.Fatalf("live grant row unexpected: %+v", r)
	}
	if r := byID[2]; r.Status != "signed out" || r.Live {
		t.Fatalf("revoked grant row unexpected: %+v", r)
	}
	if r := byID[3]; r.Status != "live" || !r.Live || r.Expires != now.Add(30*24*time.Hour).UTC().Format("2006-01-02") {
		t.Fatalf("near-hard-cap grant row unexpected: %+v", r)
	}
	if r := byID[4]; r.Status != "expired" || r.Live || r.Expires != idleUsed.Add(mcpoauth.RefreshLifetime).UTC().Format("2006-01-02") {
		t.Fatalf("idle-91d grant row unexpected: %+v", r)
	}
	if r := byID[5]; r.Status != "expired" || r.Live || r.Expires != now.Add(-1*24*time.Hour).UTC().Format("2006-01-02") {
		t.Fatalf("never-used idle-91d grant row unexpected: %+v", r)
	}
}
