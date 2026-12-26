package signin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cpuchip/gospel-engine/internal/db"
	"github.com/cpuchip/gospel-engine/internal/testdb"
)

func TestPagesRenderWithoutADatabase(t *testing.T) {
	h := New(nil, Config{Contact: "someone@example.org"})
	r := chi.NewRouter()
	h.Mount(r)
	for path, want := range map[string]string{
		"/privacy": "someone@example.org",
		"/keys":    "Sign-in is not configured",
	} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: body lacks %q (status %d)", path, want, rec.Code)
		}
	}
	h.Cfg = Config{ClientID: "id", ClientSecret: "s", RedirectURL: "https://engine.example/auth/google/callback"}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/keys", nil))
	if !strings.Contains(rec.Body.String(), "Sign in with Google") {
		t.Errorf("signed-out key page lacks the sign-in button")
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/google/login", nil))
	loc, _ := url.Parse(rec.Header().Get("Location"))
	q := loc.Query()
	if rec.Code != http.StatusFound || q.Get("scope") != "openid email" || q.Get("state") == "" ||
		q.Get("redirect_uri") != "https://engine.example/auth/google/callback" {
		t.Errorf("login redirect %d %s", rec.Code, loc)
	}
	sc := rec.Result().Cookies()
	if len(sc) != 1 || sc[0].Name != "engine_oauth" || !sc[0].HttpOnly || !strings.HasPrefix(sc[0].Value, q.Get("state")+".") {
		t.Errorf("login state cookie: %+v", sc)
	}
	h.Cfg.CookieSecure = true
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/google/login", nil))
	if sc := rec.Result().Cookies(); len(sc) != 1 || sc[0].Name != "__Host-engine_oauth" || !sc[0].Secure || sc[0].Domain != "" {
		t.Errorf("over HTTPS the state cookie must be __Host- and Secure: %+v", sc)
	}
	// a forged or tampered state cookie fails
	good := h.signState("abc", time.Now().Add(time.Minute).Unix())
	if !h.checkState(good, "abc") || h.checkState(good, "abd") || h.checkState(strings.Replace(good, "abc", "abd", 1), "abd") ||
		h.checkState(h.signState("abc", time.Now().Add(-time.Second).Unix()), "abc") {
		t.Error("state signing does not hold")
	}
}

