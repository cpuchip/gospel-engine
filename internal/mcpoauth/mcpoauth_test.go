package mcpoauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

type fakeSessionProvider struct {
	enabled bool
	secure  bool
	session *SessionInfo
}

func (f *fakeSessionProvider) Enabled() bool { return f.enabled }
func (f *fakeSessionProvider) CurrentSessionInfo(_ context.Context, _ *http.Request) *SessionInfo {
	return f.session
}
func (f *fakeSessionProvider) CookieName(name string) string {
	if f.secure {
		return "__Host-" + name
	}
	return name
}
func (f *fakeSessionProvider) SetCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     f.CookieName(name),
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   f.secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	})
}

type testHarness struct {
	t        *testing.T
	now      time.Time
	store    *MemStore
	sessions *fakeSessionProvider
	handler  *Handler
	router   chi.Router
	logsMu   sync.Mutex
	logs     []string
}

func newTestHarness(t *testing.T) *testHarness {
	t.Helper()
	th := &testHarness{
		t:     t,
		now:   time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC),
		store: NewMemStore(),
		sessions: &fakeSessionProvider{
			enabled: true,
			secure:  false,
			session: &SessionInfo{UserID: 1, Sub: "sub-1", Email: "reader@example.org", CSRF: strings.Repeat("a", 32)},
		},
	}
	clock := func() time.Time { return th.now }
	h := New(Config{
		Enabled:        true,
		PublicBaseURL:  "https://engine.example",
		ExtraRedirects: []string{"https://extra.example/cb"},
	}, th.store, th.sessions)
	h.Now = clock
	h.RegLimiter = NewIPLimiter(100, time.Hour, 20, clock)
	h.TokLimiter = NewIPLimiter(120, time.Minute, 30, clock)
	h.Logf = func(format string, args ...any) {
		th.logsMu.Lock()
		th.logs = append(th.logs, fmt.Sprintf(format, args...))
		th.logsMu.Unlock()
	}
	r := chi.NewRouter()
	h.Mount(r)
	th.handler = h
	th.router = r
	return th
}

func pkcePair(seed string) (verifier, challenge string) {
	verifier = seed + strings.Repeat("v", 50-len(seed))
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge
}

func (th *testHarness) registerClient(name string, redirs ...string) string {
	th.t.Helper()
	body, _ := json.Marshal(map[string]any{
		"client_name":                name,
		"redirect_uris":              redirs,
		"token_endpoint_auth_method": "none",
	})
	req := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Real-IP", "203.0.113.1")
	rec := httptest.NewRecorder()
	th.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		th.t.Fatalf("register %q failed: %d %s", name, rec.Code, rec.Body.String())
	}
	var resp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		th.t.Fatalf("register decode: %v", err)
	}
	return resp.ClientID
}

var (
	csrfInputRe   = regexp.MustCompile(`name="csrf" value="([^"]+)"`)
	reqSigInputRe = regexp.MustCompile(`name="req_sig" value="([^"]+)"`)
)

func (th *testHarness) authorizeAndApprove(clientID, redir, challenge, resource, state string) (code string, loc *url.URL) {
	th.t.Helper()
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redir},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	if resource != "" {
		q.Set("resource", resource)
	}
	if state != "" {
		q.Set("state", state)
	}
	rec := httptest.NewRecorder()
	th.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	if rec.Code != http.StatusOK {
		th.t.Fatalf("GET /oauth/authorize: %d %s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	csrfM := csrfInputRe.FindStringSubmatch(html)
	sigM := reqSigInputRe.FindStringSubmatch(html)
	if csrfM == nil || sigM == nil {
		th.t.Fatalf("consent form missing csrf or req_sig")
	}

	form := url.Values{
		"csrf":     {csrfM[1]},
		"req_sig":  {sigM[1]},
		"decision": {"allow"},
	}
	postReq := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postRec := httptest.NewRecorder()
	th.router.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusFound {
		th.t.Fatalf("POST /oauth/authorize: %d %s", postRec.Code, postRec.Body.String())
	}
	u, err := url.Parse(postRec.Header().Get("Location"))
	if err != nil {
		th.t.Fatalf("bad redirect location: %v", err)
	}
	return u.Query().Get("code"), u
}

func (th *testHarness) postToken(form url.Values) (*httptest.ResponseRecorder, map[string]any) {
	th.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Real-IP", "203.0.113.1")
	rec := httptest.NewRecorder()
	th.router.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestDisabledReturnsNotFound(t *testing.T) {
	th := newTestHarness(t)
	th.handler.Cfg.Enabled = false

	routes := [][2]string{
		{http.MethodGet, "/.well-known/oauth-protected-resource"},
		{http.MethodGet, "/.well-known/oauth-protected-resource/mcp"},
		{http.MethodGet, "/.well-known/oauth-authorization-server"},
		{http.MethodPost, "/oauth/register"},
		{http.MethodGet, "/oauth/authorize"},
		{http.MethodPost, "/oauth/authorize"},
		{http.MethodPost, "/oauth/token"},
		{http.MethodPost, "/oauth/revoke"},
		{http.MethodPost, "/oauth/grants/1/revoke"},
		{http.MethodPost, "/oauth/grants/revoke-all"},
	}
	for _, rt := range routes {
		rec := httptest.NewRecorder()
		th.router.ServeHTTP(rec, httptest.NewRequest(rt[0], rt[1], nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s while disabled = %d, want 404", rt[0], rt[1], rec.Code)
		}
	}
	if got := th.handler.PostLoginTarget(httptest.NewRequest(http.MethodGet, "/auth/google/callback", nil)); got != "" {
		t.Errorf("PostLoginTarget while disabled = %q, want empty", got)
	}
}

func TestDiscoveryMetadata(t *testing.T) {
	th := newTestHarness(t)

	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		rec := httptest.NewRecorder()
		th.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, rec.Code)
		}
		var doc map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if doc["resource"] != "https://engine.example/mcp" {
			t.Errorf("%s resource = %v", path, doc["resource"])
		}
	}

	rec := httptest.NewRecorder()
	th.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET auth server metadata: %d", rec.Code)
	}
	var asDoc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &asDoc); err != nil {
		t.Fatal(err)
	}
	if asDoc["issuer"] != "https://engine.example" {
		t.Errorf("issuer = %v", asDoc["issuer"])
	}
	if asDoc["authorization_response_iss_parameter_supported"] != true {
		t.Errorf("authorization_response_iss_parameter_supported = %v", asDoc["authorization_response_iss_parameter_supported"])
	}
	if _, hasCIMD := asDoc["client_id_metadata_document_supported"]; hasCIMD {
		t.Error("authorization server metadata must omit client_id_metadata_document_supported")
	}
}

