// Command gospel-engine is the hosted engine.ibeco.me server: PostgreSQL-backed
// gospel search with REST API, token auth, and MCP binary distribution.
package main

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cpuchip/gospel-engine/internal/api"
	"github.com/cpuchip/gospel-engine/internal/auth"
	"github.com/cpuchip/gospel-engine/internal/citations"
	"github.com/cpuchip/gospel-engine/internal/config"
	"github.com/cpuchip/gospel-engine/internal/db"
	"github.com/cpuchip/gospel-engine/internal/embed"
	"github.com/cpuchip/gospel-engine/internal/indexer"
	"github.com/cpuchip/gospel-engine/internal/mcpoauth"
	"github.com/cpuchip/gospel-engine/internal/mcpserver"
	"github.com/cpuchip/gospel-engine/internal/ratelimit"
	"github.com/cpuchip/gospel-engine/internal/search"
	"github.com/cpuchip/gospel-engine/internal/signin"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("fatal: %v", err)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	log.Printf("gospel-engine starting (version=%s, listen=%s, dev=%v)",
		cfg.Version, cfg.ListenAddr, cfg.DevMode)

	rootCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// --- Database ---
	connectCtx, connectCancel := context.WithTimeout(rootCtx, 30*time.Second)
	database, err := db.Open(connectCtx, cfg.DatabaseURL)
	connectCancel()
	if err != nil {
		return fmt.Errorf("db open: %w", err)
	}
	defer database.Close()
	log.Printf("db connected; schema migrations applied")

	// Nothing else alerts when no admin token exists: ibeco.me's token pages
	// would just start failing. Say it loudly at boot.
	adminCtx, adminCancel := context.WithTimeout(rootCtx, 5*time.Second)
	if n, err := database.CountLiveAdminTokens(adminCtx); err != nil {
		log.Printf("WARN: could not count admin tokens: %v", err)
	} else if n == 0 {
		log.Printf("WARN: no live admin tokens; /api/admin/* (token minting for ibeco.me, reindex) will refuse every caller. Mint one inside the container: gospel-engine bootstrap-token --admin --name <name>")
	} else {
		log.Printf("admin tokens: %d live", n)
	}
	adminCancel()

	// --- Embedding client (best-effort) ---
	// The client is always constructed and kept so /api/health can live-ping the
	// backend and the searcher can re-probe it. A startup ping decides whether
	// semantic search is enabled *now*: on failure the searcher gates semantic
	// off, but re-probes on a cadence (EMBED_REPROBE_SECONDS) and enables it
	// automatically once the backend recovers — no restart required.
	embedder := embed.New(cfg.EmbeddingURL, cfg.EmbeddingModel, cfg.EmbedRequestTimeo)
	if err := embedder.SetTaskPrefixes(cfg.EmbedTaskPrefixes); err != nil {
		return err
	}
	log.Printf("embedding task prefixes: %q (query %q, document %q)", cfg.EmbedTaskPrefixes, embedder.QueryPrefix, embedder.DocumentPrefix)
	pingCtx, pingCancel := context.WithTimeout(rootCtx, 5*time.Second)
	embedOK := embedder.Ping(pingCtx) == nil
	pingCancel()
	if embedOK {
		log.Printf("embedding server OK (model=%s)", cfg.EmbeddingModel)
	} else {
		log.Printf("WARN: embedding server unreachable at boot — keyword search works now; semantic will re-probe every %s and enable itself once the backend recovers (model=%s)", cfg.EmbedReprobe, cfg.EmbeddingModel)
	}

	// --- Indexer (always constructed; backgrounded only when configured) ---
	idx := indexer.New(database, cfg.GospelLibraryPath, cfg.BooksPath)
	idx.LogDir = cfg.LogDir
	idx.BooksCollections = cfg.BooksCollections

	if cfg.IndexOnStartup {
		go func() {
			log.Printf("indexer starting (gospel=%s, books=%s)", cfg.GospelLibraryPath, cfg.BooksPath)
			res, err := idx.IndexAll(rootCtx)
			if err != nil {
				log.Printf("indexer error: %v", err)
			}
			if res != nil {
				log.Printf("indexer done: scriptures=%d chapters=%d talks=%d manuals=%d books=%d skipped=%d errors=%d (%s)",
					res.ScripturesIndexed, res.ChaptersIndexed, res.TalksIndexed,
					res.ManualsIndexed, res.BooksIndexed, res.Skipped, res.Errors, res.Duration)
			}

			// --- Embedding pass (only if embedder is healthy and bulk loading is enabled) ---
			if embedOK && cfg.BulkLoadEmbeds {
				log.Printf("embed pass starting")
				eres, err := idx.EmbedAll(rootCtx, embedder)
				if err != nil {
					log.Printf("embed pass error: %v", err)
				}
				if eres != nil {
					log.Printf("embed pass done: verses=%d paragraphs=%d errors=%d (%s)",
						eres.Verses, eres.Paragraphs, eres.Errors, eres.Duration)
				}
			} else if !embedOK {
				log.Printf("embed pass skipped: embedding server unavailable")
			} else {
				log.Printf("embed pass skipped: BULK_LOAD_EMBEDDINGS=false")
			}
		}()
	}

	// --- HTTP server ---
	signinHandler := signin.New(database, signin.Config{
		ClientID: cfg.GoogleClientID, ClientSecret: cfg.GoogleClientSecret, RedirectURL: cfg.GoogleRedirectURL,
		CookieSecure: cfg.CookieSecure, Contact: cfg.CitationContact,
	})
	mcpOAuth := mcpoauth.New(mcpoauth.Config{
		Enabled:        cfg.MCPOAuth,
		PublicBaseURL:  cfg.PublicBaseURL,
		ExtraRedirects: cfg.MCPOAuthExtraRedirects,
	}, mcpoauth.NewPGStore(database), signinSessionAdapter{signinHandler})
	if mcpOAuth.Enabled() {
		signinHandler.PostLoginTarget = mcpOAuth.PostLoginTarget
		signinHandler.ListOAuthGrants = func(ctx context.Context, userID int64) ([]signin.OAuthGrantRow, error) {
			return formatOAuthGrants(ctx, mcpOAuth, userID)
		}
		log.Printf("mcp_oauth enabled=true")
	} else if !cfg.MCPOAuth {
		log.Printf("mcp_oauth enabled=false reason=flag_off")
	} else {
		var missing []string
		if !signinHandler.Enabled() {
			missing = append(missing, "missing_google_signin")
		}
		if cfg.PublicBaseURL == "" {
			missing = append(missing, "missing_public_base_url")
		}
		log.Printf("mcp_oauth enabled=false reason=%s", strings.Join(missing, ","))
	}

	srv := &api.Server{
		Cfg:       cfg,
		DB:        database,
		Searcher:  search.NewSearcher(database, embedder, embedOK, cfg.EmbedReprobe, cfg.LinkMode, cfg.GospelLibraryPath),
		Embed:     embedder,
		Indexer:   idx,
		Limiter:   ratelimit.New(),
		Citations: citations.New(cfg.CitationContact, cfg.Version),
		Signin:    signinHandler,
		MCPOAuth:  mcpOAuth,
		Started:   time.Now(),
	}
	apiRouter := srv.Router()

	// MCP-over-HTTP at /mcp (streamable HTTP) — lets a remote bridge dial
	// gospel-engine directly, exa-search / dnd-tools style, with no local
	// stdio binary. Tools proxy in-process to the same router above, so
	// semantic search and all JSON shapes match the REST API exactly. The
	// endpoint accepts a live stdy_ API token, the legacy GOSPEL_MCP_KEY, or
	// (when MCP_OAUTH=true) an OAuth Bearer mcp_at_ access token.
	mcpSrv := mcpserver.New(apiRouter, cfg.Version)
	mcpKey := os.Getenv("GOSPEL_MCP_KEY")
	if mcpKey == "" {
		log.Printf("MCP-over-HTTP enabled at /mcp (stdy_ API tokens only; legacy GOSPEL_MCP_KEY unset)")
	} else {
		log.Printf("MCP-over-HTTP enabled at /mcp (key-gated: stdy_ API tokens or legacy GOSPEL_MCP_KEY)")
	}
	validateToken := func(ctx context.Context, raw string) (*db.APIToken, error) {
		tok, err := database.ValidateAPIToken(ctx, raw)
		if err != nil || tok == nil {
			return nil, err
		}
		database.TouchAPITokenIfStale(tok)
		return tok, nil
	}
	rootHandler := mountMCPWithOAuth(apiRouter, mcpSrv.HTTPHandler(), mcpKey, validateToken, mcpOAuth, srv.Limiter)

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           rootHandler,
		ReadHeaderTimeout: 10 * time.Second,
		// ReadTimeout bounds a stalled request body; Go clears the read deadline
		// once the body is read, so long-lived MCP streams are unaffected.
		ReadTimeout: 30 * time.Second,
		IdleTimeout: 120 * time.Second,
	}

	// Shutdown plumbing.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Printf("shutting down...")
		ctx, c := context.WithTimeout(context.Background(), 15*time.Second)
		defer c()
		_ = httpSrv.Shutdown(ctx)
		cancel()
	}()

	log.Printf("listening on %s", cfg.ListenAddr)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("listen: %w", err)
	}
	return nil
}

