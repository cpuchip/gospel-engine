package mcpoauth_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cpuchip/gospel-engine/internal/db"
	"github.com/cpuchip/gospel-engine/internal/mcpoauth"
	"github.com/cpuchip/gospel-engine/internal/signin"
	"github.com/cpuchip/gospel-engine/internal/testdb"
)

type signinAdapter struct{ h *signin.Handler }

func (a signinAdapter) Enabled() bool                                  { return a.h.Enabled() }
func (a signinAdapter) CookieName(name string) string                  { return a.h.CookieName(name) }
func (a signinAdapter) SetCookie(w http.ResponseWriter, n, v string, m int) { a.h.SetCookie(w, n, v, m) }
func (a signinAdapter) CurrentSessionInfo(ctx context.Context, r *http.Request) *mcpoauth.SessionInfo {
	u := a.h.CurrentUser(ctx, r)
	if u == nil {
		return nil
	}
	return &mcpoauth.SessionInfo{UserID: u.UserID, Sub: u.Sub, Email: u.Email, CSRF: u.CSRF}
}

func fakeGoogleServer(t *testing.T, sub, email string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "at-" + sub})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": sub, "email": email, "email_verified": true})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestPGStoreAndKeysUIIntegration exercises PGStore, Google sign-in resume,
// consent, sliding 90-day refresh and 1-year hard cap, /keys listing and error
// handling, and DeleteOwnerAccount preserving mcp_oauth_clients.last_used_at.
func TestPGStoreAndKeysUIIntegration(t *testing.T) {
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

	gSrv := fakeGoogleServer(t, "sub-oauth-1", "oauth-user@example.org")
	now := time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	sh := signin.New(database, signin.Config{
		ClientID:     "gid",
		ClientSecret: "gsecret",
		CookieSecure: false,
		Contact:      "privacy@example.org",
	})
	sh.AuthURL = gSrv.URL + "/auth"
	sh.TokenURL = gSrv.URL + "/token"
	sh.UserInfoURL = gSrv.URL + "/userinfo"

	pgStore := mcpoauth.NewPGStore(database)
	oh := mcpoauth.New(mcpoauth.Config{Enabled: true}, pgStore, signinAdapter{sh})
	oh.Now = clock
	sh.PostLoginTarget = oh.PostLoginTarget
	var forceListErr error
	sh.ListOAuthGrants = func(ctx context.Context, userID int64) ([]signin.OAuthGrantRow, error) {
		if forceListErr != nil {
			return nil, forceListErr
		}
		gs, err := oh.Store.ListGrantsByUser(ctx, userID)
		if err != nil {
			return nil, err
		}
		var rows []signin.OAuthGrantRow
		for _, g := range gs {
			rw := signin.OAuthGrantRow{
				ID: g.ID, Name: g.ClientName, Target: g.RedirectHost,
				Created: g.CreatedAt.UTC().Format("2006-01-02"), LastUsed: "never",
				Expires: g.ExpiresAt.UTC().Format("2006-01-02"), Status: "live", Live: g.RevokedAt == nil,
			}
			if g.LastUsedAt != nil {
				rw.LastUsed = g.LastUsedAt.UTC().Format("2006-01-02 15:04 UTC")
			}
			if g.RevokedAt != nil {
				rw.Status = "signed out"
			}
			rows = append(rows, rw)
		}
		return rows, nil
	}

	r := chi.NewRouter()
	sh.Mount(r)
	oh.Mount(r)
	site := httptest.NewServer(r)
	defer site.Close()

	sh.Cfg.RedirectURL = site.URL + "/auth/google/callback"
	oh.Cfg.PublicBaseURL = site.URL

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if strings.HasPrefix(req.URL.String(), gSrv.URL) || strings.HasPrefix(req.URL.String(), "http://127.0.0.1:49999/") {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}

	// 1. Register client via DCR.
	regBody, _ := json.Marshal(map[string]any{
		"client_name":   "Codex Test",
		"redirect_uris": []string{"http://127.0.0.1:41111/callback/mcp"},
	})
	resp, err := http.Post(site.URL+"/oauth/register", "application/json", bytes.NewReader(regBody))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("register: err=%v status=%v", err, resp)
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&regResp)
	resp.Body.Close()

	// 2. Start /oauth/authorize while signed out -> redirects to Google -> callback resumes at consent page.
	verifier := strings.Repeat("v", 50)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	redir := "http://127.0.0.1:49999/callback/mcp"

	authQ := url.Values{
		"response_type":         {"code"},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {redir},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"state":                 {"st-pg"},
	}
	resp, err = browser.Get(site.URL + "/oauth/authorize?" + authQ.Encode())
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize -> google: err=%v status=%v", err, resp)
	}
	gLoc, _ := url.Parse(resp.Header.Get("Location"))
	resp.Body.Close()

	// Complete Google callback; browser automatically follows 302 to /oauth/authorize consent screen.
	resp, err = browser.Get(site.URL + "/auth/google/callback?" + url.Values{"state": {gLoc.Query().Get("state")}, "code": {"good"}}.Encode())
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("callback -> consent: err=%v status=%v", err, resp)
	}
	htmlBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	html := string(htmlBytes)
	if !strings.Contains(html, "Codex Test") || !strings.Contains(html, "The app calls itself") {
		t.Fatalf("consent screen unexpected: %s", html)
	}

	csrfRe := regexp.MustCompile(`name="csrf" value="([^"]+)"`)
	sigRe := regexp.MustCompile(`name="req_sig" value="([^"]+)"`)
	csrf := csrfRe.FindStringSubmatch(html)[1]
	reqSig := sigRe.FindStringSubmatch(html)[1]

	// 3. Approve consent -> 302 to loopback with code + iss.
	resp, err = browser.PostForm(site.URL+"/oauth/authorize", url.Values{"csrf": {csrf}, "req_sig": {reqSig}, "decision": {"allow"}})
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Fatalf("approve: err=%v status=%v", err, resp)
	}
	cbLoc, _ := url.Parse(resp.Header.Get("Location"))
	resp.Body.Close()
	code := cbLoc.Query().Get("code")
	if code == "" || cbLoc.Query().Get("iss") != site.URL {
		t.Fatalf("callback url missing code/iss: %s", cbLoc)
	}

	// 4. Exchange code for tokens in Postgres.
	tokResp, err := http.PostForm(site.URL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {regResp.ClientID},
		"code":          {code},
		"redirect_uri":  {redir},
		"code_verifier": {verifier},
	})
	if err != nil || tokResp.StatusCode != http.StatusOK {
		t.Fatalf("token exchange: err=%v status=%v", err, tokResp)
	}
	var tokData map[string]any
	_ = json.NewDecoder(tokResp.Body).Decode(&tokData)
	tokResp.Body.Close()
	at := tokData["access_token"].(string)
	rt0 := tokData["refresh_token"].(string)

	// Access token validates against PGStore.
	if g, err := oh.ValidateAccessToken(ctx, at); err != nil || g == nil {
		t.Fatalf("PGStore ValidateAccessToken: g=%v err=%v", g, err)
	}

	// 5. Non-rotating renewal sliding 90-day window on real Postgres:
	// day 80 succeeds (same refresh_token echoed), day 160 succeeds, 91 days idle fails,
	// and a second grant used up to day 365 fails on day 366.
	now = now.Add(80 * 24 * time.Hour)
	rotResp, err := http.PostForm(site.URL+"/oauth/token", url.Values{
		"grant_type": {"refresh_token"}, "client_id": {regResp.ClientID}, "refresh_token": {rt0},
	})
	if err != nil || rotResp.StatusCode != http.StatusOK {
		t.Fatalf("day 80 renewal: err=%v status=%v", err, rotResp)
	}
	var rotData map[string]any
	_ = json.NewDecoder(rotResp.Body).Decode(&rotData)
	rotResp.Body.Close()
	if rotData["refresh_token"] != rt0 {
		t.Fatalf("day 80 renewal did not echo same refresh_token")
	}

	now = now.Add(80 * 24 * time.Hour) // day 160
	rot2, err := http.PostForm(site.URL+"/oauth/token", url.Values{
		"grant_type": {"refresh_token"}, "client_id": {regResp.ClientID}, "refresh_token": {rt0},
	})
	if err != nil || rot2.StatusCode != http.StatusOK {
		t.Fatalf("day 160 renewal: err=%v status=%v", err, rot2)
	}
	rot2.Body.Close()

	// 91 days without renewal -> 400 invalid_grant.
	now = now.Add(91 * 24 * time.Hour) // day 251
	idleResp, err := http.PostForm(site.URL+"/oauth/token", url.Values{
		"grant_type": {"refresh_token"}, "client_id": {regResp.ClientID}, "refresh_token": {rt0},
	})
	if err != nil || idleResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("91 days idle renewal: err=%v status=%v", err, idleResp)
	}
	idleResp.Body.Close()

	// Hard 1-year cap on real Postgres: a fresh grant renewed every 60 days fails on day 366.
	now = time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)
	resp, err = browser.Get(site.URL + "/oauth/authorize?" + authQ.Encode())
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("second authorize: err=%v status=%v", err, resp)
	}
	h2Bytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	reqSig2 := sigRe.FindStringSubmatch(string(h2Bytes))[1]
	resp, err = browser.PostForm(site.URL+"/oauth/authorize", url.Values{"csrf": {csrf}, "req_sig": {reqSig2}, "decision": {"allow"}})
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Fatalf("second approve: err=%v status=%v", err, resp)
	}
	cb2, _ := url.Parse(resp.Header.Get("Location"))
	resp.Body.Close()
	tok2Resp, err := http.PostForm(site.URL+"/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "client_id": {regResp.ClientID},
		"code": {cb2.Query().Get("code")}, "redirect_uri": {redir}, "code_verifier": {verifier},
	})
	if err != nil || tok2Resp.StatusCode != http.StatusOK {
		t.Fatalf("second token exchange: err=%v status=%v", err, tok2Resp)
	}
	var tok2Data map[string]any
	_ = json.NewDecoder(tok2Resp.Body).Decode(&tok2Data)
	tok2Resp.Body.Close()
	rtCap := tok2Data["refresh_token"].(string)
	for _, step := range []int{60, 60, 60, 60, 60, 60, 4} { // up to day 364
		now = now.Add(time.Duration(step) * 24 * time.Hour)
		rCap, err := http.PostForm(site.URL+"/oauth/token", url.Values{
			"grant_type": {"refresh_token"}, "client_id": {regResp.ClientID}, "refresh_token": {rtCap},
		})
		if err != nil || rCap.StatusCode != http.StatusOK {
			t.Fatalf("daily-used renewal failed before day 365: err=%v status=%v", err, rCap)
		}
		rCap.Body.Close()
	}
	now = now.Add(2 * 24 * time.Hour) // day 366
	r366, err := http.PostForm(site.URL+"/oauth/token", url.Values{
		"grant_type": {"refresh_token"}, "client_id": {regResp.ClientID}, "refresh_token": {rtCap},
	})
	if err != nil || r366.StatusCode != http.StatusBadRequest {
		t.Fatalf("day 366 renewal must fail 400: err=%v status=%v", err, r366)
	}
	r366.Body.Close()

	// Visit /keys and verify "Signed-in apps" and "Last used" render cleanly.
	keysResp, err := browser.Get(site.URL + "/keys")
	if err != nil || keysResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /keys: err=%v status=%v", err, keysResp)
	}
	keysBytes, _ := io.ReadAll(keysResp.Body)
	keysResp.Body.Close()
	keysHTML := string(keysBytes)
	if !strings.Contains(keysHTML, "Signed-in apps") || !strings.Contains(keysHTML, "Codex Test") {
		t.Fatalf("/keys missing Signed-in apps:\n%s", keysHTML)
	}

	// When ListOAuthGrants fails, /keys still displays the "Signed-in apps" section with an error message.
	forceListErr = io.ErrUnexpectedEOF
	keysErrResp, err := browser.Get(site.URL + "/keys")
	forceListErr = nil
	if err != nil || keysErrResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /keys with list error: err=%v status=%v", err, keysErrResp)
	}
	keysErrBytes, _ := io.ReadAll(keysErrResp.Body)
	keysErrResp.Body.Close()
	if !strings.Contains(string(keysErrBytes), "Signed-in apps") || !strings.Contains(string(keysErrBytes), "could not be read just now") {
		t.Fatalf("/keys hid Signed-in apps on read error:\n%s", string(keysErrBytes))
	}

	// 6. Delete account -> grants & tokens cascade away, while mcp_oauth_clients.last_used_at stays set.
	delResp, err := browser.PostForm(site.URL+"/account/delete", url.Values{"csrf": {csrf}, "confirm": {"delete"}})
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("delete account: err=%v status=%v", err, delResp)
	}
	delResp.Body.Close()

	var grantCount, tokenCount int
	_ = database.Pool.QueryRow(ctx, `SELECT count(*) FROM mcp_oauth_grants`).Scan(&grantCount)
	_ = database.Pool.QueryRow(ctx, `SELECT count(*) FROM mcp_oauth_tokens`).Scan(&tokenCount)
	if grantCount != 0 || tokenCount != 0 {
		t.Fatalf("expected cascade delete of grants/tokens, got grants=%d tokens=%d", grantCount, tokenCount)
	}
	var lastUsed *time.Time
	if err := database.Pool.QueryRow(ctx, `SELECT last_used_at FROM mcp_oauth_clients WHERE client_id = $1`, regResp.ClientID).Scan(&lastUsed); err != nil {
		t.Fatalf("query client last_used_at: %v", err)
	}
	if lastUsed == nil {
		t.Fatal("mcp_oauth_clients.last_used_at must remain set after user account deletion")
	}
}