func TestDynamicClientRegistration(t *testing.T) {
	th := newTestHarness(t)

	// Allowed redirects: loopback variants, all 4 hosted defaults, plus ExtraRedirects.
	allowed := []string{
		"http://127.0.0.1:41234/callback/mcp",
		"http://localhost:52100/callback",
		"http://[::1]:52101/callback",
		"https://antigravity.google/oauth-callback",
		"https://antigravity.google.com/oauth/callback",
		"https://claude.ai/api/mcp/auth_callback",
		"https://claude.com/api/mcp/auth_callback",
		"https://extra.example/cb",
	}
	for _, u := range allowed {
		cid := th.registerClient("Test App", u)
		if !strings.HasPrefix(cid, "mcp_c_") {
			t.Fatalf("unexpected client_id %q for %s", cid, u)
		}
	}

	// Disallowed redirects and bad metadata.
	badCases := []map[string]any{
		{"redirect_uris": []string{"https://other.example/callback"}},
		{"redirect_uris": []string{"http://192.0.2.5:8080/callback"}},
		{"redirect_uris": []string{"http://127.0.0.1/callback"}},
		{"redirect_uris": []string{"http://127.0.0.1:8080/callback#frag"}},
		{"redirect_uris": []string{"http://user@127.0.0.1:8080/callback"}},
		{"redirect_uris": []string{"http://127.0.0.1:8080/../callback"}},
		{"redirect_uris": []string{}},
		{"redirect_uris": []string{"http://127.0.0.1:1/a", "http://127.0.0.1:2/a", "http://127.0.0.1:3/a", "http://127.0.0.1:4/a", "http://127.0.0.1:5/a", "http://127.0.0.1:6/a"}},
		{"redirect_uris": []string{"http://127.0.0.1:8080/cb"}, "token_endpoint_auth_method": "client_secret_basic"},
	}
	for i, tc := range badCases {
		raw, _ := json.Marshal(tc)
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(raw))
		req.Header.Set("X-Real-IP", "203.0.113.2")
		rec := httptest.NewRecorder()
		th.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("bad case %d: status = %d, want 400 (body=%s)", i, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("bad case %d: missing Cache-Control: no-store", i)
		}
	}

	// SanitizeClientName strips control and BiDi characters, collapses whitespace, and defaults empty to "Unnamed app".
	got := SanitizeClientName("  My\u202e\x00\nApp\tName  ")
	if got != "My App Name" {
		t.Errorf("SanitizeClientName = %q, want %q", got, "My App Name")
	}
	if SanitizeClientName("\u200f\t") != "Unnamed app" {
		t.Errorf("empty client name = %q", SanitizeClientName("\u200f\t"))
	}

	// IPv6 /64 bucketing and X-Real-IP-only enforcement on rate limit.
	th.handler.RegLimiter = NewIPLimiter(2, time.Hour, 2, func() time.Time { return th.now })
	for i := 0; i < 3; i++ {
		raw := `{"client_name":"v6","redirect_uris":["http://127.0.0.1:41234/cb"]}`
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(raw))
		// Different addresses within the same /64 prefix, plus varying True-Client-IP.
		req.Header.Set("X-Real-IP", fmt.Sprintf("2001:db8:abcd:1::%d", i+1))
		req.Header.Set("True-Client-IP", fmt.Sprintf("192.0.2.%d", i+10))
		rec := httptest.NewRecorder()
		th.router.ServeHTTP(rec, req)
		if i < 2 && rec.Code != http.StatusCreated {
			t.Fatalf("v6 reg %d: status=%d, want 201", i, rec.Code)
		}
		if i == 2 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("v6 reg 3 in same /64: status=%d, want 429", rec.Code)
		}
	}
	// Different /64 gets its own bucket.
	raw := `{"client_name":"v6-other","redirect_uris":["http://127.0.0.1:41234/cb"]}`
	req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(raw))
	req.Header.Set("X-Real-IP", "2001:db8:abcd:2::1")
	rec := httptest.NewRecorder()
	th.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("v6 other /64: status=%d, want 201", rec.Code)
	}
}

