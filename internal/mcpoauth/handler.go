package mcpoauth

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cpuchip/gospel-engine/internal/ratelimit"
)

//go:embed templates/*.html
var templateFS embed.FS

var consentTmpl = template.Must(template.ParseFS(templateFS, "templates/*.html"))

const (
	pendingCookieName = "engine_mcp_req"
	pendingLife       = 5 * time.Minute
	consentLife       = 10 * time.Minute
	maxRegisterBody   = 4 << 10
	maxTokenBody      = 16 << 10
)

// SessionInfo is the minimal signed-in browser session read from internal/signin.
type SessionInfo struct {
	UserID int64
	Sub    string
	Email  string
	CSRF   string
}

// SessionProvider bridges internal/signin's cookie session without circular imports.
type SessionProvider interface {
	Enabled() bool
	CurrentSessionInfo(ctx context.Context, r *http.Request) *SessionInfo
	CookieName(name string) string
	SetCookie(w http.ResponseWriter, name, value string, maxAge int)
}

// Config configures MCP OAuth endpoints.
type Config struct {
	Enabled        bool     // MCP_OAUTH (default false)
	PublicBaseURL  string   // e.g. https://engine.ibeco.me
	ExtraRedirects []string // optional MCP_OAUTH_EXTRA_REDIRECTS
}

// Handler serves MCP OAuth 2.1 discovery, DCR, consent, token, and revocation routes.
type Handler struct {
	Cfg          Config
	Store        Store
	Sessions     SessionProvider
	Signer       *Signer
	RegLimiter   *IPLimiter
	TokLimiter   *IPLimiter
	GrantLimiter *ratelimit.Limiter
	Now          func() time.Time
	Logf         func(format string, args ...any)
	// AccessTTL overrides the expires_in value returned in token responses when > 0 (tests only).
	AccessTTL time.Duration
}

// New constructs a Handler with production defaults and an ephemeral signing key.
func New(cfg Config, store Store, sessions SessionProvider) *Handler {
	now := time.Now
	cfg.PublicBaseURL = strings.TrimRight(strings.TrimSpace(cfg.PublicBaseURL), "/")
	return &Handler{
		Cfg:          cfg,
		Store:        store,
		Sessions:     sessions,
		Signer:       NewSigner(),
		RegLimiter:   NewIPLimiter(100, time.Hour, 20, now),
		TokLimiter:   NewIPLimiter(120, time.Minute, 30, now),
		GrantLimiter: ratelimit.New(),
		Now:          now,
		Logf:         log.Printf,
	}
}

// Enabled reports whether MCP OAuth is switched on AND Google sign-in is configured.
func (h *Handler) Enabled() bool {
	return h != nil && h.Cfg.Enabled && h.Cfg.PublicBaseURL != "" && h.Sessions != nil && h.Sessions.Enabled()
}

// ResourceURL returns the canonical protected resource identifier (https://engine.ibeco.me/mcp).
func (h *Handler) ResourceURL() string {
	return h.Cfg.PublicBaseURL + "/mcp"
}

// ResourceMetadataURL returns the RFC 9728 metadata URL advertised in WWW-Authenticate.
func (h *Handler) ResourceMetadataURL() string {
	return h.Cfg.PublicBaseURL + "/.well-known/oauth-protected-resource/mcp"
}

// Mount attaches all MCP OAuth routes to r. When disabled, every route answers 404.
func (h *Handler) Mount(r chi.Router) {
	r.Get("/.well-known/oauth-protected-resource", h.protectedResourceMetadata)
	r.Get("/.well-known/oauth-protected-resource/mcp", h.protectedResourceMetadata)
	r.Get("/.well-known/oauth-authorization-server", h.authServerMetadata)
	r.Post("/oauth/register", h.register)
	r.Get("/oauth/authorize", h.authorizeGet)
	r.Post("/oauth/authorize", h.authorizePost)
	r.Post("/oauth/token", h.token)
	r.Post("/oauth/revoke", h.revoke)
	r.Post("/oauth/grants/{id}/revoke", h.revokeGrantFromUI)
	r.Post("/oauth/grants/revoke-all", h.revokeAllGrantsFromUI)
}