// TestRegisterClientCleanupWithOldCodesAndGrants verifies that new dynamic
// client registrations succeed 25 hours after an unfetched authorization code
// and 366 days after a revoked grant.
func TestRegisterClientCleanupWithOldCodesAndGrants(t *testing.T) {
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
	if err := database.Pool.QueryRow(ctx, `INSERT INTO users (google_sub, email) VALUES ('sub-fk', 'fk@example.org') RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}

	store := mcpoauth.NewPGStore(database)
	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	// (a) Register client A, issue an auth code (user clicked Allow), never exchange it;
	// 25 hours later a new registration must succeed.
	if err := store.RegisterClient(ctx, t0, mcpoauth.Client{
		ClientID:     "mcp_c_unfetched",
		ClientName:   "Unfetched App",
		RedirectURIs: []string{"http://127.0.0.1:41001/callback"},
		CreatedAt:    t0,
	}); err != nil {
		t.Fatalf("register unfetched client: %v", err)
	}
	if err := store.CreateAuthCode(ctx, t0, mcpoauth.AuthCode{
		CodeHash:      mcpoauth.HashSecret(strings.Repeat("a", 64)),
		UserID:        userID,
		ClientID:      "mcp_c_unfetched",
		RedirectURI:   "http://127.0.0.1:41001/callback",
		CodeChallenge: strings.Repeat("A", 43),
		Resource:      "https://engine.example/mcp",
		Scope:         mcpoauth.ScopeRead,
		ExpiresAt:     t0.Add(mcpoauth.CodeLifetime),
	}); err != nil {
		t.Fatalf("create unfetched code: %v", err)
	}
	t25h := t0.Add(25 * time.Hour)
	if err := store.RegisterClient(ctx, t25h, mcpoauth.Client{
		ClientID:     "mcp_c_after_25h",
		ClientName:   "Next App",
		RedirectURIs: []string{"http://127.0.0.1:41002/callback"},
		CreatedAt:    t25h,
	}); err != nil {
		t.Fatalf("RegisterClient 25h after unfetched auth code failed: %v", err)
	}

	// (b) Register client B, create a grant and revoke it; 366 days later a new
	// registration must succeed.
	if err := store.RegisterClient(ctx, t25h, mcpoauth.Client{
		ClientID:     "mcp_c_ended_grant",
		ClientName:   "Ended App",
		RedirectURIs: []string{"http://127.0.0.1:41003/callback"},
		CreatedAt:    t25h,
	}); err != nil {
		t.Fatalf("register ended-grant client: %v", err)
	}
	if _, err := database.Pool.Exec(ctx, `UPDATE mcp_oauth_clients SET last_used_at = $1 WHERE client_id = 'mcp_c_ended_grant'`, t25h); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Pool.Exec(ctx, `
		INSERT INTO mcp_oauth_grants (user_id, client_id, client_name, client_kind, redirect_host, resource, scope, created_at, last_used_at, expires_at, revoked_at)
		VALUES ($1, 'mcp_c_ended_grant', 'Ended App', 'codex', 'a program on this computer (127.0.0.1)', 'https://engine.example/mcp', 'mcp:read', $2, $2, $3, $4)
	`, userID, t25h, t25h.Add(365*24*time.Hour), t25h.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	t366d := t25h.Add(366 * 24 * time.Hour)
	if err := store.RegisterClient(ctx, t366d, mcpoauth.Client{
		ClientID:     "mcp_c_after_366d",
		ClientName:   "Year Later App",
		RedirectURIs: []string{"http://127.0.0.1:41004/callback"},
		CreatedAt:    t366d,
	}); err != nil {
		t.Fatalf("RegisterClient 366d after ended grant failed: %v", err)
	}
}

// TestIdleGrantLogsTokenExpiredAfterPeerRenewal verifies that pruning expired
// access tokens on another grant's renewal or registration retains expired
// refresh tokens for 30 days, so an idle client returning on day 91 logs
// reason=token_expired with its real grant_id and client kind.
func TestIdleGrantLogsTokenExpiredAfterPeerRenewal(t *testing.T) {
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
	if err := database.Pool.QueryRow(ctx, `INSERT INTO users (google_sub, email) VALUES ('sub-idle', 'idle@example.org') RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	pgStore := mcpoauth.NewPGStore(database)
	sh := signin.New(database, signin.Config{ClientID: "gid", ClientSecret: "gsecret", RedirectURL: "http://example/cb"})
	oh := mcpoauth.New(mcpoauth.Config{Enabled: true, PublicBaseURL: "https://engine.example"}, pgStore, signinAdapter{sh})
	oh.Now = func() time.Time { return now }
	var logs []string
	oh.Logf = func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}

	r := chi.NewRouter()
	oh.Mount(r)

	redir := "http://127.0.0.1:41200/callback"
	cid := "mcp_c_idle_test"
	if err := pgStore.RegisterClient(ctx, now, mcpoauth.Client{
		ClientID: cid, ClientName: "Codex", RedirectURIs: []string{redir}, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	issueGrant := func(tag string) (grantID int64, rt string) {
		t.Helper()
		verifier := strings.Repeat(tag, 50)
		sum := sha256.Sum256([]byte(verifier))
		challenge := base64.RawURLEncoding.EncodeToString(sum[:])
		rawCode := strings.Repeat(tag, 64)
		if err := pgStore.CreateAuthCode(ctx, now, mcpoauth.AuthCode{
			CodeHash: mcpoauth.HashSecret(rawCode), UserID: userID, ClientID: cid,
			RedirectURI: redir, CodeChallenge: challenge, Resource: oh.ResourceURL(),
			Scope: mcpoauth.ScopeRead, ExpiresAt: now.Add(mcpoauth.CodeLifetime),
		}); err != nil {
			t.Fatal(err)
		}
		form := url.Values{
			"grant_type": {"authorization_code"}, "client_id": {cid},
			"code": {rawCode}, "redirect_uri": {redir}, "code_verifier": {verifier},
		}
		req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("issueGrant(%s): status=%d body=%s", tag, rec.Code, rec.Body.String())
		}
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		var gid int64
		if err := database.Pool.QueryRow(ctx, `SELECT MAX(id) FROM mcp_oauth_grants`).Scan(&gid); err != nil {
			t.Fatal(err)
		}
		return gid, body["refresh_token"].(string)
	}

	grant1ID, rt1 := issueGrant("a")
	_, rt2 := issueGrant("b")

	// Keep grant 2 active at day 60 and day 91 (triggers post-refresh prune),
	// and register a new client at day 91 (triggers cleanupStale).
	for _, step := range []int{60, 31} {
		now = now.Add(time.Duration(step) * 24 * time.Hour)
		form := url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt2}}
		req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("grant 2 renewal after +%dd: status=%d", step, rec.Code)
		}
	}
	if err := pgStore.RegisterClient(ctx, now, mcpoauth.Client{
		ClientID: "mcp_c_day91_cleanup", ClientName: "Other", RedirectURIs: []string{redir}, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// Verify grant 1's expired access token was pruned, while its refresh token was retained.
	var accessLeft, refreshLeft int
	_ = database.Pool.QueryRow(ctx, `SELECT count(*) FROM mcp_oauth_tokens WHERE grant_id = $1 AND kind = 'access'`, grant1ID).Scan(&accessLeft)
	_ = database.Pool.QueryRow(ctx, `SELECT count(*) FROM mcp_oauth_tokens WHERE grant_id = $1 AND kind = 'refresh'`, grant1ID).Scan(&refreshLeft)
	if accessLeft != 0 || refreshLeft != 1 {
		t.Fatalf("day 91 token retention for grant %d: access=%d (want 0) refresh=%d (want 1)", grant1ID, accessLeft, refreshLeft)
	}

	// Grant 1 (idle 91 days) attempts to renew -> 400 invalid_grant with real grant_id and token_expired.
	logs = nil
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt1}}
	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("idle grant 1 renewal: status=%d, want 400", rec.Code)
	}
	wantLog := fmt.Sprintf("mcp_oauth event=auth_failed reason=token_expired client=codex grant_id=%d", grant1ID)
	if !strings.Contains(strings.Join(logs, "\n"), wantLog) {
		t.Fatalf("expected %q in logs, got:\n%s", wantLog, strings.Join(logs, "\n"))
	}

	// 31 days past grant 1's refresh expiry (day 121): peer renewal prunes grant 1's refresh token.
	now = now.Add(30 * 24 * time.Hour)
	form = url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt2}}
	req = httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("grant 2 renewal at day 121: status=%d", rec.Code)
	}
	_ = database.Pool.QueryRow(ctx, `SELECT count(*) FROM mcp_oauth_tokens WHERE grant_id = $1 AND kind = 'refresh'`, grant1ID).Scan(&refreshLeft)
	if refreshLeft != 0 {
		t.Fatalf("day 121 refresh token for grant %d should be pruned, got %d", grant1ID, refreshLeft)
	}
}