func TestUnusedClientCap(t *testing.T) {
	store := NewMemStore()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	for i := 0; i < MaxUnusedClients+5; i++ {
		if err := store.RegisterClient(context.Background(), now.Add(time.Duration(i)*time.Millisecond), Client{
			ClientID:     fmt.Sprintf("mcp_c_%06d", i),
			ClientName:   "App",
			RedirectURIs: []string{"http://127.0.0.1:40000/cb"},
			CreatedAt:    now.Add(time.Duration(i) * time.Millisecond),
		}); err != nil {
			t.Fatalf("register %d: %v", i, err)
		}
	}
	if len(store.Clients) != MaxUnusedClients {
		t.Fatalf("unused clients count = %d, want %d", len(store.Clients), MaxUnusedClients)
	}
}

func TestSignerPurposeSeparation(t *testing.T) {
	s := NewSigner()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	pending, err := s.Sign(PurposePending, PendingRequest{
		ClientID: "mcp_c_1", RedirectURI: "http://127.0.0.1:40000/cb",
		CodeChallenge: strings.Repeat("A", 43), Resource: "https://engine.example/mcp",
		Scope: ScopeRead, Exp: now.Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	consent, err := s.Sign(PurposeConsent, ConsentPayload{
		CSRF: strings.Repeat("a", 32), ClientID: "mcp_c_1", RedirectURI: "http://127.0.0.1:40000/cb",
		CodeChallenge: strings.Repeat("A", 43), Resource: "https://engine.example/mcp",
		Scope: ScopeRead, Exp: now.Add(time.Minute).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.VerifyPending(pending, now); err != nil {
		t.Fatalf("VerifyPending valid failed: %v", err)
	}
	if _, err := s.VerifyConsent(consent, now); err != nil {
		t.Fatalf("VerifyConsent valid failed: %v", err)
	}
	// Cross-purpose substitution must fail.
	if _, err := s.VerifyConsent(pending, now); err == nil {
		t.Error("VerifyConsent accepted a pending-purpose signature")
	}
	if _, err := s.VerifyPending(consent, now); err == nil {
		t.Error("VerifyPending accepted a consent-purpose signature")
	}
	// Expired token must fail.
	if _, err := s.VerifyPending(pending, now.Add(2*time.Minute)); err == nil {
		t.Error("VerifyPending accepted an expired token")
	}
}

func TestAuthorizeAndConsentFlow(t *testing.T) {
	th := newTestHarness(t)
	cidLoop := th.registerClient("Codex CLI", "http://127.0.0.1:41000/callback/mcp")
	cidHost := th.registerClient("Antigravity", "https://antigravity.google/oauth-callback")
	_, ch := pkcePair("authflow")

	// 1. Unauthenticated GET /oauth/authorize sets pending cookie and redirects to Google login.
	th.sessions.session = nil
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {cidLoop},
		"redirect_uri":          {"http://127.0.0.1:42000/callback/mcp"}, // RFC 8252 ephemeral port change
		"code_challenge":        {ch},
		"code_challenge_method": {"S256"},
		"state":                 {"st-1"},
	}
	rec := httptest.NewRecorder()
	th.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/auth/google/login" {
		t.Fatalf("unauth authorize: %d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != pendingCookieName {
		t.Fatalf("pending cookie missing: %+v", cookies)
	}
	cbReq := httptest.NewRequest(http.MethodGet, "/auth/google/callback", nil)
	cbReq.AddCookie(cookies[0])
	if target := th.handler.PostLoginTarget(cbReq); target != "/oauth/authorize" {
		t.Fatalf("PostLoginTarget = %q, want /oauth/authorize", target)
	}

	// 2. After Google login, resuming GET /oauth/authorize renders consent page (never auto-approves).
	th.sessions.session = &SessionInfo{UserID: 1, Sub: "sub-1", Email: "reader@example.org", CSRF: strings.Repeat("b", 32)}
	resumeReq := httptest.NewRequest(http.MethodGet, "/oauth/authorize", nil)
	resumeReq.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	th.router.ServeHTTP(rec, resumeReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("resume consent: %d %s", rec.Code, rec.Body.String())
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "form-action") {
		t.Errorf("unexpected CSP header: %q", csp)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Errorf("missing no-store or X-Frame-Options headers")
	}
	body := rec.Body.String()
	if !strings.Contains(body, "The app calls itself") || !strings.Contains(body, "Codex CLI") || !strings.Contains(body, "127.0.0.1") {
		t.Errorf("consent body missing required text")
	}

	// 3. Session gone when clicking Approve: must redirect to Google login and NOT issue a code.
	csrfM := csrfInputRe.FindStringSubmatch(body)
	sigM := reqSigInputRe.FindStringSubmatch(body)
	th.sessions.session = nil
	form := url.Values{"csrf": {csrfM[1]}, "req_sig": {sigM[1]}, "decision": {"allow"}}
	postReq := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	postReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	postRec := httptest.NewRecorder()
	th.router.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusSeeOther || postRec.Header().Get("Location") != "/auth/google/login" {
		t.Fatalf("expired session approve: %d loc=%q", postRec.Code, postRec.Header().Get("Location"))
	}
	if len(th.store.Codes) != 0 {
		t.Fatalf("code must not be issued when session expired on approve")
	}
	// Re-login and resume shows consent again.
	th.sessions.session = &SessionInfo{UserID: 1, Sub: "sub-1", Email: "reader@example.org", CSRF: strings.Repeat("c", 32)}
	resume2 := httptest.NewRequest(http.MethodGet, "/oauth/authorize", nil)
	for _, c := range postRec.Result().Cookies() {
		resume2.AddCookie(c)
	}
	rec2 := httptest.NewRecorder()
	th.router.ServeHTTP(rec2, resume2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "Allow this app to read gospel-engine?") {
		t.Fatalf("re-login resume did not show consent screen again: %d", rec2.Code)
	}

	// 4. Refusing consent redirects with error=access_denied and iss.
	csrfM2 := csrfInputRe.FindStringSubmatch(rec2.Body.String())
	sigM2 := reqSigInputRe.FindStringSubmatch(rec2.Body.String())
	denyForm := url.Values{"csrf": {csrfM2[1]}, "req_sig": {sigM2[1]}, "decision": {"refuse"}}
	denyReq := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(denyForm.Encode()))
	denyReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	denyRec := httptest.NewRecorder()
	th.router.ServeHTTP(denyRec, denyReq)
	if denyRec.Code != http.StatusFound {
		t.Fatalf("refuse status=%d, want 302", denyRec.Code)
	}
	loc, _ := url.Parse(denyRec.Header().Get("Location"))
	if loc.Query().Get("error") != "access_denied" || loc.Query().Get("state") != "st-1" || loc.Query().Get("iss") != "https://engine.example" {
		t.Fatalf("refuse redirect = %s", loc)
	}

	// 5. Foreign resource, plain PKCE, wrong hosted redirect, and different loopback path are rejected.
	rejectQueries := []url.Values{
		{"response_type": {"code"}, "client_id": {cidLoop}, "redirect_uri": {"http://127.0.0.1:42000/callback/mcp"}, "code_challenge": {ch}, "code_challenge_method": {"S256"}, "resource": {"https://other.example/mcp"}},
		{"response_type": {"code"}, "client_id": {cidLoop}, "redirect_uri": {"http://127.0.0.1:42000/callback/mcp"}, "code_challenge": {ch}, "code_challenge_method": {"plain"}},
		{"response_type": {"code"}, "client_id": {cidLoop}, "redirect_uri": {"http://127.0.0.1:42000/other"}, "code_challenge": {ch}, "code_challenge_method": {"S256"}},
		{"response_type": {"code"}, "client_id": {cidHost}, "redirect_uri": {"https://antigravity.google/oauth-callback?x=1"}, "code_challenge": {ch}, "code_challenge_method": {"S256"}},
	}
	for i, rq := range rejectQueries {
		rRec := httptest.NewRecorder()
		th.router.ServeHTTP(rRec, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+rq.Encode(), nil))
		if rRec.Code != http.StatusBadRequest {
			t.Errorf("reject query %d: status=%d, want 400", i, rRec.Code)
		}
	}

	// 6. Two-tab consent forms work independently, and another session's CSRF fails (403).
	qTab1 := url.Values{"response_type": {"code"}, "client_id": {cidLoop}, "redirect_uri": {"http://127.0.0.1:43001/callback/mcp"}, "code_challenge": {ch}, "code_challenge_method": {"S256"}, "state": {"tab1"}}
	qTab2 := url.Values{"response_type": {"code"}, "client_id": {cidHost}, "redirect_uri": {"https://antigravity.google/oauth-callback"}, "code_challenge": {ch}, "code_challenge_method": {"S256"}, "state": {"tab2"}}
	recT1 := httptest.NewRecorder()
	th.router.ServeHTTP(recT1, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+qTab1.Encode(), nil))
	recT2 := httptest.NewRecorder()
	th.router.ServeHTTP(recT2, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+qTab2.Encode(), nil))
	sigT1 := reqSigInputRe.FindStringSubmatch(recT1.Body.String())[1]
	sigT2 := reqSigInputRe.FindStringSubmatch(recT2.Body.String())[1]

	// Approve Tab 1 even though Tab 2 was opened later.
	p1 := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(url.Values{"csrf": {th.sessions.session.CSRF}, "req_sig": {sigT1}, "decision": {"allow"}}.Encode()))
	p1.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r1 := httptest.NewRecorder()
	th.router.ServeHTTP(r1, p1)
	if r1.Code != http.StatusFound || !strings.Contains(r1.Header().Get("Location"), "state=tab1") {
		t.Fatalf("tab1 approve failed: %d %s", r1.Code, r1.Header().Get("Location"))
	}

	// Wrong session CSRF fails 403 on Tab 2.
	th.sessions.session.CSRF = strings.Repeat("d", 32)
	p2 := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(url.Values{"csrf": {th.sessions.session.CSRF}, "req_sig": {sigT2}, "decision": {"allow"}}.Encode()))
	p2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r2 := httptest.NewRecorder()
	th.router.ServeHTTP(r2, p2)
	if r2.Code != http.StatusForbidden {
		t.Fatalf("mismatched session csrf on consent: %d, want 403", r2.Code)
	}
}

