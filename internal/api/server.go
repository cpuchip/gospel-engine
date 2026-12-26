// Package api wires the HTTP handlers using chi.
package api

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cpuchip/gospel-engine/internal/auth"
	"github.com/cpuchip/gospel-engine/internal/citations"
	"github.com/cpuchip/gospel-engine/internal/config"
	"github.com/cpuchip/gospel-engine/internal/db"
	"github.com/cpuchip/gospel-engine/internal/embed"
	"github.com/cpuchip/gospel-engine/internal/indexer"
	"github.com/cpuchip/gospel-engine/internal/mcpoauth"
	"github.com/cpuchip/gospel-engine/internal/ratelimit"
	"github.com/cpuchip/gospel-engine/internal/search"
	"github.com/cpuchip/gospel-engine/internal/signin"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

//go:embed web/index.html
var indexHTML []byte

// Server holds the dependencies the handlers need.
type Server struct {
	Cfg       *config.Config
	DB        *db.DB
	Searcher  *search.Searcher
	Embed     *embed.Client      // always set (even when semantic is disabled for search); used for live health pings
	Indexer   *indexer.Indexer   // optional; required for /api/admin/reparse-speakers
	Limiter   *ratelimit.Limiter // per-key rate limits; nil disables them (main always sets one)
	Citations *citations.Client  // BYU Scripture Citation Index lookups; nil answers 503
	Signin    *signin.Handler    // Google sign-in, the key page and /privacy; nil serves none of them
	MCPOAuth  *mcpoauth.Handler  // MCP OAuth 2.1 endpoints (/.well-known/*, /oauth/*); nil or disabled answers 404
	Started   time.Time

	binSumMu    sync.Mutex
	binSumCache map[string]cachedBinSum
}

type cachedBinSum struct {
	size    int64
	modTime time.Time
	sum     string
}

// Router builds the full chi router.
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(xRealIPOnly)
	r.Use(redactingLogger) // chi's logger, with credentials and OAuth codes removed from the logged URL
	r.Use(middleware.Recoverer)
	r.Use(middleware.Timeout(60 * time.Second))

	// Public — no auth required.
	r.Get("/", s.handleIndex)
	r.Get("/api/health", s.handleHealth)
	r.Get("/api/version", s.handleVersion)
	r.Get("/download/{filename}", s.handleDownload)

	// Sign-in, the key page and the privacy notice: public pages, their own
	// session cookie, no bearer token.
	if s.Signin != nil {
		s.Signin.Mount(r)
	}
	s.mountSearchPage(r)

	// MCP OAuth 2.1 discovery, registration, consent, token and revocation
	// routes. When MCP_OAUTH is off every route answers 404.
	if s.MCPOAuth != nil {
		s.MCPOAuth.Mount(r)
	}

	// Authenticated API.
	r.Group(func(g chi.Router) {
		g.Use(auth.Middleware(s.DB, s.Cfg.DevMode, s.Limiter))
		g.Get("/api/search", s.handleSearch)
		g.Get("/api/filters", s.handleFilters)
		g.Get("/api/get", s.handleGet)
		g.Get("/api/list", s.handleList)
		g.Get("/api/related", s.handleRelated)
		g.Get("/api/citations", s.handleCitations)
		g.Get("/api/strongs/define", s.handleStrongsDefine)
		g.Get("/api/strongs/search", s.handleStrongsSearch)
		g.Get("/api/strongs/verse", s.handleStrongsVerse)
	})

	// Admin: authenticated AND an admin token. Ordinary tokens get 403 here.
	r.Group(func(g chi.Router) {
		g.Use(auth.Middleware(s.DB, s.Cfg.DevMode, s.Limiter))
		g.Use(auth.RequireAdmin(s.Cfg.DevMode))
		g.Post("/api/admin/tokens", s.handleCreateToken)
		g.Get("/api/admin/tokens", s.handleListTokens)
		g.Delete("/api/admin/tokens/{id}", s.handleRevokeToken)
		g.Post("/api/admin/reindex", s.handleReindex)
		g.Post("/api/admin/reparse-speakers", s.handleReparseSpeakers)
		g.Post("/api/admin/repair-references", s.handleRepairReferences)
		g.Post("/api/admin/rebuild-xrefs", s.handleRebuildXrefs)
		g.Post("/api/admin/rebuild-graph", s.handleRebuildGraph)
		g.Post("/api/admin/repair-embeddings", s.handleRepairEmbeddings)
	})

	return r
}

