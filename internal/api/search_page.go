package api

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strconv"

	"github.com/cpuchip/gospel-engine/internal/ratelimit"
	"github.com/cpuchip/gospel-engine/internal/search"
	"github.com/go-chi/chi/v5"
)

//go:embed web/search.html
var searchHTML string

//go:embed web/search.css
var searchCSS []byte

//go:embed web/search.js
var searchJS []byte

var (
	searchTmpl   = template.Must(template.New("search.html").Parse(searchHTML))
	searchCSSVer = shortAssetHash(searchCSS)
	searchJSVer  = shortAssetHash(searchJS)
)

func shortAssetHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}

const searchCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

// mountSearchPage mounts /search, its static assets, and the session-authenticated
// /search/api/* proxy routes. Bearer-token /api/* routes stay untouched.
func (s *Server) mountSearchPage(r chi.Router) {
	r.Get("/search", s.handleSearchPage)
	r.Get("/search/app.css", s.handleSearchCSS)
	r.Get("/search/app.js", s.handleSearchJS)

	r.Group(func(g chi.Router) {
		g.Use(s.sessionAPIMiddleware)
		g.Get("/search/api/filters", s.handleFilters)
		g.Get("/search/api/search", s.handleSearchPageSearch)
		g.Get("/search/api/get", s.handleSearchPageGet)
		g.Get("/search/api/related", s.handleSearchPageRelated)
		g.Get("/search/api/citations", s.handleCitations)
		g.Get("/search/api/strongs/define", s.handleStrongsDefine)
		g.Get("/search/api/strongs/search", s.handleStrongsSearch)
		g.Get("/search/api/strongs/verse", s.handleStrongsVerse)
	})
}

type searchPageResult struct {
	search.Result
	Excerpt string `json:"excerpt,omitempty"`
}

// handleSearchPageSearch serves /search/api/search: identical search ranking
// and raw snippet to /api/search, plus a cleaned ~300-rune excerpt built from
// the full text of the returned hits (leaving /api/search byte-for-byte intact).
func (s *Server) handleSearchPageSearch(w http.ResponseWriter, r *http.Request) {
	q, mode, results, semUnavailable, ok := s.runSearchQuery(w, r)
	if !ok {
		return
	}
	idsByType := map[string][]int64{}
	seen := map[string]map[int64]bool{}
	for _, res := range results {
		if res.SourceType == "scriptures" || res.SourceID == 0 {
			continue
		}
		if seen[res.SourceType] == nil {
			seen[res.SourceType] = map[int64]bool{}
		}
		if !seen[res.SourceType][res.SourceID] {
			seen[res.SourceType][res.SourceID] = true
			idsByType[res.SourceType] = append(idsByType[res.SourceType], res.SourceID)
		}
	}
	fullTexts := s.fetchFullTexts(r.Context(), idsByType)

	out := make([]searchPageResult, len(results))
	for i, res := range results {
		item := searchPageResult{Result: res}
		if res.SourceType == "scriptures" {
			item.Excerpt = res.Snippet
		} else if full := fullTexts[res.SourceType][res.SourceID]; full != "" {
			item.Excerpt = makeExcerpt(full, q, 300)
		} else {
			item.Excerpt = makeExcerpt(res.Snippet, q, 300)
		}
		out[i] = item
	}
	resp := map[string]any{
		"query":   q,
		"mode":    string(mode),
		"results": out,
	}
	if mode == search.ModeHybrid && semUnavailable {
		resp["semantic_unavailable"] = true
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSearchPageGet(w http.ResponseWriter, r *http.Request) {
	s.serveGet(w, r, cleanDisplayProse)
}

func (s *Server) handleSearchPageRelated(w http.ResponseWriter, r *http.Request) {
	s.serveRelated(w, r, true)
}

func (s *Server) handleSearchPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", searchCSP)

	if s.Signin == nil || !s.Signin.Enabled() {
		w.WriteHeader(http.StatusNotFound)
		_ = searchTmpl.Execute(w, map[string]any{
			"Disabled": true,
			"CSSVer":   searchCSSVer,
		})
		return
	}

	u := s.Signin.CurrentUser(r.Context(), r)
	if u == nil {
		// Signed out: render ONLY the sign-in screen, with no search form,
		// no script tag, no API paths, and no corpus text.
		next := "/search"
		if r.URL.RawQuery != "" {
			next = "/search?" + r.URL.RawQuery
		}
		w.WriteHeader(http.StatusOK)
		if err := searchTmpl.Execute(w, map[string]any{
			"SignedIn": false,
			"LoginURL": "/auth/google/login?next=" + url.QueryEscape(next),
			"CSSVer":   searchCSSVer,
		}); err != nil {
			log.Printf("search page render (signed out): %v", err)
		}
		return
	}

	w.WriteHeader(http.StatusOK)
	if err := searchTmpl.Execute(w, map[string]any{
		"SignedIn":  true,
		"Email":     u.Email,
		"CSRF":      u.CSRF,
		"RateLimit": s.Signin.RateLimit(),
		"CSSVer":    searchCSSVer,
		"JSVer":     searchJSVer,
	}); err != nil {
		log.Printf("search page render: %v", err)
	}
}

func (s *Server) handleSearchCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(searchCSS)
}

func (s *Server) handleSearchJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(searchJS)
}

// sessionAPIMiddleware gates /search/api/* by the Google sign-in session cookie,
// requires the X-Requested-With: gospel-search header (blocking cross-site
// non-CORS fetches), and enforces the same per-person 600 req/min rate limit as
// an API key using a disjoint negative bucket ID (-userID).
func (s *Server) sessionAPIMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")

		if s.Signin == nil || !s.Signin.Enabled() {
			http.Error(w, "sign-in is not configured", http.StatusNotFound)
			return
		}
		u := s.Signin.CurrentUser(r.Context(), r)
		if u == nil {
			http.Error(w, "sign in required", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("X-Requested-With") != "gospel-search" {
			http.Error(w, "missing request header", http.StatusForbidden)
			return
		}
		if s.Limiter != nil && u.UserID > 0 {
			ok, wait := s.Limiter.Allow(-u.UserID, s.Signin.RateLimit())
			if !ok {
				w.Header().Set("Retry-After", strconv.Itoa(ratelimit.RetryAfterSeconds(wait)))
				http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