// PostLoginTarget is called by internal/signin after Google login succeeds.
// If the browser carries a valid pending MCP OAuth cookie, it returns
// "/oauth/authorize" so sign-in resumes on the consent screen; otherwise "".
func (h *Handler) PostLoginTarget(r *http.Request) string {
	if !h.Enabled() {
		return ""
	}
	c, err := r.Cookie(h.Sessions.CookieName(pendingCookieName))
	if err != nil || c.Value == "" {
		return ""
	}
	if _, err := h.Signer.VerifyPending(c.Value, h.now()); err != nil {
		return ""
	}
	return "/oauth/authorize"
}

// ValidateAccessToken verifies a Bearer mcp_at_... token for /mcp.
func (h *Handler) ValidateAccessToken(ctx context.Context, raw string) (*Grant, error) {
	if !h.Enabled() || !LooksLikeAccessToken(raw) {
		return nil, nil
	}
	now := h.now()
	g, err := h.Store.ValidateAccessToken(ctx, now, HashSecret(raw), h.ResourceURL())
	if err != nil {
		return nil, err
	}
	if g == nil {
		h.audit("auth_failed", "invalid_or_expired_token", "other", 0)
		return nil, nil
	}
	h.Store.TouchGrantIfStale(g, now)
	return g, nil
}

// SpendGrant spends one request from grantID's dedicated 600/min bucket.
func (h *Handler) SpendGrant(w http.ResponseWriter, grantID int64) bool {
	if h.GrantLimiter == nil {
		return true
	}
	ok, wait := h.GrantLimiter.Allow(grantID, GrantRateLimit)
	if !ok {
		w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(wait)))
	}
	return ok
}

func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

// audit writes a single structured log line with bounded fields only:
// never tokens, token prefixes, codes, verifiers, email addresses, or free client_name.
func (h *Handler) audit(event, reason, clientKind string, grantID int64) {
	if h.Logf == nil {
		return
	}
	if clientKind == "" {
		clientKind = "other"
	}
	h.Logf("mcp_oauth event=%s reason=%s client=%s grant_id=%d", event, reason, clientKind, grantID)
}

func writeJSON(w http.ResponseWriter, status int, v any, noStore bool) {
	w.Header().Set("Content-Type", "application/json")
	if noStore {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	body := map[string]string{"error": code}
	if desc != "" {
		body["error_description"] = desc
	}
	writeJSON(w, status, body, true)
}

// --- Discovery ---

func (h *Handler) protectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 h.ResourceURL(),
		"authorization_servers":    []string{h.Cfg.PublicBaseURL},
		"scopes_supported":         []string{ScopeRead},
		"bearer_methods_supported": []string{"header"},
	}, false)
}

func (h *Handler) authServerMetadata(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		http.NotFound(w, r)
		return
	}
	base := h.Cfg.PublicBaseURL
	// Deliberately omit client_id_metadata_document_supported so all clients use
	// RFC 7591 DCR with zero outbound server HTTP fetches (no SSRF).
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                     base,
		"authorization_endpoint":                     base + "/oauth/authorize",
		"token_endpoint":                             base + "/oauth/token",
		"registration_endpoint":                      base + "/oauth/register",
		"revocation_endpoint":                        base + "/oauth/revoke",
		"response_types_supported":                   []string{"code"},
		"grant_types_supported":                      []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":           []string{"S256"},
		"token_endpoint_auth_methods_supported":      []string{"none"},
		"scopes_supported":                           []string{ScopeRead},
		"authorization_response_iss_parameter_supported": true,
	}, false)
}

// --- Dynamic Client Registration (RFC 7591) ---