func TestTokenExchangeValidation(t *testing.T) {
	th := newTestHarness(t)
	cidA := th.registerClient("Codex A", "http://127.0.0.1:41000/callback/mcp")
	cidB := th.registerClient("Codex B", "http://127.0.0.1:41001/callback/mcp")
	verifier, challenge := pkcePair("toktest")
	redir := "http://127.0.0.1:45555/callback/mcp"

	code, loc := th.authorizeAndApprove(cidA, redir, challenge, "", "s1")
	if loc.Query().Get("iss") != "https://engine.example" || loc.Query().Get("state") != "s1" {
		t.Fatalf("authorize redirect missing iss/state: %s", loc)
	}

	// Unknown client_id -> 401 invalid_client.
	rec, body := th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {"mcp_c_doesnotexist"},
		"code": {code}, "redirect_uri": {redir}, "code_verifier": {verifier},
	})
	if rec.Code != http.StatusUnauthorized || body["error"] != "invalid_client" {
		t.Fatalf("unknown client: %d %v", rec.Code, body)
	}

	// Malformed code with NUL byte -> 400 invalid_grant without touching store.
	rec, body = th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {cidA},
		"code": {"bad\x00code"}, "redirect_uri": {redir}, "code_verifier": {verifier},
	})
	if rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("malformed code: %d %v", rec.Code, body)
	}

	// Wrong verifier -> 400 invalid_grant.
	rec, _ = th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {cidA},
		"code": {code}, "redirect_uri": {redir}, "code_verifier": {strings.Repeat("x", 50)},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong verifier: %d, want 400", rec.Code)
	}

	// Mismatched redirect_uri port at /oauth/token -> 400 invalid_grant.
	rec, _ = th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {cidA},
		"code": {code}, "redirect_uri": {"http://127.0.0.1:45556/callback/mcp"}, "code_verifier": {verifier},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mismatched redirect port at token: %d, want 400", rec.Code)
	}

	// Foreign resource -> 400 invalid_target.
	rec, body = th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {cidA},
		"code": {code}, "redirect_uri": {redir}, "code_verifier": {verifier},
		"resource": {"https://other.example/mcp"},
	})
	if rec.Code != http.StatusBadRequest || body["error"] != "invalid_target" {
		t.Fatalf("foreign resource: %d %v", rec.Code, body)
	}

	// Happy path succeeds with Cache-Control: no-store.
	rec, body = th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {cidA},
		"code": {code}, "redirect_uri": {redir}, "code_verifier": {verifier},
	})
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("happy token exchange: %d cc=%q body=%v", rec.Code, rec.Header().Get("Cache-Control"), body)
	}
	at, _ := body["access_token"].(string)
	rt, _ := body["refresh_token"].(string)
	if !LooksLikeAccessToken(at) || !LooksLikeRefreshToken(rt) {
		t.Fatalf("unexpected token prefixes: at=%q rt=%q", at, rt)
	}
	if g, err := th.handler.ValidateAccessToken(context.Background(), at); err != nil || g == nil {
		t.Fatalf("ValidateAccessToken valid failed: g=%v err=%v", g, err)
	}

	// Replaying the used code with ANOTHER client_id must NOT revoke cidA's grant.
	rec, _ = th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {cidB},
		"code": {code}, "redirect_uri": {redir}, "code_verifier": {verifier},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("cross-client code replay: %d", rec.Code)
	}
	if g, _ := th.handler.ValidateAccessToken(context.Background(), at); g == nil {
		t.Fatalf("cross-client code replay must not revoke original grant")
	}

	// Replaying the used code with the SAME client_id revokes the issued grant immediately.
	rec, body = th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {cidA},
		"code": {code}, "redirect_uri": {redir}, "code_verifier": {verifier},
	})
	if rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("same-client code replay: %d %v", rec.Code, body)
	}
	if g, _ := th.handler.ValidateAccessToken(context.Background(), at); g != nil {
		t.Fatalf("access token must be revoked after same-client code replay")
	}

	// Expired code (>5 min) is rejected.
	code2, _ := th.authorizeAndApprove(cidA, redir, challenge, "", "")
	th.now = th.now.Add(CodeLifetime + time.Second)
	rec, _ = th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {cidA},
		"code": {code2}, "redirect_uri": {redir}, "code_verifier": {verifier},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expired code: %d, want 400", rec.Code)
	}
}