// maxMCPBody caps an MCP request body. JSON-RPC messages here are a few KB.
const maxMCPBody = 1 << 20

// tokenValidator returns the live (unrevoked, unexpired) API token raw names,
// or nil when there is none. A non-nil error means the lookup failed, not that
// the token is invalid.
type tokenValidator func(ctx context.Context, raw string) (*db.APIToken, error)

// signinSessionAdapter bridges signin.Handler to mcpoauth.SessionProvider.
type signinSessionAdapter struct {
	h *signin.Handler
}

func (a signinSessionAdapter) Enabled() bool {
	return a.h != nil && a.h.Enabled()
}

func (a signinSessionAdapter) CurrentSessionInfo(ctx context.Context, r *http.Request) *mcpoauth.SessionInfo {
	if a.h == nil {
		return nil
	}
	u := a.h.CurrentUser(ctx, r)
	if u == nil {
		return nil
	}
	return &mcpoauth.SessionInfo{
		UserID: u.UserID,
		Sub:    u.Sub,
		Email:  u.Email,
		CSRF:   u.CSRF,
	}
}

func (a signinSessionAdapter) CookieName(name string) string {
	return a.h.CookieName(name)
}

func (a signinSessionAdapter) SetCookie(w http.ResponseWriter, name, value string, maxAge int) {
	a.h.SetCookie(w, name, value, maxAge)
}