func (h *Handler) register(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		http.NotFound(w, r)
		return
	}
	if ok, wait := h.RegLimiter.Allow(ClientIPKey(r)); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(wait)))
		h.audit("rate_limited", "register_ip_limit", "other", 0)
		oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many registrations; try again later")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRegisterBody)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		h.audit("register_rejected", "body_too_large", "other", 0)
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "request body invalid or too large")
		return
	}
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(rawBody, &req); err != nil {
		h.audit("register_rejected", "bad_json", "other", 0)
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid json")
		return
	}
	if req.TokenEndpointAuthMethod != "" && req.TokenEndpointAuthMethod != "none" {
		h.audit("register_rejected", "unsupported_auth_method", "other", 0)
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "only public clients (token_endpoint_auth_method=none) are supported")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 5 {
		h.audit("register_rejected", "redirect_count", "other", 0)
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "provide 1 to 5 redirect_uris")
		return
	}
	seen := map[string]bool{}
	var cleanedURIs []string
	for _, ru := range req.RedirectURIs {
		if _, _, err := ValidateRedirectURI(ru, h.Cfg.ExtraRedirects); err != nil {
			h.audit("register_rejected", "redirect_not_allowed", ClientKindFromRedirect(ru), 0)
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
		if !seen[ru] {
			seen[ru] = true
			cleanedURIs = append(cleanedURIs, ru)
		}
	}

	cidHex, err := RandomHex(16)
	if err != nil {
		oauthError(w, http.StatusInternalServerError, "server_error", "could not generate client_id")
		return
	}
	cid := "mcp_c_" + cidHex
	name := SanitizeClientName(req.ClientName)
	now := h.now()
	if err := h.Store.RegisterClient(r.Context(), now, Client{
		ClientID:     cid,
		ClientName:   name,
		RedirectURIs: cleanedURIs,
		CreatedAt:    now,
	}); err != nil {
		h.logDBError("register", err)
		h.audit("register_rejected", "store_error", ClientKindFromRedirect(cleanedURIs[0]), 0)
		oauthError(w, http.StatusInternalServerError, "server_error", "could not save client")
		return
	}
	h.audit("register_ok", "dcr", ClientKindFromRedirect(cleanedURIs[0]), 0)
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  cid,
		"client_id_issued_at":        now.Unix(),
		"client_name":                name,
		"redirect_uris":              cleanedURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}, true)
}

// --- Authorize & Consent ---

func (h *Handler) renderConsent(w http.ResponseWriter, status int, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("X-Frame-Options", "DENY")
	// form-action intentionally omitted so Chrome allows the 302 redirect to
	// loopback or allowlisted HTTPS callback URLs after POST /oauth/authorize.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	w.WriteHeader(status)
	if err := consentTmpl.ExecuteTemplate(w, "consent.html", data); err != nil {
		log.Printf("mcpoauth: render consent: %v", err)
	}
}

func (h *Handler) validateAuthorizeParams(ctx context.Context, clientID, redirectURI, responseType, challenge, method, resource, scope, state string) (*Client, *PendingRequest, string) {
	if clientID == "" || redirectURI == "" {
		return nil, nil, "Missing client_id or redirect_uri."
	}
	cl, err := h.Store.GetClient(ctx, clientID)
	if err != nil {
		h.logDBError("authorize_get_client", err)
		return nil, nil, "Could not look up the app registration; try again."
	}
	if cl == nil {
		return nil, nil, "This app's registration was not found. Restart sign-in from your app."
	}
	if !RedirectMatchesRegistered(redirectURI, cl.RedirectURIs, h.Cfg.ExtraRedirects) {
		return nil, nil, "The app's redirect address does not match its registration."
	}
	if responseType != "code" {
		return cl, nil, "Unsupported response_type; only code is supported."
	}
	if method != "S256" || !ValidCodeChallenge(challenge) {
		return cl, nil, "PKCE with S256 is required."
	}
	boundResource := h.ResourceURL()
	if resource != "" && resource != boundResource {
		return cl, nil, "This sign-in request targets a different server."
	}
	if scope == "" {
		scope = ScopeRead
	} else {
		// Accept only mcp:read (or space-separated containing mcp:read and nothing unknown).
		for _, tok := range strings.Fields(scope) {
			if tok != ScopeRead {
				return cl, nil, "Unsupported scope requested."
			}
		}
		scope = ScopeRead
	}
	if len(state) > 512 {
		return cl, nil, "State parameter is too long."
	}
	return cl, &PendingRequest{
		ClientID:      clientID,
		RedirectURI:   redirectURI,
		CodeChallenge: challenge,
		Resource:      boundResource,
		Scope:         scope,
		State:         state,
		Exp:           h.now().Add(pendingLife).Unix(),
	}, ""
}