func TestGrantLimitLRUEviction(t *testing.T) {
	th := newTestHarness(t)
	cid := th.registerClient("Codex", "http://127.0.0.1:41000/callback/mcp")
	verifier, challenge := pkcePair("evict")
	redir := "http://127.0.0.1:41000/callback/mcp"

	var accessTokens []string
	for i := 0; i < MaxLiveGrantsUser+1; i++ {
		th.now = th.now.Add(time.Second)
		code, _ := th.authorizeAndApprove(cid, redir, challenge, "", "")
		rec, body := th.postToken(url.Values{
			"grant_type": {"authorization_code"}, "client_id": {cid},
			"code": {code}, "redirect_uri": {redir}, "code_verifier": {verifier},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("grant %d failed: %d", i, rec.Code)
		}
		accessTokens = append(accessTokens, body["access_token"].(string))
	}
	// First grant should be evicted; newest grant should be live; eviction logged.
	if g, _ := th.handler.ValidateAccessToken(context.Background(), accessTokens[0]); g != nil {
		t.Error("oldest grant should have been evicted at cap+1")
	}
	if g, _ := th.handler.ValidateAccessToken(context.Background(), accessTokens[len(accessTokens)-1]); g == nil {
		t.Error("newest grant should remain live")
	}
	wantEvictLog := "mcp_oauth event=grant_evicted reason=max_live_grants client=codex grant_id=1"
	if !strings.Contains(strings.Join(th.logs, "\n"), wantEvictLog) {
		t.Errorf("expected eviction audit line %q, got:\n%s", wantEvictLog, strings.Join(th.logs, "\n"))
	}
}

func TestRefreshRenewalSlidingWindowAndDBErrors(t *testing.T) {
	th := newTestHarness(t)
	cid := th.registerClient("Codex", "http://127.0.0.1:41000/callback")
	cidOther := th.registerClient("Other", "http://127.0.0.1:41001/callback")
	verifier, challenge := pkcePair("refresh")
	redir := "http://127.0.0.1:41000/callback"

	code, _ := th.authorizeAndApprove(cid, redir, challenge, "", "")
	_, tokResp := th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {cid},
		"code": {code}, "redirect_uri": {redir}, "code_verifier": {verifier},
	})
	rt := tokResp["refresh_token"].(string)

	// Two renewals at the same moment with the same refresh token: both 200,
	// both echo the same refresh_token, and both new access tokens validate.
	rec1, r1 := th.postToken(url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt}})
	rec2, r2 := th.postToken(url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt}})
	if rec1.Code != http.StatusOK || rec2.Code != http.StatusOK || rec1.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("concurrent non-rotating renewals: %d, %d", rec1.Code, rec2.Code)
	}
	if r1["refresh_token"] != rt || r2["refresh_token"] != rt {
		t.Fatalf("renewal must echo the same refresh_token")
	}
	at1 := r1["access_token"].(string)
	at2 := r2["access_token"].(string)
	if g, _ := th.handler.ValidateAccessToken(context.Background(), at1); g == nil {
		t.Fatal("first concurrent access token did not validate")
	}
	if g, _ := th.handler.ValidateAccessToken(context.Background(), at2); g == nil {
		t.Fatal("second concurrent access token did not validate")
	}

	// Same token 3 days later -> 200.
	th.now = th.now.Add(3 * 24 * time.Hour)
	if rec, _ := th.postToken(url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt}}); rec.Code != http.StatusOK {
		t.Fatalf("renewal after 3 days: %d, want 200", rec.Code)
	}

	// Sliding 90-day window: renew on day 80 and day 160 -> both 200.
	th.now = th.now.Add(77 * 24 * time.Hour) // day 80
	if rec, _ := th.postToken(url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt}}); rec.Code != http.StatusOK {
		t.Fatalf("renewal on day 80: %d, want 200", rec.Code)
	}
	th.now = th.now.Add(80 * 24 * time.Hour) // day 160
	if rec, _ := th.postToken(url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt}}); rec.Code != http.StatusOK {
		t.Fatalf("renewal on day 160: %d, want 200", rec.Code)
	}

	// Wrong client_id -> 400 invalid_grant with specific reason=wrong_client and real grant_id logged.
	th.logs = nil
	rec, _ := th.postToken(url.Values{"grant_type": {"refresh_token"}, "client_id": {cidOther}, "refresh_token": {rt}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong client refresh: %d, want 400", rec.Code)
	}
	if len(th.logs) == 0 || !strings.Contains(th.logs[len(th.logs)-1], "reason=wrong_client client=codex grant_id=1") {
		t.Fatalf("expected wrong_client audit line with grant_id=1, got %v", th.logs)
	}

	// Store/DB error on /oauth/token -> 503 with Retry-After (never 400).
	th.logs = nil
	th.store.ForceErr = fmt.Errorf("postgres connection reset")
	rec, errBody := th.postToken(url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt}})
	th.store.ForceErr = nil
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || errBody["error"] != "temporarily_unavailable" {
		t.Fatalf("db error on /oauth/token: code=%d retry-after=%q body=%v", rec.Code, rec.Header().Get("Retry-After"), errBody)
	}
	if !strings.Contains(strings.Join(th.logs, "\n"), "postgres connection reset") {
		t.Fatalf("expected DB error detail in log, got %v", th.logs)
	}

	// Every 400/401 rejection writes a log line with a specific reason.
	checkLoggedReject := func(form url.Values, wantStatus int, wantReason string) {
		t.Helper()
		th.logs = nil
		r, _ := th.postToken(form)
		if r.Code != wantStatus {
			t.Fatalf("form %v: status=%d, want %d", form, r.Code, wantStatus)
		}
		if len(th.logs) == 0 || !strings.Contains(th.logs[len(th.logs)-1], "reason="+wantReason) {
			t.Fatalf("form %v: expected reason=%s in logs %v", form, wantReason, th.logs)
		}
	}
	checkLoggedReject(url.Values{"grant_type": {"refresh_token"}}, http.StatusUnauthorized, "missing_client_id")
	checkLoggedReject(url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {"bad"}}, http.StatusBadRequest, "malformed_refresh_token")
	checkLoggedReject(url.Values{"grant_type": {"authorization_code"}, "client_id": {cid}, "code": {"short"}}, http.StatusBadRequest, "malformed_code")
	checkLoggedReject(url.Values{"grant_type": {"client_credentials"}, "client_id": {cid}}, http.StatusBadRequest, "unsupported_grant_type")

	// 91 days without use -> 400 invalid_grant with reason=token_expired.
	th.now = th.now.Add(91 * 24 * time.Hour)
	checkLoggedReject(url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt}}, http.StatusBadRequest, "token_expired")
}