// ============================================================================
// / — landing page (embedded HTML, no auth)
// ============================================================================

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	_, _ = w.Write(indexHTML)
}

// ============================================================================
// /api/health
// ============================================================================

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	dbOK := true
	if err := s.DB.Pool.Ping(r.Context()); err != nil {
		dbOK = false
	}

	// Embedding status. `enabled` is the live gate that decides whether semantic
	// search runs for queries (false => keyword/hybrid still work, semantic
	// errors). `reachable` is an independent fresh ping of the backend right now.
	// If they disagree (reachable=true, enabled=false) the gate is stale but
	// self-healing: the next semantic/hybrid query re-probes and enables semantic
	// automatically — no restart needed.
	embedEnabled := s.Searcher != nil && s.Searcher.SemanticEnabled()
	embedReachable := false
	if s.Embed != nil {
		pingCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		embedReachable = s.Embed.Ping(pingCtx) == nil
		cancel()
	}

	out := map[string]any{
		"status":  "ok",
		"version": s.Cfg.Version,
		"uptime":  time.Since(s.Started).String(),
		"db_ok":   dbOK,
		"embedding": map[string]any{
			"enabled":   embedEnabled,
			"reachable": embedReachable,
			"model":     s.Cfg.EmbeddingModel,
		},
	}
	writeJSON(w, http.StatusOK, out)
}

// ============================================================================
// /api/version
// ============================================================================

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	binaries, sums := s.listMCPBinariesWithSHA256()
	writeJSON(w, http.StatusOK, map[string]any{
		"version":  s.Cfg.Version,
		"api":      "v1",
		"binaries": binaries,
		"sha256":   sums,
	})
}

// ============================================================================
// /api/search
// ============================================================================

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q, mode, results, semUnavailable, ok := s.runSearchQuery(w, r)
	if !ok {
		return
	}
	resp := map[string]any{
		"query":   q,
		"mode":    string(mode),
		"results": results,
	}
	if mode == search.ModeHybrid && semUnavailable {
		resp["semantic_unavailable"] = true
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) runSearchQuery(w http.ResponseWriter, r *http.Request) (string, search.Mode, []search.Result, bool, bool) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		http.Error(w, "missing q", http.StatusBadRequest)
		return "", "", nil, false, false
	}
	mode := search.Mode(strings.ToLower(r.URL.Query().Get("mode")))
	if mode == "" {
		mode = search.ModeHybrid // what Search runs when none is asked; echoed below
	}
	limitStr := r.URL.Query().Get("limit")
	limit, _ := strconv.Atoi(limitStr)

	var sources []search.Source
	for _, src := range strings.Split(r.URL.Query().Get("sources"), ",") {
		src = strings.TrimSpace(src)
		if src != "" {
			sources = append(sources, search.Source(src))
		}
	}

	var fromYear, toYear int
	if raw := strings.TrimSpace(r.URL.Query().Get("from_year")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 || v > 9999 {
			http.Error(w, fmt.Sprintf("invalid from_year %q: must be a year between 1 and 9999", raw), http.StatusBadRequest)
			return "", "", nil, false, false
		}
		fromYear = v
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("to_year")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 || v > 9999 {
			http.Error(w, fmt.Sprintf("invalid to_year %q: must be a year between 1 and 9999", raw), http.StatusBadRequest)
			return "", "", nil, false, false
		}
		toYear = v
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	results, semUnavailable, err := s.Searcher.SearchWithStatus(ctx, search.Options{
		Query:      q,
		Mode:       mode,
		Sources:    sources,
		Limit:      limit,
		Speaker:    r.URL.Query().Get("speaker"),
		Volume:     r.URL.Query().Get("volume"),
		Book:       r.URL.Query().Get("book"),
		Collection: r.URL.Query().Get("collection"),
		FromYear:   fromYear,
		ToYear:     toYear,
	})
	if err != nil {
		var filterErr *search.InvalidFilterError
		if errors.As(err, &filterErr) {
			http.Error(w, filterErr.Error(), http.StatusBadRequest)
			return "", "", nil, false, false
		}
		log.Printf("search failed (mode=%s): %v", mode, err)
		if mode == search.ModeSemantic {
			http.Error(w, "Search by meaning is not available right now. Try exact words instead.", http.StatusServiceUnavailable)
			return "", "", nil, false, false
		}
		http.Error(w, "Search failed. Try again in a moment.", http.StatusInternalServerError)
		return "", "", nil, false, false
	}
	return q, mode, results, semUnavailable, true
}