func (h *Handler) authorizeGet(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	var (
		cl  *Client
		req *PendingRequest
	)

	if q.Get("client_id") != "" {
		var errMsg string
		cl, req, errMsg = h.validateAuthorizeParams(
			r.Context(),
			q.Get("client_id"), q.Get("redirect_uri"), q.Get("response_type"),
			q.Get("code_challenge"), q.Get("code_challenge_method"),
			q.Get("resource"), q.Get("scope"), q.Get("state"),
		)
		if errMsg != "" {
			h.audit("authorize_denied", "invalid_request", ClientKindFromRedirect(q.Get("redirect_uri")), 0)
			h.renderConsent(w, http.StatusBadRequest, map[string]any{"Error": errMsg})
			return
		}
	} else {
		// Resuming after Google sign-in via the browser-bound pending cookie.
		c, err := r.Cookie(h.Sessions.CookieName(pendingCookieName))
		h.Sessions.SetCookie(w, pendingCookieName, "", -1)
		if err != nil || c.Value == "" {
			h.renderConsent(w, http.StatusBadRequest, map[string]any{"Error": "That sign-in request expired. Start sign-in again from your app."})
			return
		}
		p, err := h.Signer.VerifyPending(c.Value, h.now())
		if err != nil {
			h.renderConsent(w, http.StatusBadRequest, map[string]any{"Error": "That sign-in request expired or the server restarted. Start sign-in again from your app."})
			return
		}
		var errMsg string
		cl, req, errMsg = h.validateAuthorizeParams(
			r.Context(),
			p.ClientID, p.RedirectURI, "code", p.CodeChallenge, "S256", p.Resource, p.Scope, p.State,
		)
		if errMsg != "" {
			h.renderConsent(w, http.StatusBadRequest, map[string]any{"Error": errMsg})
			return
		}
	}

	sess := h.Sessions.CurrentSessionInfo(r.Context(), r)
	if sess == nil {
		// Not signed in to Google yet: store validated request in signed cookie and send to Google login.
		signed, err := h.Signer.Sign(PurposePending, req)
		if err != nil {
			h.renderConsent(w, http.StatusInternalServerError, map[string]any{"Error": "Could not start sign-in; try again."})
			return
		}
		h.Sessions.SetCookie(w, pendingCookieName, signed, int(pendingLife/time.Second))
		http.Redirect(w, r, "/auth/google/login", http.StatusFound)
		return
	}

	// Signed in: render explicit CSRF- and form-bound consent page (never auto-approve on GET).
	consent := ConsentPayload{
		CSRF:          sess.CSRF,
		ClientID:      req.ClientID,
		RedirectURI:   req.RedirectURI,
		CodeChallenge: req.CodeChallenge,
		Resource:      req.Resource,
		Scope:         req.Scope,
		State:         req.State,
		Exp:           h.now().Add(consentLife).Unix(),
	}
	reqSig, err := h.Signer.Sign(PurposeConsent, consent)
	if err != nil {
		h.renderConsent(w, http.StatusInternalServerError, map[string]any{"Error": "Could not prepare consent page; try again."})
		return
	}
	h.renderConsent(w, http.StatusOK, map[string]any{
		"Email":      sess.Email,
		"ClientName": SanitizeClientName(cl.ClientName),
		"Target":     TargetDescription(req.RedirectURI),
		"Resource":   req.Resource,
		"CSRF":       sess.CSRF,
		"ReqSig":     reqSig,
	})
}