func formatOAuthGrants(ctx context.Context, h *mcpoauth.Handler, userID int64) ([]signin.OAuthGrantRow, error) {
	grants, err := h.Store.ListGrantsByUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if h.Now != nil {
		now = h.Now()
	}
	rows := make([]signin.OAuthGrantRow, 0, len(grants))
	for _, g := range grants {
		lastActivity := g.CreatedAt
		if g.LastUsedAt != nil && g.LastUsedAt.After(lastActivity) {
			lastActivity = *g.LastUsedAt
		}
		idleExp := lastActivity.Add(mcpoauth.RefreshLifetime)
		effectiveExp := g.ExpiresAt
		if idleExp.Before(effectiveExp) {
			effectiveExp = idleExp
		}
		rw := signin.OAuthGrantRow{
			ID:       g.ID,
			Name:     g.ClientName,
			Target:   g.RedirectHost,
			Created:  g.CreatedAt.UTC().Format("2006-01-02"),
			LastUsed: "never",
			Expires:  effectiveExp.UTC().Format("2006-01-02"),
			Status:   "live",
			Live:     true,
		}
		if g.LastUsedAt != nil {
			rw.LastUsed = g.LastUsedAt.UTC().Format("2006-01-02 15:04 UTC")
		}
		if !effectiveExp.After(now) {
			rw.Status, rw.Live = "expired", false
		}
		if g.RevokedAt != nil {
			rw.Status, rw.Live = "signed out", false
		}
		rows = append(rows, rw)
	}
	return rows, nil
}

// mcpOAuthGate is the narrow interface mountMCPWithOAuth needs from mcpoauth.Handler.
type mcpOAuthGate interface {
	Enabled() bool
	ResourceMetadataURL() string
	ValidateAccessToken(ctx context.Context, raw string) (*mcpoauth.Grant, error)
	SpendGrant(w http.ResponseWriter, grantID int64) bool
}

// mountMCP returns a handler that routes /mcp* to the streamable-HTTP MCP
// handler and everything else to the API router. Existing API-key behavior is
// preserved unchanged; see mountMCPWithOAuth for optional MCP OAuth 2.1 support.
func mountMCP(apiRouter, mcpHandler http.Handler, key string, validate tokenValidator, lim *ratelimit.Limiter) http.Handler {
	return mountMCPWithOAuth(apiRouter, mcpHandler, key, validate, nil, lim)
}