func TestHardGrantMaxLifetime(t *testing.T) {
	th := newTestHarness(t)
	cid := th.registerClient("Codex", "http://127.0.0.1:41000/callback")
	verifier, challenge := pkcePair("maxlife")
	redir := "http://127.0.0.1:41000/callback"

	code, _ := th.authorizeAndApprove(cid, redir, challenge, "", "")
	_, tokResp := th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {cid},
		"code": {code}, "redirect_uri": {redir}, "code_verifier": {verifier},
	})
	rt := tokResp["refresh_token"].(string)

	// Renew every 60 days up to day 360 and again on day 364 -> succeeds.
	for i := 0; i < 6; i++ {
		th.now = th.now.Add(60 * 24 * time.Hour)
		rec, resp := th.postToken(url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt}})
		if rec.Code != http.StatusOK || resp["refresh_token"] != rt {
			t.Fatalf("day %d refresh failed: %d", (i+1)*60, rec.Code)
		}
	}
	th.now = th.now.Add(4 * 24 * time.Hour) // day 364
	if rec, _ := th.postToken(url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt}}); rec.Code != http.StatusOK {
		t.Fatalf("day 364 refresh failed: %d", rec.Code)
	}
	// Advance to day 366 (past 1-year hard cap even though used 2 days ago) -> 400 with grant_expired.
	th.logs = nil
	th.now = th.now.Add(2 * 24 * time.Hour)
	if rec, _ := th.postToken(url.Values{"grant_type": {"refresh_token"}, "client_id": {cid}, "refresh_token": {rt}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("refresh on day 366: %d, want 400", rec.Code)
	}
	if len(th.logs) == 0 || !strings.Contains(th.logs[len(th.logs)-1], "reason=grant_expired client=codex grant_id=1") {
		t.Fatalf("expected grant_expired log line, got %v", th.logs)
	}
}