func (h *Handler) authorizePost(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		h.renderConsent(w, http.StatusBadRequest, map[string]any{"Error": "Invalid form submission."})
		return
	}
	reqSig := r.PostFormValue("req_sig")
	payload, err := h.Signer.VerifyConsent(reqSig, h.now())
	if err != nil {
		h.renderConsent(w, http.StatusBadRequest, map[string]any{"Error": "That consent form expired or the server restarted. Start sign-in again from your app."})
		return
	}

	// Re-validate client and redirect URI from the form as fresh input.
	_, freshReq, errMsg := h.validateAuthorizeParams(
		r.Context(),
		payload.ClientID, payload.RedirectURI, "code", payload.CodeChallenge, "S256", payload.Resource, payload.Scope, payload.State,
	)
	if errMsg != "" {
		h.renderConsent(w, http.StatusBadRequest, map[string]any{"Error": errMsg})
		return
	}

	sess := h.Sessions.CurrentSessionInfo(r.Context(), r)
	if sess == nil {
		// Session expired while user sat on consent page: NEVER carry over approval.
		// Re-pack the fresh validated request and send through Google login so consent is shown again.
		signed, err := h.Signer.Sign(PurposePending, freshReq)
		if err != nil {
			h.renderConsent(w, http.StatusInternalServerError, map[string]any{"Error": "Could not restart sign-in."})
			return
		}
		h.Sessions.SetCookie(w, pendingCookieName, signed, int(pendingLife/time.Second))
		http.Redirect(w, r, "/auth/google/login", http.StatusSeeOther)
		return
	}

	// Both the posted csrf AND the csrf sealed inside req_sig must match this session.
	postedCSRF := r.PostFormValue("csrf")
	if subtle.ConstantTimeCompare([]byte(postedCSRF), []byte(sess.CSRF)) != 1 ||
		subtle.ConstantTimeCompare([]byte(payload.CSRF), []byte(sess.CSRF)) != 1 {
		h.renderConsent(w, http.StatusForbidden, map[string]any{"Error": "That form did not match your current session. Start sign-in again from your app."})
		return
	}

	clientKind := ClientKindFromRedirect(freshReq.RedirectURI)

	if r.PostFormValue("decision") != "allow" {
		h.audit("authorize_denied", "user_refused", clientKind, 0)
		h.redirectWithParams(w, r, freshReq.RedirectURI, url.Values{
			"error": {"access_denied"},
			"state": nonEmptySlice(freshReq.State),
			"iss":   {h.Cfg.PublicBaseURL},
		})
		return
	}

	rawCode, err := RandomHex(32)
	if err != nil {
		h.renderConsent(w, http.StatusInternalServerError, map[string]any{"Error": "Could not create sign-in code; try again."})
		return
	}
	now := h.now()
	if err := h.Store.CreateAuthCode(r.Context(), now, AuthCode{
		CodeHash:      HashSecret(rawCode),
		UserID:        sess.UserID,
		ClientID:      freshReq.ClientID,
		RedirectURI:   freshReq.RedirectURI,
		CodeChallenge: freshReq.CodeChallenge,
		Resource:      freshReq.Resource,
		Scope:         freshReq.Scope,
		ExpiresAt:     now.Add(CodeLifetime),
	}); err != nil {
		h.logDBError("authorize_create_code", err)
		h.renderConsent(w, http.StatusInternalServerError, map[string]any{"Error": "Could not save sign-in code; try again."})
		return
	}

	params := url.Values{
		"code": {rawCode},
		"iss":  {h.Cfg.PublicBaseURL},
	}
	if freshReq.State != "" {
		params.Set("state", freshReq.State)
	}
	h.redirectWithParams(w, r, freshReq.RedirectURI, params)
}