// ============================================================================
// /api/filters — available filter values (volumes/books, talk years, collections)
// ============================================================================

func (s *Server) handleFilters(w http.ResponseWriter, r *http.Request) {
	cat, err := s.Searcher.Filters(r.Context())
	if err != nil {
		http.Error(w, fmt.Sprintf("filters failed: %v", err), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, cat)
}

// ============================================================================
// /api/get?reference=1+Nephi+3:7   (single verse)
// /api/get?reference=D%26C+93:24-30 (verse range, capped at maxRangeVerses)
// /api/get?reference=Mosiah+4       (chapter)
// /api/get?ref=...                  (back-compat alias for reference=)
// /api/get?type=talk&id=42          (direct lookup by table id)
// ============================================================================

// maxRangeVerses caps verse-range responses so a stray "Genesis 1:1-1000"
// doesn't dump a whole chapter through the JSON encoder.
const maxRangeVerses = 50

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	s.serveGet(w, r, cleanMarkup)
}

func (s *Server) serveGet(w http.ResponseWriter, r *http.Request, cleaner func(string) string) {
	ref := strings.TrimSpace(r.URL.Query().Get("ref"))
	if ref == "" {
		// Accept the schema-correct name too. Server-side both work; agents
		// hit either depending on which doc page they read most recently.
		ref = strings.TrimSpace(r.URL.Query().Get("reference"))
	}
	typ := strings.TrimSpace(r.URL.Query().Get("type"))
	idStr := strings.TrimSpace(r.URL.Query().Get("id"))
	// cross_refs is opt-in (Phase 1.5c). Only meaningful for verse / range
	// responses; silently ignored for type=talk/manual/book and chapter-only
	// scripture lookups.
	crossRefs := r.URL.Query().Get("cross_refs") == "true"
	strongs := r.URL.Query().Get("strongs") == "true"
	clean := r.URL.Query().Get("format") == "clean"

	if ref != "" {
		s.getByReference(w, r, ref, crossRefs, strongs)
		return
	}
	if typ != "" && idStr != "" {
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil {
			http.Error(w, "bad id", http.StatusBadRequest)
			return
		}
		s.getByID(w, r, typ, id, clean, cleaner)
		return
	}
	http.Error(w, "provide either reference= or (type= and id=)", http.StatusBadRequest)
}

// verseRow is the per-verse payload returned in `verses[]`.
type verseRow struct {
	ID        int64  `json:"id"`
	Volume    string `json:"volume"`
	Book      string `json:"book"`
	Chapter   int    `json:"chapter"`
	Verse     int    `json:"verse"`
	Reference string `json:"reference"`
	Text      string `json:"text"`
	FilePath  string `json:"file_path"`
	WebURL    string `json:"web_url,omitempty"`
}

func (s *Server) getByReference(w http.ResponseWriter, r *http.Request, ref string, crossRefs, strongs bool) {
	parsed, ok := parseReference(ref)
	if !ok {
		http.Error(w, fmt.Sprintf("could not parse reference %q (try '1 Nephi 3:7', 'D&C 93:24-30', or 'Mosiah 4')", ref), http.StatusBadRequest)
		return
	}

	switch {
	case parsed.Verse > 0 && parsed.EndVerse > 0:
		s.getVerseRange(w, r, ref, parsed, crossRefs, strongs)
	case parsed.Verse > 0:
		s.getSingleVerse(w, r, ref, parsed, crossRefs, strongs)
	default:
		// Chapter-only refs skip cross_refs (out of scope per Phase 1.5c).
		s.getChapter(w, r, ref, parsed)
	}
}

// notFoundReason says which part of a parsed reference the library does not
// have ("Ether has 15 chapters", "Ether 12 has 27 verses"), so a caller can
// correct the reference instead of guessing which part was wrong. A 400 for
// an unparseable reference already says what it tried.
func (s *Server) notFoundReason(ctx context.Context, p parsedRef) string {
	name := indexer.BookDisplayName(p.Book)
	var chapters int
	if err := s.DB.Pool.QueryRow(ctx,
		`SELECT COALESCE(max(chapter), 0) FROM scriptures WHERE book = $1`, p.Book,
	).Scan(&chapters); err != nil || chapters == 0 {
		return name + " is not in the library"
	}
	if p.Chapter > chapters {
		return fmt.Sprintf("%s has %d chapters", name, chapters)
	}
	var verses int
	if err := s.DB.Pool.QueryRow(ctx,
		`SELECT COALESCE(max(verse), 0) FROM scriptures WHERE book = $1 AND chapter = $2`, p.Book, p.Chapter,
	).Scan(&verses); err != nil || verses == 0 {
		return fmt.Sprintf("%s %d is not in the library", name, p.Chapter)
	}
	if p.Verse > verses {
		return fmt.Sprintf("%s %d has %d verses", name, p.Chapter, verses)
	}
	if p.Verse == 0 {
		return fmt.Sprintf("%s %d is not in the library as a chapter", name, p.Chapter)
	}
	return fmt.Sprintf("%s %d:%d is not in the library", name, p.Chapter, p.Verse)
}