// fakeGoogle answers the token and userinfo calls for one code.
func fakeGoogle(t *testing.T, sub, email string, verified bool) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("code") != "good-code" || r.PostForm.Get("client_secret") != "secret" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "at-" + sub})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at-"+sub {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": sub, "email": email, "email_verified": verified})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// TestFlowAgainstPostgres signs in through a fake Google, creates, lists and
// revokes a key, checks the forms' CSRF guard and ownership, and deletes the
// account (GOSPEL_TEST_DATABASE_URL, local only; destructive; run with -p 1).
func TestFlowAgainstPostgres(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Pool.Exec(ctx, `TRUNCATE sessions, users RESTART IDENTITY CASCADE; DELETE FROM api_tokens WHERE external_user LIKE 'google:%'`); err != nil {
		t.Fatal(err)
	}

	newSite := func(sub, email string, verified bool) (*httptest.Server, *http.Client) {
		g := fakeGoogle(t, sub, email, verified)
		h := New(d, Config{ClientID: "id", ClientSecret: "secret", CookieSecure: false, Contact: "c@example.org"})
		h.TokenURL, h.UserInfoURL, h.AuthURL = g.URL+"/token", g.URL+"/userinfo", g.URL+"/auth"
		r := chi.NewRouter()
		h.Mount(r)
		site := httptest.NewServer(r)
		t.Cleanup(site.Close)
		h.Cfg.RedirectURL = site.URL + "/auth/google/callback"
		jar, _ := cookiejar.New(nil)
		c := &http.Client{Jar: jar, CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if strings.HasPrefix(req.URL.String(), g.URL) {
				return http.ErrUseLastResponse // stop at Google's consent page
			}
			return nil
		}}
		return site, c
	}
	body := func(resp *http.Response) string {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return string(b)
	}
	signIn := func(site *httptest.Server, c *http.Client, code string) (int, string) {
		resp, err := c.Get(site.URL + "/auth/google/login")
		if err != nil {
			t.Fatal(err)
		}
		loc, _ := url.Parse(resp.Header.Get("Location"))
		resp.Body.Close()
		state := loc.Query().Get("state")
		resp, err = c.Get(site.URL + "/auth/google/callback?" + url.Values{"state": {state}, "code": {code}}.Encode())
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, body(resp)
	}
	csrfRe := regexp.MustCompile(`name="csrf" value="([0-9a-f]{32})"`)
	keyRe := regexp.MustCompile(`<code class="key">(stdy_[0-9a-f]{64})</code>`)
	revokeRe := regexp.MustCompile(`action="/keys/(\d+)/revoke"`)

	site, alice := newSite("sub-alice", "alice@example.org", true)
	status, page := signIn(site, alice, "good-code")
	if status != 200 || !strings.Contains(page, "alice@example.org") {
		t.Fatalf("sign-in: %d, page without the email", status)
	}
	csrf := csrfRe.FindStringSubmatch(page)[1]

	post := func(c *http.Client, path string, form url.Values) (int, string) {
		resp, err := c.PostForm(site.URL+path, form)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, body(resp)
	}
	if code, _ := post(alice, "/keys", url.Values{"csrf": {"0000"}, "name": {"x"}}); code != http.StatusForbidden {
		t.Errorf("create with a wrong csrf: %d, want 403", code)
	}
	code, page := post(alice, "/keys", url.Values{"csrf": {csrf}, "name": {"laptop"}, "expires_days": {"30"}})
	m := keyRe.FindStringSubmatch(page)
	if code != 200 || m == nil {
		t.Fatalf("create key: %d, no key shown", code)
	}
	tok, err := d.ValidateAPIToken(ctx, m[1])
	if err != nil || tok == nil || tok.ExternalUser != "google:sub-alice" || tok.IsAdmin || tok.RateLimit != 600 || tok.ExpiresAt == nil {
		t.Errorf("minted token: %+v %v", tok, err)
	}
	if strings.Count(page, m[1]) != 2 { // the key and the MCP URL, once each, on this page only
		t.Errorf("new key shown %d times", strings.Count(page, m[1]))
	}
	resp, _ := alice.Get(site.URL + "/keys")
	if strings.Contains(body(resp), m[1]) {
		t.Error("the raw key is shown again on reload")
	}

	// Another person cannot revoke Alice's key.
	// bob signs in on his own site instance sharing the database
	siteB, bob := newSite("sub-bob", "bob@example.org", true)
	_, pageB := signIn(siteB, bob, "good-code")
	csrfB := csrfRe.FindStringSubmatch(pageB)[1]
	if resp, err := bob.PostForm(siteB.URL+"/keys/"+itoa(tok.ID)+"/revoke", url.Values{"csrf": {csrfB}}); err == nil {
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("bob revoking alice's key: %d, want 404", resp.StatusCode)
		}
		resp.Body.Close()
	}

	// Alice revokes it.
	resp, _ = alice.Get(site.URL + "/keys")
	page = body(resp)
	id := revokeRe.FindStringSubmatch(page)[1]
	if code, _ := post(alice, "/keys/"+id+"/revoke", url.Values{"csrf": {csrf}}); code != 200 {
		t.Errorf("revoke: %d", code)
	}
	if tok, _ := d.ValidateAPIToken(ctx, m[1]); tok != nil {
		t.Error("revoked key still validates")
	}

	// The 11th live key is refused.
	for i := 0; i < 10; i++ {
		post(alice, "/keys", url.Values{"csrf": {csrf}, "name": {"k" + itoa(int64(i))}})
	}
	if code, _ := post(alice, "/keys", url.Values{"csrf": {csrf}, "name": {"one too many"}}); code != http.StatusConflict {
		t.Errorf("11th live key: %d, want 409", code)
	}

	// Login CSRF: a callback link minted in the attacker's browser does not
	// sign the victim in (the state is bound to the browser that started it).
	attackerSite, attacker := newSite("sub-mallory", "mallory@example.org", true)
	resp, _ = attacker.Get(attackerSite.URL + "/auth/google/login")
	loc, _ := url.Parse(resp.Header.Get("Location"))
	resp.Body.Close()
	jarV, _ := cookiejar.New(nil)
	victim := &http.Client{Jar: jarV}
	resp, _ = victim.Get(attackerSite.URL + "/auth/google/callback?" + url.Values{"state": {loc.Query().Get("state")}, "code": {"good-code"}}.Encode())
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("callback replayed in another browser: %d, want 400", resp.StatusCode)
	}
	resp.Body.Close()
	var malloryRows int
	_ = d.Pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE google_sub = 'sub-mallory'`).Scan(&malloryRows)
	if malloryRows != 0 {
		t.Error("the replayed callback created a session for the attacker's account")
	}

	// A sign-in link works once; an unverified email is refused.
	resp, _ = alice.Get(site.URL + "/auth/google/callback?state=never-issued&code=good-code")
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown state: %d, want 400", resp.StatusCode)
	}
	resp.Body.Close()
	siteC, carol := newSite("sub-carol", "carol@example.org", false)
	if status, _ := signIn(siteC, carol, "good-code"); status != http.StatusForbidden {
		t.Errorf("unverified email: %d, want 403", status)
	}

	// Alice deletes her account: keys, sessions and user row go.
	if code, _ := post(alice, "/account/delete", url.Values{"csrf": {csrf}, "confirm": {"nope"}}); code != http.StatusBadRequest {
		t.Errorf("delete without confirm: %d, want 400", code)
	}
	if code, _ := post(alice, "/account/delete", url.Values{"csrf": {csrf}, "confirm": {"delete"}}); code != 200 {
		t.Errorf("delete: %d", code)
	}
	var n int
	_ = d.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM api_tokens WHERE external_user = 'google:sub-alice') +
		(SELECT count(*) FROM users WHERE google_sub = 'sub-alice')`).Scan(&n)
	if n != 0 {
		t.Errorf("after deletion %d rows remain for alice", n)
	}
	resp, _ = alice.Get(site.URL + "/keys")
	if strings.Contains(body(resp), "alice@example.org") {
		t.Error("still signed in after deleting the account")
	}
}