func nonEmptySlice(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

func (h *Handler) redirectWithParams(w http.ResponseWriter, r *http.Request, redir string, params url.Values) {
	u, err := url.Parse(redir)
	if err != nil {
		http.Error(w, "bad redirect", http.StatusBadRequest)
		return
	}
	q := u.Query()
	for k, vals := range params {
		for _, v := range vals {
			if v != "" {
				q.Set(k, v)
			}
		}
	}
	u.RawQuery = q.Encode()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// --- Token endpoint (authorization_code + refresh_token) ---

func (h *Handler) token(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		http.NotFound(w, r)
		return
	}
	if ok, wait := h.TokLimiter.Allow(ClientIPKey(r)); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(wait)))
		h.audit("rate_limited", "token_ip_limit", "other", 0)
		oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many token requests")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTokenBody)
	if err := r.ParseForm(); err != nil {
		h.audit("auth_failed", "bad_form", "other", 0)
		oauthError(w, http.StatusBadRequest, "invalid_request", "could not parse form body")
		return
	}
	grantType := r.PostFormValue("grant_type")
	clientID := r.PostFormValue("client_id")
	resource := r.PostFormValue("resource")

	if clientID == "" {
		h.audit("auth_failed", "missing_client_id", "other", 0)
		oauthError(w, http.StatusUnauthorized, "invalid_client", "missing client_id")
		return
	}
	if resource != "" && resource != h.ResourceURL() {
		h.audit("auth_failed", "foreign_resource", "other", 0)
		oauthError(w, http.StatusBadRequest, "invalid_target", "resource does not match this server")
		return
	}

	rawAccess, err := RandomHex(32)
	if err != nil {
		h.logDBError("token_random_access", err)
		h.tokenUnavailable(w)
		return
	}
	accessToken := AccessTokenPrefix + rawAccess
	now := h.now()

	expiresIn := int(AccessLifetime / time.Second)
	if h.AccessTTL > 0 {
		expiresIn = int(h.AccessTTL / time.Second)
	}

	switch grantType {
	case "authorization_code":
		code := r.PostFormValue("code")
		redir := r.PostFormValue("redirect_uri")
		verifier := r.PostFormValue("code_verifier")
		if !LooksLikeAuthCode(code) || redir == "" || verifier == "" {
			h.audit("auth_failed", "malformed_code", ClientKindFromRedirect(redir), 0)
			oauthError(w, http.StatusBadRequest, "invalid_grant", "missing or malformed authorization code parameters")
			return
		}
		rawRefresh, err := RandomHex(32)
		if err != nil {
			h.logDBError("token_random_refresh", err)
			h.tokenUnavailable(w)
			return
		}
		refreshToken := RefreshTokenPrefix + rawRefresh
		res, err := h.Store.ExchangeAuthCode(
			r.Context(), now,
			HashSecret(code), clientID, redir, resource, verifier,
			HashSecret(accessToken), HashSecret(refreshToken),
		)
		if err != nil {
			h.handleTokenError(w, err)
			return
		}
		for _, eg := range res.Evicted {
			h.audit("grant_evicted", "max_live_grants", eg.ClientKind, eg.ID)
		}
		h.audit("grant_issued", "authorization_code", res.ClientKind, res.GrantID)
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token":  accessToken,
			"token_type":    "Bearer",
			"expires_in":    expiresIn,
			"refresh_token": refreshToken,
			"scope":         res.Scope,
		}, true)

	case "refresh_token":
		rt := r.PostFormValue("refresh_token")
		if !LooksLikeRefreshToken(rt) {
			h.audit("auth_failed", "malformed_refresh_token", "other", 0)
			oauthError(w, http.StatusBadRequest, "invalid_grant", "malformed refresh_token")
			return
		}
		res, err := h.Store.RefreshToken(
			r.Context(), now,
			HashSecret(rt), clientID, resource,
			HashSecret(accessToken),
		)
		if err != nil {
			h.handleTokenError(w, err)
			return
		}
		h.audit("token_refreshed", "renewal", res.ClientKind, res.GrantID)
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token":  accessToken,
			"token_type":    "Bearer",
			"expires_in":    expiresIn,
			"refresh_token": rt,
			"scope":         res.Scope,
		}, true)

	default:
		h.audit("auth_failed", "unsupported_grant_type", "other", 0)
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
	}
}

func (h *Handler) logDBError(op string, err error) {
	if h.Logf != nil {
		h.Logf("mcp_oauth db_error op=%s err=%v", op, err)
	}
}

// tokenUnavailable returns 503 with Retry-After so MCP clients leave their
// shared credentials file intact during a transient database fault.
func (h *Handler) tokenUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "temporary server error; try again")
}