func (s *Server) getSingleVerse(w http.ResponseWriter, r *http.Request, queryRef string, p parsedRef, crossRefs, strongs bool) {
	row := s.DB.Pool.QueryRow(r.Context(),
		`SELECT id, volume, book, chapter, verse, reference, text, file_path
		 FROM scriptures WHERE book = $1 AND chapter = $2 AND verse = $3 LIMIT 1`,
		p.Book, p.Chapter, p.Verse)
	var v verseRow
	if err := row.Scan(&v.ID, &v.Volume, &v.Book, &v.Chapter, &v.Verse, &v.Reference, &v.Text, &v.FilePath); err != nil {
		http.Error(w, s.notFoundReason(r.Context(), p), http.StatusNotFound)
		return
	}
	v.WebURL = search.WebURLFromFilePath(v.FilePath)
	resp := map[string]any{
		"source_type":     "scriptures",
		"reference_query": queryRef,
		"verses":          []verseRow{v},
	}
	if crossRefs {
		xrefs, err := s.fetchCrossRefs(r.Context(), []verseRow{v})
		if err != nil {
			http.Error(w, fmt.Sprintf("cross_refs failed: %v", err), http.StatusInternalServerError)
			return
		}
		resp["cross_references"] = xrefs
	}
	if strongs && !s.addStrongs(w, r, resp, []verseRow{v}) {
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) getVerseRange(w http.ResponseWriter, r *http.Request, queryRef string, p parsedRef, crossRefs, strongs bool) {
	if p.EndVerse < p.Verse {
		http.Error(w, "end verse is before start verse", http.StatusBadRequest)
		return
	}
	if p.EndVerse-p.Verse+1 > maxRangeVerses {
		http.Error(w, fmt.Sprintf("verse range exceeds limit of %d verses", maxRangeVerses), http.StatusBadRequest)
		return
	}

	rows, err := s.DB.Pool.Query(r.Context(),
		`SELECT id, volume, book, chapter, verse, reference, text, file_path
		 FROM scriptures
		 WHERE book = $1 AND chapter = $2 AND verse BETWEEN $3 AND $4
		 ORDER BY verse`,
		p.Book, p.Chapter, p.Verse, p.EndVerse)
	if err != nil {
		http.Error(w, fmt.Sprintf("query failed: %v", err), http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	var verses []verseRow
	for rows.Next() {
		var v verseRow
		if err := rows.Scan(&v.ID, &v.Volume, &v.Book, &v.Chapter, &v.Verse, &v.Reference, &v.Text, &v.FilePath); err != nil {
			continue
		}
		v.WebURL = search.WebURLFromFilePath(v.FilePath)
		verses = append(verses, v)
	}
	if len(verses) == 0 {
		http.Error(w, s.notFoundReason(r.Context(), p), http.StatusNotFound)
		return
	}
	resp := map[string]any{
		"source_type":     "scriptures",
		"reference_query": queryRef,
		"verses":          verses,
	}
	if crossRefs {
		xrefs, err := s.fetchCrossRefs(r.Context(), verses)
		if err != nil {
			http.Error(w, fmt.Sprintf("cross_refs failed: %v", err), http.StatusInternalServerError)
			return
		}
		resp["cross_references"] = xrefs
	}
	if strongs && !s.addStrongs(w, r, resp, verses) {
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) getChapter(w http.ResponseWriter, r *http.Request, queryRef string, p parsedRef) {
	row := s.DB.Pool.QueryRow(r.Context(),
		`SELECT id, volume, book, chapter, title, full_content, file_path
		 FROM chapters WHERE book = $1 AND chapter = $2 LIMIT 1`,
		p.Book, p.Chapter)
	var (
		id                                         int64
		volume, book, title, fullContent, filePath string
		chapter                                    int
	)
	if err := row.Scan(&id, &volume, &book, &chapter, &title, &fullContent, &filePath); err != nil {
		http.Error(w, s.notFoundReason(r.Context(), p), http.StatusNotFound)
		return
	}
	chObj := map[string]any{
		"id":           id,
		"volume":       volume,
		"book":         book,
		"chapter":      chapter,
		"title":        title,
		"full_content": fullContent,
		"file_path":    filePath,
	}
	if u := search.WebURLFromFilePath(filePath); u != "" {
		chObj["web_url"] = u
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"source_type":     "chapters",
		"reference_query": queryRef,
		"chapter":         chObj,
	})
}

func (s *Server) getByID(w http.ResponseWriter, r *http.Request, typ string, id int64, clean bool, cleaner func(string) string) {
	var (
		query string
		out   = map[string]any{"source_type": typ, "id": id}
	)
	switch typ {
	case "scriptures":
		query = `SELECT volume, book, chapter, verse, reference, text, file_path FROM scriptures WHERE id=$1`
		var v0, v1, ref, text, fp string
		var ch, vs int
		if err := s.DB.Pool.QueryRow(r.Context(), query, id).Scan(&v0, &v1, &ch, &vs, &ref, &text, &fp); err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		out["volume"], out["book"], out["chapter"], out["verse"] = v0, v1, ch, vs
		out["reference"], out["text"], out["file_path"] = ref, text, fp
	case "talks":
		query = `SELECT year, month, speaker, title, content, file_path FROM talks WHERE id=$1`
		var year int
		var month, sp, ti, ct, fp string
		if err := s.DB.Pool.QueryRow(r.Context(), query, id).Scan(&year, &month, &sp, &ti, &ct, &fp); err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		out["year"], out["month"], out["speaker"], out["title"], out["content"], out["file_path"] = year, month, sp, ti, ct, fp
	case "manuals":
		var ti, ct, fp, coll string
		if err := s.DB.Pool.QueryRow(r.Context(),
			`SELECT collection_id, title, content, file_path FROM manuals WHERE id=$1`, id,
		).Scan(&coll, &ti, &ct, &fp); err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		out["collection"], out["title"], out["content"], out["file_path"] = coll, ti, ct, fp
	case "books":
		var coll, sec, ti, ct, fp string
		if err := s.DB.Pool.QueryRow(r.Context(),
			`SELECT collection, section, title, content, file_path FROM books WHERE id=$1`, id,
		).Scan(&coll, &sec, &ti, &ct, &fp); err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		out["collection"], out["section"], out["title"], out["content"], out["file_path"] = coll, sec, ti, ct, fp
	case "study_aids":
		var aidType, slug, ti, ct, fp string
		if err := s.DB.Pool.QueryRow(r.Context(),
			`SELECT aid_type, slug, title, content, file_path FROM study_aids WHERE id=$1`, id,
		).Scan(&aidType, &slug, &ti, &ct, &fp); err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		out["aid_type"], out["slug"], out["title"], out["content"], out["file_path"] = aidType, slug, ti, ct, fp
	default:
		http.Error(w, "unknown type", http.StatusBadRequest)
		return
	}
	// format=clean: the prose without footnote markers, anchors and link targets
	if ct, ok := out["content"].(string); ok && clean {
		if cleaner == nil {
			cleaner = cleanMarkup
		}
		out["content"], out["format"] = cleaner(ct), "clean"
	}
	if fp, ok := out["file_path"].(string); ok {
		if u := search.WebURLFromFilePath(fp); u != "" {
			out["web_url"] = u
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// ============================================================================
// /api/list?type=scriptures|talks|manuals|books&...
// ============================================================================

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	typ := r.URL.Query().Get("type")
	switch typ {
	case "scriptures":
		if rawVol := strings.TrimSpace(r.URL.Query().Get("volume")); rawVol != "" {
			volSlug, ok := search.NormalizeVolume(rawVol)
			if !ok {
				http.Error(w, fmt.Sprintf("unknown volume %q; valid volumes: %s", rawVol, search.ValidVolumesText()), http.StatusBadRequest)
				return
			}
			cat, err := s.Searcher.Filters(r.Context())
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			var books []search.BookInfo
			for _, v := range cat.Scriptures.Volumes {
				if v.Slug == volSlug {
					books = v.Books
					break
				}
			}
			if books == nil {
				books = []search.BookInfo{}
			}
			writeJSON(w, 200, map[string]any{
				"type":   "scriptures",
				"volume": volSlug,
				"name":   search.VolumeDisplayName(volSlug),
				"items":  books,
			})
			return
		}
		// volumes summary
		rows, err := s.DB.Pool.Query(r.Context(), `
			SELECT volume, COUNT(DISTINCT book) AS books, COUNT(*) AS verses
			FROM scriptures GROUP BY volume ORDER BY volume`)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer rows.Close()
		var items []map[string]any
		for rows.Next() {
			var v string
			var b, vs int
			if err := rows.Scan(&v, &b, &vs); err != nil {
				continue
			}
			items = append(items, map[string]any{"volume": v, "books": b, "verses": vs})
		}
		writeJSON(w, 200, map[string]any{"type": "scriptures", "items": items})
	case "filters":
		s.handleFilters(w, r)
	case "talks":
		rows, err := s.DB.Pool.Query(r.Context(), `
			SELECT year, month, COUNT(*) AS talks
			FROM talks GROUP BY year, month ORDER BY year DESC, month DESC`)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer rows.Close()
		var items []map[string]any
		for rows.Next() {
			var y, n int
			var m string
			if err := rows.Scan(&y, &m, &n); err != nil {
				continue
			}
			items = append(items, map[string]any{"year": y, "month": m, "talks": n})
		}
		writeJSON(w, 200, map[string]any{"type": "talks", "items": items})
	case "manuals":
		rows, err := s.DB.Pool.Query(r.Context(), `
			SELECT collection_id, COUNT(*) AS pages
			FROM manuals GROUP BY collection_id ORDER BY collection_id LIMIT 200`)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer rows.Close()
		var items []map[string]any
		for rows.Next() {
			var c string
			var n int
			if err := rows.Scan(&c, &n); err != nil {
				continue
			}
			items = append(items, map[string]any{"collection": c, "pages": n})
		}
		writeJSON(w, 200, map[string]any{"type": "manuals", "items": items})
	case "books":
		rows, err := s.DB.Pool.Query(r.Context(), `
			SELECT collection, COUNT(*) AS sections
			FROM books GROUP BY collection ORDER BY collection`)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer rows.Close()
		var items []map[string]any
		for rows.Next() {
			var c string
			var n int
			if err := rows.Scan(&c, &n); err != nil {
				continue
			}
			items = append(items, map[string]any{"collection": c, "sections": n})
		}
		writeJSON(w, 200, map[string]any{"type": "books", "items": items})
	case "study_aids":
		rows, err := s.DB.Pool.Query(r.Context(), `
			SELECT aid_type, COUNT(*) AS entries
			FROM study_aids GROUP BY aid_type ORDER BY aid_type`)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer rows.Close()
		var items []map[string]any
		for rows.Next() {
			var at string
			var n int
			if err := rows.Scan(&at, &n); err != nil {
				continue
			}
			items = append(items, map[string]any{"aid_type": at, "entries": n})
		}
		writeJSON(w, 200, map[string]any{"type": "study_aids", "items": items})
	case "":
		// Stats.
		stats := map[string]any{}
		_ = s.DB.Pool.QueryRow(r.Context(), `SELECT COUNT(*) FROM scriptures`).Scan(&stats)
		writeJSON(w, 200, map[string]any{"type": "stats", "stats": s.collectStats(r.Context())})
	default:
		http.Error(w, "unknown type", http.StatusBadRequest)
	}
}

func (s *Server) collectStats(ctx context.Context) map[string]int {
	stats := map[string]int{}
	for table, key := range map[string]string{
		"scriptures": "scriptures",
		"chapters":   "chapters",
		"talks":      "talks",
		"manuals":    "manuals",
		"books":      "books",
		"study_aids": "study_aids",
		"embeddings": "embeddings",
	} {
		var n int
		_ = s.DB.Pool.QueryRow(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n)
		stats[key] = n
	}
	return stats
}

// ============================================================================
// /download/gospel-mcp-{os}-{arch}
// ============================================================================

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	filename := chi.URLParam(r, "filename")
	if !strings.HasPrefix(filename, "gospel-mcp-") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	// Prevent path traversal.
	if strings.Contains(filename, "..") || strings.ContainsAny(filename, `/\`) {
		http.Error(w, "bad filename", http.StatusBadRequest)
		return
	}
	full := filepath.Join(s.Cfg.MCPBinariesPath, filename)
	http.ServeFile(w, r, full)
}

func (s *Server) listMCPBinariesWithSHA256() ([]string, map[string]string) {
	matches, _ := filepath.Glob(filepath.Join(s.Cfg.MCPBinariesPath, "gospel-mcp-*"))
	sort.Strings(matches)
	out := make([]string, 0, len(matches))
	sums := make(map[string]string, len(matches))
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		name := filepath.Base(m)
		out = append(out, name)
		sum, err := s.binarySHA256(m, info)
		if err != nil {
			log.Printf("version: hashing %s: %v", name, err)
			continue
		}
		sums[name] = sum
	}
	return out, sums
}

func (s *Server) binarySHA256(path string, info os.FileInfo) (string, error) {
	s.binSumMu.Lock()
	if c, ok := s.binSumCache[path]; ok && c.size == info.Size() && c.modTime.Equal(info.ModTime()) {
		s.binSumMu.Unlock()
		return c.sum, nil
	}
	s.binSumMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(h.Sum(nil))

	s.binSumMu.Lock()
	if s.binSumCache == nil {
		s.binSumCache = map[string]cachedBinSum{}
	}
	s.binSumCache[path] = cachedBinSum{size: info.Size(), modTime: info.ModTime(), sum: sum}
	s.binSumMu.Unlock()
	return sum, nil
}

// ============================================================================
// admin
// ============================================================================

type createTokenReq struct {
	ExternalUser  string `json:"external_user"`
	Name          string `json:"name"`
	RateLimit     int    `json:"rate_limit"`
	ExpiresInDays int    `json:"expires_in_days"`
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	var req createTokenReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	var exp *time.Time
	if req.ExpiresInDays > 0 {
		t := time.Now().UTC().Add(time.Duration(req.ExpiresInDays) * 24 * time.Hour)
		exp = &t
	}
	// Tokens minted over the API are never admin, whatever the request says.
	// Admin tokens come only from the bootstrap-token CLI inside the container.
	tok, raw, err := s.DB.CreateAPIToken(r.Context(), req.ExternalUser, req.Name, exp, req.RateLimit, false)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, 201, map[string]any{
		"token": tok,
		"raw":   raw, // shown once
	})
}

func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := s.DB.ListAPITokens(r.Context())
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, 200, map[string]any{"tokens": tokens})
}

func (s *Server) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	if err := s.DB.RevokeAPIToken(r.Context(), id); err != nil {
		http.Error(w, err.Error(), 404)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleReindex(w http.ResponseWriter, r *http.Request) {
	// Long-running — fire and forget; return 202. The actual work runs in a
	// background goroutine with a fresh context (the request context would be
	// canceled when the HTTP handler returns). Progress is logged; future work
	// could persist to a status table.
	if s.Indexer == nil {
		http.Error(w, "indexer not configured", http.StatusServiceUnavailable)
		return
	}
	if s.Indexer.Busy() {
		http.Error(w, "an index pass is already running", http.StatusConflict)
		return
	}
	force := r.URL.Query().Get("force") == "true"
	go func() {
		ctx := context.Background()
		if force {
			ctx = indexer.WithForce(ctx)
			log.Printf("reindex: starting (triggered by API, force=true)")
		} else {
			log.Printf("reindex: starting (triggered by API)")
		}
		res, err := s.Indexer.IndexAll(ctx)
		if err != nil {
			log.Printf("reindex: failed: %v", err)
			return
		}
		log.Printf("reindex: done scriptures=%d talks=%d manuals=%d study_aids=%d books=%d skipped=%d errors=%d",
			res.ScripturesIndexed, res.TalksIndexed, res.ManualsIndexed,
			res.StudyAidsIndexed, res.BooksIndexed, res.Skipped, res.Errors)
		// A reindex clears the embeddings of every row whose text changed;
		// embed them now rather than at the next restart.
		if s.Embed != nil && s.Cfg != nil && s.Cfg.BulkLoadEmbeds {
			pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			perr := s.Embed.Ping(pingCtx)
			cancel()
			if perr != nil {
				log.Printf("reindex: embed pass skipped: embedding server unavailable: %v", perr)
				return
			}
			eres, err := s.Indexer.EmbedAll(ctx, s.Embed)
			if errors.Is(err, indexer.ErrEmbedRunning) {
				log.Printf("reindex: embed pass skipped: one is already running; rows changed after it started wait for the next pass")
				return
			}
			if err != nil {
				log.Printf("reindex: embed pass error: %v", err)
			}
			if eres != nil {
				log.Printf("reindex: embed pass done verses=%d paragraphs=%d errors=%d (%s)",
					eres.Verses, eres.Paragraphs, eres.Errors, eres.Duration)
			}
		}
	}()
	w.WriteHeader(http.StatusAccepted)
	w.Write([]byte(`{"status":"started"}`))
}

// handleReparseSpeakers re-runs the talk-header parser against the on-disk
// markdown for every row in the talks table, updating speaker when the new
// value differs and is not a known-bad shape. Synchronous (the work is text
// parsing + small UPDATEs, ~5-10s for the full corpus). Returns counts.
func (s *Server) handleReparseSpeakers(w http.ResponseWriter, r *http.Request) {
	if s.Indexer == nil {
		http.Error(w, "indexer not configured", http.StatusServiceUnavailable)
		return
	}
	res, err := s.Indexer.ReparseSpeakers(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total":       res.Total,
		"changed":     res.Changed,
		"unchanged":   res.Unchanged,
		"failed":      res.Failed,
		"missing":     res.Missing,
		"duration_ms": res.Duration.Milliseconds(),
	})
}

// handleRepairReferences rewrites scriptures.reference from the current
// book-name map where it differs. Synchronous; one UPDATE per book.
func (s *Server) handleRepairReferences(w http.ResponseWriter, r *http.Request) {
	if s.Indexer == nil {
		http.Error(w, "indexer not configured", http.StatusServiceUnavailable)
		return
	}
	res, err := s.Indexer.RepairReferences(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"books":       res.Books,
		"changed":     res.Changed,
		"duration_ms": res.Duration.Milliseconds(),
	})
}

// handleRebuildXrefs replaces cross_references with a fresh parse of the
// library's chapter footnotes, in one transaction; a build that fails its
// checks leaves the table unchanged and answers 500 with the counts.
func (s *Server) handleRebuildXrefs(w http.ResponseWriter, r *http.Request) {
	if s.Indexer == nil {
		http.Error(w, "indexer not configured", http.StatusServiceUnavailable)
		return
	}
	sum, err := s.Indexer.RebuildCrossReferences(r.Context())
	body := map[string]any{}
	if sum != nil {
		body = map[string]any{
			"rows":              sum.Rows,
			"chapters":          sum.Chapters,
			"by_type":           sum.ByType,
			"skipped":           sum.Skipped,
			"unmatched_sources": sum.UnmatchedSources,
			"unmatched_targets": sum.UnmatchedTargets,
			"duration_ms":       sum.Duration.Milliseconds(),
		}
	}
	if err != nil {
		body["error"] = err.Error()
		writeJSON(w, http.StatusInternalServerError, body)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// handleRepairEmbeddings re-embeds every talk/manual/book row whose paragraph
// embeddings disagree with its text (partial, stale or shrunk) and every verse
// embedded from other text. Long-running: 202, with progress and the result in
// the log. ?dry=true logs the counts and changes nothing.
func (s *Server) handleRepairEmbeddings(w http.ResponseWriter, r *http.Request) {
	if s.Indexer == nil || s.Embed == nil {
		http.Error(w, "indexer or embedder not configured", http.StatusServiceUnavailable)
		return
	}
	dry := r.URL.Query().Get("dry") == "true"
	label := "embed repair"
	if dry {
		label = "embed repair (dry run)"
	}
	go func() {
		log.Printf("%s: starting (triggered by API)", label)
		res, err := s.Indexer.RepairEmbeddings(context.Background(), s.Embed, dry)
		if err != nil {
			log.Printf("%s: failed: %v", label, err)
			return
		}
		log.Printf("%s: done checked=%d partial=%d stale=%d shrunk=%d stale_verses=%d repaired=%d failed=%d",
			label, res.Checked, res.Partial, res.Stale, res.Shrunk, res.StaleVerses, res.Repaired, res.Failed)
	}()
	w.WriteHeader(http.StatusAccepted)
	w.Write([]byte(`{"status":"started"}`))
}

// handleRebuildGraph replaces graph_edges from the rows the index holds
// (cross_references, study_aids, talks, manuals), in one transaction.
func (s *Server) handleRebuildGraph(w http.ResponseWriter, r *http.Request) {
	if s.Indexer == nil {
		http.Error(w, "indexer not configured", http.StatusServiceUnavailable)
		return
	}
	sum, err := s.Indexer.RebuildGraph(r.Context())
	body := map[string]any{}
	if sum != nil {
		body = map[string]any{"edges": sum.Edges, "by_type": sum.ByType, "duration_ms": sum.Duration.Milliseconds()}
	}
	if err != nil {
		body["error"] = err.Error()
		writeJSON(w, http.StatusInternalServerError, body)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// ============================================================================
// helpers
// ============================================================================

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