func TestSafeNextPathAndCookie(t *testing.T) {
	goodPaths := []string{
		"/search",
		"/search?q=faith",
		"/search?tab=citations&ref=Ether+12%3A27",
		"/search?speaker=Russell+M.+Nelson",
		"/search?q=St.+Mark",
	}
	for _, p := range goodPaths {
		if !isSafeNextPath(p) {
			t.Errorf("isSafeNextPath(%q) = false, want true", p)
		}
	}
	badPaths := []string{
		"",
		"/",
		"/keys",
		"/search2",
		"/search/foo",
		"//evil.example/search",
		"https://evil.example/search",
		"/search?q=a\r\nX-Injected: 1",
		"/search?q=a\\b",
		"/search?" + strings.Repeat("a", 1100),
	}
	for _, p := range badPaths {
		if isSafeNextPath(p) {
			t.Errorf("isSafeNextPath(%q) = true, want false", p)
		}
	}

	h := New(nil, Config{ClientID: "id", ClientSecret: "secret", RedirectURL: "https://engine.example/auth/google/callback"})
	exp := time.Now().Add(time.Minute).Unix()
	for _, path := range []string{"/search?q=faith", "/search?speaker=Russell+M.+Nelson", "/search?q=St.+Mark"} {
		signed := h.signNext(path, exp)
		if got := h.checkNext(signed); got != path {
			t.Errorf("checkNext(%q) = %q, want %q", path, got, path)
		}
	}
	signed := h.signNext("/search?q=faith", exp)
	if got := h.checkNext(h.signNext("/search?q=faith", time.Now().Add(-time.Second).Unix())); got != "" {
		t.Errorf("checkNext(expired) = %q, want empty", got)
	}
	if got := h.checkNext(signed[:len(signed)-1] + "0"); got != "" && signed[len(signed)-1] != '0' {
		t.Errorf("checkNext(tampered) = %q, want empty", got)
	}
	// State cookie signed under a different purpose key must never validate as next.
	if got := h.checkNext(h.signState("/search", exp)); got != "" {
		t.Errorf("checkNext(state cookie) = %q, want empty", got)
	}

	// Open-redirect ?next= on /auth/google/login must not set engine_next cookie.
	r := chi.NewRouter()
	h.Mount(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/google/login?next=https://evil.example", nil))
	for _, c := range rec.Result().Cookies() {
		if c.Name == "engine_next" {
			t.Errorf("unexpected engine_next cookie for unsafe next: %+v", c)
		}
	}
	// Valid /search ?next= (including dots) sets engine_next alongside engine_oauth.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/google/login?next="+url.QueryEscape("/search?speaker=Russell+M.+Nelson"), nil))
	var sawNext bool
	for _, c := range rec.Result().Cookies() {
		if c.Name == "engine_next" && h.checkNext(c.Value) == "/search?speaker=Russell+M.+Nelson" {
			sawNext = true
		}
	}
	if !sawNext {
		t.Errorf("expected signed engine_next cookie with dots preserved, got %+v", rec.Result().Cookies())
	}

	// Expired-session logout with next=/search goes to /search; unsafe next goes to /keys.
	// Without a session cookie (e.g. cross-site POST), logout must NOT emit a clearing Set-Cookie.
	req := httptest.NewRequest(http.MethodPost, "/auth/logout", strings.NewReader("next=%2Fsearch"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/search" {
		t.Errorf("expired-session logout next=/search: %d -> %q, want 303 /search", rec.Code, rec.Header().Get("Location"))
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Errorf("logout without session cookie should not emit Set-Cookie, got %+v", rec.Result().Cookies())
	}
	req = httptest.NewRequest(http.MethodPost, "/auth/logout", strings.NewReader("next=https%3A%2F%2Fevil.example"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/keys" {
		t.Errorf("expired-session logout unsafe next: %d -> %q, want 303 /keys", rec.Code, rec.Header().Get("Location"))
	}
}

// TestCallbackRedirectPrecedenceAgainstPostgres verifies that callback() routes
// to /oauth/authorize when both engine_next and a pending OAuth request are
// present (while still clearing engine_next), and routes to /search?... when
// only engine_next is present.
func TestCallbackRedirectPrecedenceAgainstPostgres(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	g := fakeGoogle(t, "sub-redir", "redir@example.org", true)
	h := New(d, Config{ClientID: "id", ClientSecret: "secret", CookieSecure: false, Contact: "c@example.org"})
	h.TokenURL, h.UserInfoURL, h.AuthURL = g.URL+"/token", g.URL+"/userinfo", g.URL+"/auth"
	r := chi.NewRouter()
	h.Mount(r)
	site := httptest.NewServer(r)
	defer site.Close()
	h.Cfg.RedirectURL = site.URL + "/auth/google/callback"

	runCallback := func(withOAuth bool, nextPath string) (loc string, clearedNext bool) {
		if withOAuth {
			h.PostLoginTarget = func(*http.Request) string { return "/oauth/authorize" }
		} else {
			h.PostLoginTarget = nil
		}
		noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		loginURL := site.URL + "/auth/google/login"
		if nextPath != "" {
			loginURL += "?next=" + url.QueryEscape(nextPath)
		}
		resp, err := noFollow.Get(loginURL)
		if err != nil {
			t.Fatal(err)
		}
		gLoc, _ := url.Parse(resp.Header.Get("Location"))
		cookies := resp.Cookies()
		resp.Body.Close()

		cbReq, _ := http.NewRequest(http.MethodGet, site.URL+"/auth/google/callback?"+url.Values{
			"state": {gLoc.Query().Get("state")},
			"code":  {"good-code"},
		}.Encode(), nil)
		for _, c := range cookies {
			cbReq.AddCookie(c)
		}
		cbResp, err := noFollow.Do(cbReq)
		if err != nil {
			t.Fatal(err)
		}
		defer cbResp.Body.Close()
		for _, c := range cbResp.Cookies() {
			if c.Name == "engine_next" && c.MaxAge < 0 {
				clearedNext = true
			}
		}
		return cbResp.Header.Get("Location"), clearedNext
	}

	// 1. Both cookies present: /oauth/authorize wins and engine_next is cleared.
	if loc, cleared := runCallback(true, "/search?speaker=Russell+M.+Nelson"); loc != "/oauth/authorize" || !cleared {
		t.Fatalf("both cookies: loc=%q clearedNext=%t, want /oauth/authorize and true", loc, cleared)
	}
	// 2. Only engine_next present: /search?speaker=Russell+M.+Nelson wins and engine_next is cleared.
	if loc, cleared := runCallback(false, "/search?speaker=Russell+M.+Nelson"); loc != "/search?speaker=Russell+M.+Nelson" || !cleared {
		t.Fatalf("search next only: loc=%q clearedNext=%t", loc, cleared)
	}
	// 3. Neither present: /keys.
	if loc, _ := runCallback(false, ""); loc != "/keys" {
		t.Fatalf("neither cookie: loc=%q, want /keys", loc)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