func (h *Handler) handleTokenError(w http.ResponseWriter, err error) {
	var rej *TokenRejectError
	if errors.As(err, &rej) {
		switch {
		case errors.Is(rej.Err, ErrInvalidClient):
			h.audit("auth_failed", rej.Reason, rej.ClientKind, rej.GrantID)
			oauthError(w, http.StatusUnauthorized, "invalid_client", "unknown client_id")
		case errors.Is(rej.Err, ErrInvalidTarget):
			h.audit("auth_failed", rej.Reason, rej.ClientKind, rej.GrantID)
			oauthError(w, http.StatusBadRequest, "invalid_target", "resource mismatch")
		case errors.Is(rej.Err, ErrCodeReplay):
			h.audit("code_replay_revoked", rej.Reason, rej.ClientKind, rej.GrantID)
			oauthError(w, http.StatusBadRequest, "invalid_grant", "authorization code already used")
		default:
			h.audit("auth_failed", rej.Reason, rej.ClientKind, rej.GrantID)
			oauthError(w, http.StatusBadRequest, "invalid_grant", "invalid, expired, or revoked credential")
		}
		return
	}
	switch {
	case errors.Is(err, ErrInvalidClient):
		h.audit("auth_failed", "unknown_client", "other", 0)
		oauthError(w, http.StatusUnauthorized, "invalid_client", "unknown client_id")
	case errors.Is(err, ErrInvalidTarget):
		h.audit("auth_failed", "foreign_resource", "other", 0)
		oauthError(w, http.StatusBadRequest, "invalid_target", "resource mismatch")
	case errors.Is(err, ErrInvalidGrant):
		h.audit("auth_failed", "invalid_grant", "other", 0)
		oauthError(w, http.StatusBadRequest, "invalid_grant", "invalid, expired, or revoked credential")
	default:
		h.logDBError("token", err)
		h.audit("server_error", "store_error", "other", 0)
		h.tokenUnavailable(w)
	}
}

// --- Revocation (RFC 7009 + /keys UI sign-out) ---

func (h *Handler) revoke(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxTokenBody)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "bad form")
		return
	}
	clientID := r.PostFormValue("client_id")
	tok := r.PostFormValue("token")
	if clientID == "" {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "missing client_id")
		return
	}
	if !LooksLikeAccessToken(tok) && !LooksLikeRefreshToken(tok) {
		// Verify client_id still exists (401 invalid_client if unknown), else RFC 7009 200 OK.
		cl, err := h.Store.GetClient(r.Context(), clientID)
		if err != nil {
			h.logDBError("revoke_get_client", err)
			oauthError(w, http.StatusInternalServerError, "server_error", "lookup failed")
			return
		}
		if cl == nil {
			oauthError(w, http.StatusUnauthorized, "invalid_client", "unknown client_id")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		return
	}
	gid, kind, revoked, err := h.Store.RevokeByToken(r.Context(), h.now(), HashSecret(tok), clientID)
	if errors.Is(err, ErrInvalidClient) {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "unknown client_id")
		return
	}
	if err != nil {
		h.logDBError("revoke_by_token", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "revoke failed")
		return
	}
	if revoked {
		h.audit("grant_revoked", "client_revoke", kind, gid)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) revokeGrantFromUI(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		http.NotFound(w, r)
		return
	}
	sess := h.checkUIPost(w, r)
	if sess == nil {
		return
	}
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err == nil && id > 0 {
		kind, ok, rerr := h.Store.RevokeGrantByUser(r.Context(), h.now(), id, sess.UserID)
		if rerr != nil {
			h.logDBError("revoke_grant_ui", rerr)
			http.Error(w, "could not sign app out", http.StatusInternalServerError)
			return
		}
		if ok {
			h.audit("grant_revoked", "user_keys_page", kind, id)
		}
	}
	http.Redirect(w, r, "/keys", http.StatusSeeOther)
}

func (h *Handler) revokeAllGrantsFromUI(w http.ResponseWriter, r *http.Request) {
	if !h.Enabled() {
		http.NotFound(w, r)
		return
	}
	sess := h.checkUIPost(w, r)
	if sess == nil {
		return
	}
	n, err := h.Store.RevokeAllGrantsByUser(r.Context(), h.now(), sess.UserID)
	if err != nil {
		h.logDBError("revoke_all_grants_ui", err)
		http.Error(w, "could not sign apps out", http.StatusInternalServerError)
		return
	}
	if n > 0 {
		h.audit("grant_revoked", fmt.Sprintf("user_revoke_all_%d", n), "other", 0)
	}
	http.Redirect(w, r, "/keys", http.StatusSeeOther)
}

func (h *Handler) checkUIPost(w http.ResponseWriter, r *http.Request) *SessionInfo {
	sess := h.Sessions.CurrentSessionInfo(r.Context(), r)
	if sess == nil {
		http.Redirect(w, r, "/keys", http.StatusSeeOther)
		return nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(r.PostFormValue("csrf")), []byte(sess.CSRF)) != 1 {
		http.Error(w, "the form expired; reload the page and try again", http.StatusForbidden)
		return nil
	}
	return sess
}