func TestRevocationAndAuditLogFormat(t *testing.T) {
	th := newTestHarness(t)
	secretName := "MySecretClientName123"
	cid := th.registerClient(secretName, "http://127.0.0.1:41000/callback/mcp")
	verifier, challenge := pkcePair("revoke")
	redir := "http://127.0.0.1:41000/callback/mcp"

	code, _ := th.authorizeAndApprove(cid, redir, challenge, "", "")
	_, tok := th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {cid},
		"code": {code}, "redirect_uri": {redir}, "code_verifier": {verifier},
	})
	at := tok["access_token"].(string)
	rt := tok["refresh_token"].(string)

	// RFC 7009 revoke: unknown client_id -> 401.
	req := httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader(url.Values{"client_id": {"mcp_c_nope"}, "token": {rt}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	th.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoke unknown client: %d, want 401", rec.Code)
	}

	// RFC 7009 revoke: store error must return 500 (never swallowed as 200).
	th.store.ForceErr = fmt.Errorf("db down")
	req = httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader(url.Values{"client_id": {cid}, "token": {rt}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	th.router.ServeHTTP(rec, req)
	th.store.ForceErr = nil
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("revoke on store error: %d, want 500", rec.Code)
	}
	if g, _ := th.handler.ValidateAccessToken(context.Background(), at); g == nil {
		t.Fatal("access token should still be valid after failed /oauth/revoke")
	}
	// Reset logs after simulated DB error before checking strict audit-only lines below.
	th.logs = nil

	// RFC 7009 revoke with valid client_id ends grant immediately.
	req = httptest.NewRequest(http.MethodPost, "/oauth/revoke", strings.NewReader(url.Values{"client_id": {cid}, "token": {rt}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	th.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("revoke: %d cc=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if g, _ := th.handler.ValidateAccessToken(context.Background(), at); g != nil {
		t.Fatal("access token still valid after /oauth/revoke")
	}

	// UI revoke single and revoke-all.
	code2, _ := th.authorizeAndApprove(cid, redir, challenge, "", "")
	_, tok2 := th.postToken(url.Values{
		"grant_type": {"authorization_code"}, "client_id": {cid},
		"code": {code2}, "redirect_uri": {redir}, "code_verifier": {verifier},
	})
	at2 := tok2["access_token"].(string)
	grants, _ := th.store.ListGrantsByUser(context.Background(), 1)
	var liveID int64
	for _, g := range grants {
		if g.RevokedAt == nil {
			liveID = g.ID
		}
	}
	uiReq := httptest.NewRequest(http.MethodPost, "/oauth/grants/"+strconv.FormatInt(liveID, 10)+"/revoke", strings.NewReader(url.Values{"csrf": {th.sessions.session.CSRF}}.Encode()))
	uiReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	uiRec := httptest.NewRecorder()
	th.router.ServeHTTP(uiRec, uiReq)
	if uiRec.Code != http.StatusSeeOther {
		t.Fatalf("UI grant revoke: %d", uiRec.Code)
	}
	if g, _ := th.handler.ValidateAccessToken(context.Background(), at2); g != nil {
		t.Fatal("access token still valid after UI Sign out")
	}

	// Audit log format check: bounded fields only, no tokens/codes/verifiers/emails/client names.
	lineRe := regexp.MustCompile(`^mcp_oauth event=[a-z_]+ reason=[a-z0-9_]+ client=(agy|codex|claude|other) grant_id=\d+$`)
	if len(th.logs) == 0 {
		t.Fatal("expected audit log lines")
	}
	for _, line := range th.logs {
		if !lineRe.MatchString(line) {
			t.Errorf("audit line format mismatch: %q", line)
		}
		for _, forbidden := range []string{secretName, "reader@example.org", at, rt, code, verifier, "mcp_at_", "mcp_rt_"} {
			if strings.Contains(line, forbidden) {
				t.Errorf("audit line leaked sensitive value %q: %q", forbidden, line)
			}
		}
	}
}

func TestClientKindDerivation(t *testing.T) {
	cases := map[string]string{
		"https://antigravity.google/oauth-callback":     "agy",
		"https://antigravity.google.com/oauth/callback": "agy",
		"https://claude.ai/api/mcp/auth_callback":       "claude",
		"https://claude.com/api/mcp/auth_callback":      "claude",
		"http://127.0.0.1:41234/callback":               "codex",
		"http://127.0.0.1:41234/callback/mcp":           "codex",
		"http://localhost:52100/callback":               "claude",
		"http://127.0.0.1:52100/custom":                 "other",
	}
	for u, want := range cases {
		if got := ClientKindFromRedirect(u); got != want {
			t.Errorf("ClientKindFromRedirect(%q) = %q, want %q", u, got, want)
		}
	}
	// Ensure no io error from unused import check.
	_ = io.Discard
}