// TestPGStoreRevokeByTokenAndEvictionAudit verifies Postgres RevokeByToken
// error handling (does not swallow DB errors) and audit logging when a user's
// 21st grant evicts the oldest grant.
func TestPGStoreRevokeByTokenAndEvictionAudit(t *testing.T) {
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
	if err := database.Pool.QueryRow(ctx, `INSERT INTO users (google_sub, email) VALUES ('sub-evict', 'evict@example.org') RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	pgStore := mcpoauth.NewPGStore(database)
	sh := signin.New(database, signin.Config{ClientID: "gid", ClientSecret: "gsecret", RedirectURL: "http://example/cb"})
	oh := mcpoauth.New(mcpoauth.Config{Enabled: true, PublicBaseURL: "https://engine.example"}, pgStore, signinAdapter{sh})
	oh.Now = func() time.Time { return now }
	var logs []string
	oh.Logf = func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	r := chi.NewRouter()
	oh.Mount(r)

	redir := "http://127.0.0.1:41300/callback"
	cidA := "mcp_c_evict_a"
	cidB := "mcp_c_evict_b"
	for _, cid := range []string{cidA, cidB} {
		if err := pgStore.RegisterClient(ctx, now, mcpoauth.Client{
			ClientID: cid, ClientName: "Codex", RedirectURIs: []string{redir}, CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}

	verifier := strings.Repeat("v", 50)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	var firstGrantID int64
	for i := 0; i < mcpoauth.MaxLiveGrantsUser+1; i++ {
		now = now.Add(time.Second)
		rawCode := fmt.Sprintf("%064x", i+1)
		if err := pgStore.CreateAuthCode(ctx, now, mcpoauth.AuthCode{
			CodeHash: mcpoauth.HashSecret(rawCode), UserID: userID, ClientID: cidA,
			RedirectURI: redir, CodeChallenge: challenge, Resource: oh.ResourceURL(),
			Scope: mcpoauth.ScopeRead, ExpiresAt: now.Add(mcpoauth.CodeLifetime),
		}); err != nil {
			t.Fatal(err)
		}
		form := url.Values{
			"grant_type": {"authorization_code"}, "client_id": {cidA},
			"code": {rawCode}, "redirect_uri": {redir}, "code_verifier": {verifier},
		}
		req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("grant #%d failed: status=%d body=%s", i+1, rec.Code, rec.Body.String())
		}
		if i == 0 {
			_ = database.Pool.QueryRow(ctx, `SELECT MIN(id) FROM mcp_oauth_grants`).Scan(&firstGrantID)
		}
	}

	wantEvict := fmt.Sprintf("mcp_oauth event=grant_evicted reason=max_live_grants client=codex grant_id=%d", firstGrantID)
	if !strings.Contains(strings.Join(logs, "\n"), wantEvict) {
		t.Fatalf("expected eviction audit line %q, got:\n%s", wantEvict, strings.Join(logs, "\n"))
	}

	// RevokeByToken with wrong client_id does not revoke and returns nil error.
	var newestGrantID int64
	_ = database.Pool.QueryRow(ctx, `SELECT MAX(id) FROM mcp_oauth_grants`).Scan(&newestGrantID)
	// Create a known token for cidA to test RevokeByToken directly.
	knownRT := mcpoauth.RefreshTokenPrefix + strings.Repeat("9", 64)
	if _, err := database.Pool.Exec(ctx, `
		INSERT INTO mcp_oauth_tokens (token_hash, kind, grant_id, user_id, client_id, resource, expires_at)
		VALUES ($1, 'refresh', $2, $3, $4, $5, $6)
	`, mcpoauth.HashSecret(knownRT), newestGrantID, userID, cidA, oh.ResourceURL(), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, _, revoked, err := pgStore.RevokeByToken(ctx, now, mcpoauth.HashSecret(knownRT), cidB); err != nil || revoked {
		t.Fatalf("wrong client RevokeByToken: revoked=%v err=%v", revoked, err)
	}
	// A DB error on the mcp_oauth_tokens lookup (after mcp_oauth_clients succeeds)
	// must be returned, never swallowed as nil.
	lockTx, err := database.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lockTx.Rollback(ctx)
	if _, err := lockTx.Exec(ctx, `LOCK TABLE mcp_oauth_tokens IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	shortCtx, shortCancel := context.WithTimeout(ctx, 150*time.Millisecond)
	_, _, _, tokLookupErr := pgStore.RevokeByToken(shortCtx, now, mcpoauth.HashSecret(knownRT), cidA)
	shortCancel()
	if err := lockTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if tokLookupErr == nil {
		t.Fatal("RevokeByToken must return DB error from mcp_oauth_tokens lookup, got nil")
	}
	// Real client revokes cleanly.
	gid, kind, revoked, err := pgStore.RevokeByToken(ctx, now, mcpoauth.HashSecret(knownRT), cidA)
	if err != nil || !revoked || gid != newestGrantID || kind != "codex" {
		t.Fatalf("valid RevokeByToken: gid=%d kind=%q revoked=%v err=%v", gid, kind, revoked, err)
	}
}