// mountMCPWithOAuth routes /mcp* to mcpHandler after validating either:
//   - a query parameter ?key=... (legacy GOSPEL_MCP_KEY or live stdy_ API token;
//     OAuth access tokens are never accepted in the URL, and invalid ?key= always
//     answers plain 401 without WWW-Authenticate),
//   - Authorization: Bearer <legacy key or stdy_ token> (invalid answers plain
//     401 without WWW-Authenticate), or
//   - when oauthGate is enabled, Authorization: Bearer mcp_at_... (invalid/expired
//     answers 401 with Cache-Control: no-store and WWW-Authenticate error="invalid_token").
//
// An unauthenticated request to /mcp answers 401 with Cache-Control: no-store
// and WWW-Authenticate: Bearer resource_metadata="..." when oauthGate is
// enabled, or plain 401 when disabled.
func mountMCPWithOAuth(apiRouter, mcpHandler http.Handler, key string, validate tokenValidator, oauthGate mcpOAuthGate, lim *ratelimit.Limiter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" && !strings.HasPrefix(r.URL.Path, "/mcp/") {
			apiRouter.ServeHTTP(w, r)
			return
		}
		serveMCP := func() {
			// The MCP library reads whole request bodies; cap them.
			r.Body = http.MaxBytesReader(w, r.Body, maxMCPBody)
			mcpHandler.ServeHTTP(w, r)
		}
		oauthOn := oauthGate != nil && oauthGate.Enabled()

		if qKey := r.URL.Query().Get("key"); qKey != "" {
			switch {
			case key != "" && subtle.ConstantTimeCompare([]byte(qKey), []byte(key)) == 1:
				serveMCP()
				return
			case validate != nil && db.LooksLikeAPIToken(qKey):
				tok, err := validate(r.Context(), qKey)
				if err != nil {
					http.Error(w, `{"error":"auth lookup failed"}`, http.StatusInternalServerError)
					return
				}
				if tok != nil {
					if !auth.Spend(w, lim, tok) {
						http.Error(w, `{"error":"rate limit exceeded"}`, http.StatusTooManyRequests)
						return
					}
					serveMCP()
					return
				}
			}
			// Explicit ?key= never receives WWW-Authenticate.
			http.Error(w, `{"error":"missing or invalid key"}`, http.StatusUnauthorized)
			return
		}

		var bearer string
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			bearer = strings.TrimSpace(h[len("Bearer "):])
		}
		switch {
		case bearer == "":
			if oauthOn {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s"`, oauthGate.ResourceMetadataURL()))
				http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
				return
			}
			http.Error(w, `{"error":"missing or invalid key"}`, http.StatusUnauthorized)
			return
		case key != "" && subtle.ConstantTimeCompare([]byte(bearer), []byte(key)) == 1:
			serveMCP()
			return
		case validate != nil && db.LooksLikeAPIToken(bearer):
			tok, err := validate(r.Context(), bearer)
			if err != nil {
				http.Error(w, `{"error":"auth lookup failed"}`, http.StatusInternalServerError)
				return
			}
			if tok != nil {
				if !auth.Spend(w, lim, tok) {
					http.Error(w, `{"error":"rate limit exceeded"}`, http.StatusTooManyRequests)
					return
				}
				serveMCP()
				return
			}
			http.Error(w, `{"error":"missing or invalid key"}`, http.StatusUnauthorized)
			return
		case oauthOn && mcpoauth.LooksLikeAccessToken(bearer):
			grant, err := oauthGate.ValidateAccessToken(r.Context(), bearer)
			if err != nil {
				http.Error(w, `{"error":"auth lookup failed"}`, http.StatusInternalServerError)
				return
			}
			if grant != nil {
				if !oauthGate.SpendGrant(w, grant.ID) {
					http.Error(w, `{"error":"rate limit exceeded"}`, http.StatusTooManyRequests)
					return
				}
				serveMCP()
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer error="invalid_token", resource_metadata="%s"`, oauthGate.ResourceMetadataURL()))
			http.Error(w, `{"error":"invalid or expired token"}`, http.StatusUnauthorized)
			return
		default:
			http.Error(w, `{"error":"missing or invalid key"}`, http.StatusUnauthorized)
			return
		}
	})
}
