package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/cpuchip/gospel-engine/internal/citations"
	"github.com/cpuchip/gospel-engine/internal/config"
	"github.com/cpuchip/gospel-engine/internal/db"
	"github.com/cpuchip/gospel-engine/internal/embed"
	"github.com/cpuchip/gospel-engine/internal/ratelimit"
	"github.com/cpuchip/gospel-engine/internal/search"
	"github.com/cpuchip/gospel-engine/internal/signin"
	"github.com/cpuchip/gospel-engine/internal/testdb"
	"github.com/pgvector/pgvector-go"
)

func TestSearchPageSignedOutAndAssets(t *testing.T) {
	// 1. Sign-in disabled: /search answers 404 with no app script or search form.
	srvDisabled := &Server{Cfg: &config.Config{}}
	rDisabled := srvDisabled.Router()
	rec := httptest.NewRecorder()
	rDisabled.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled /search: status %d, want 404", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "/search/app.js") || strings.Contains(rec.Body.String(), "form-search") {
		t.Errorf("disabled /search leaked app markup")
	}

	// 2. Sign-in enabled, visitor signed out: ONLY the sign-in screen.
	h := signin.New(nil, signin.Config{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "https://engine.example/auth/google/callback",
	})
	srv := &Server{Cfg: &config.Config{}, Signin: h}
	r := srv.Router()

	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?q=faith&mode=keyword", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("signed-out /search: status %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Sign in with Google") {
		t.Errorf("signed-out /search missing sign-in link")
	}
	wantNext := url.QueryEscape("/search?q=faith&mode=keyword")
	if !strings.Contains(body, "/auth/google/login?next="+wantNext) {
		t.Errorf("signed-out /search did not preserve bookmark URL in login link: %s", body)
	}
	for _, forbidden := range []string{"<script", "app.js", "form-search", "/search/api/", "data-panel"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("signed-out /search leaked %q", forbidden)
		}
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("missing strict CSP header: %q", csp)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}

	if !strings.Contains(body, "/search/app.css?v=") {
		t.Errorf("signed-out /search missing versioned app.css URL")
	}
	// Privacy page reflects search use and both five-minute cookies.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/privacy", nil))
	priv := rec.Body.String()
	if !strings.Contains(priv, "search on this site") || !strings.Contains(priv, "two that last five minutes") {
		t.Errorf("/privacy missing updated search/cookie disclosure")
	}

	// Unused /search/api/list is not mounted.
	reqList := httptest.NewRequest(http.MethodGet, "/search/api/list", nil)
	reqList.Header.Set("X-Requested-With", "gospel-search")
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, reqList)
	if rec.Code != http.StatusNotFound {
		t.Errorf("/search/api/list status %d, want 404", rec.Code)
	}

	// 3. Signed-out /search/api/* must answer 401.
	for _, path := range []string{
		"/search/api/filters",
		"/search/api/search?q=faith",
		"/search/api/get?reference=John+3:16",
		"/search/api/related?reference=John+3:16",
		"/search/api/citations?reference=John+3:16",
		"/search/api/strongs/define?number=G26",
		"/search/api/strongs/search?word=love",
		"/search/api/strongs/verse?reference=John+3:16",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Requested-With", "gospel-search")
		rec = httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("signed-out %s: status %d, want 401", path, rec.Code)
		}
	}

	// 4. Static JS asset must never use unsafe HTML sinks.
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/search/app.js: status %d", rec.Code)
	}
	js := rec.Body.String()
	for _, sink := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval("} {
		if strings.Contains(js, sink) {
			t.Errorf("/search/app.js contains forbidden sink %q", sink)
		}
	}
}

func TestSearchPageEndToEndAgainstPostgres(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = d.Pool.Exec(context.Background(), `
			TRUNCATE scriptures, chapters, talks, manuals, books, study_aids, embeddings,
			         cross_references, graph_edges, kjv_words, strongs_lexicon, sessions, users RESTART IDENTITY CASCADE;
			DELETE FROM api_tokens WHERE external_user LIKE 'google:%';
		`)
		d.Close()
	}()
	if _, err := d.Pool.Exec(ctx, `
		TRUNCATE scriptures, chapters, talks, manuals, books, study_aids, embeddings,
		         cross_references, graph_edges, kjv_words, strongs_lexicon, sessions, users RESTART IDENTITY CASCADE;
		DELETE FROM api_tokens WHERE external_user LIKE 'google:%';
	`); err != nil {
		t.Fatal(err)
	}

	// Fake embedding server: rejects queries longer than 40 characters (400)
	// while staying healthy for Ping (/models) and short queries.
	qVec := make([]float32, 768)
	qVec[0] = 1
	embSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/models" || r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "test"}}})
			return
		}
		var body struct {
			Input any `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if s, ok := body.Input.(string); ok && len(s) > 40 {
			http.Error(w, "input too long", http.StatusBadRequest)
			return
		}
		if arr, ok := body.Input.([]any); ok && len(arr) > 0 {
			if s, ok := arr[0].(string); ok && len(s) > 40 {
				http.Error(w, "input too long", http.StatusBadRequest)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"embedding": qVec}}})
	}))
	defer embSrv.Close()

	// Fake Google OAuth server.
	googleSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok-1"})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub": "sub-search-user", "email": "reader@example.org", "email_verified": true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer googleSrv.Close()

	// Fake BYU citations server.
	byuSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<ul><li><a href="#" onclick="getTalk(991, '1989-O:54')">1989-O:54, Elder Sample, Light and Truth</a></li></ul>`)
	}))
	defer byuSrv.Close()
	byuClient := citations.New("test@example.org", "test")
	byuClient.BaseURL = byuSrv.URL

	// Seed one verse, chapter, talk, book, xref, graph edge, and Strong's row.
	var vID, talkID, bookID int64
	if err := d.Pool.QueryRow(ctx,
		`INSERT INTO scriptures (volume, book, chapter, verse, reference, text, file_path)
		 VALUES ('nt', 'john', 3, 16, 'John 3:16', 'For God so loved the world that he gave his only begotten Son.', 'eng/scriptures/nt/john/3.md')
		 RETURNING id`,
	).Scan(&vID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx,
		`INSERT INTO chapters (volume, book, chapter, title, full_content, file_path)
		 VALUES ('nt', 'john', 3, 'John 3', '16 For God so loved the world.', 'eng/scriptures/nt/john/3.md')`,
	); err != nil {
		t.Fatal(err)
	}
	if err := d.Pool.QueryRow(ctx,
		`INSERT INTO talks (year, month, speaker, title, content, file_path)
		 VALUES (2024, '10', 'Elder Sample', 'Love Abiding', E'Of the Quorum of the Twelve Apostles\n\n![Elder Sample](https://www.churchofjesuschrist.org/imgs/sample)\n\nGod **loved** the world<sup>[1](#fn-1)</sup> and gave his Son.', 'eng/general-conference/2024/10/sample.md')
		 RETURNING id`,
	).Scan(&talkID); err != nil {
		t.Fatal(err)
	}
	if err := d.Pool.QueryRow(ctx,
		`INSERT INTO books (collection, section, title, content, file_path)
		 VALUES ('lectures-on-faith', '1', 'Lecture 1', E'# Faith Defined\n\n## Lecture First\n\n<a id="1"></a>**1.** Faith is the first principle of revealed religion.', 'books/lectures-on-faith/1.md')
		 RETURNING id`,
	).Scan(&bookID); err != nil {
		t.Fatal(err)
	}
	vec := pgvector.NewVector(qVec)
	for _, e := range []struct {
		typ string
		id  int64
		txt string
	}{
		{"scriptures", vID, "For God so loved the world"},
		{"talks", talkID, "God loved the world"},
		{"books", bookID, "Faith is the first principle"},
	} {
		if _, err := d.Pool.Exec(ctx,
			`INSERT INTO embeddings (source_type, source_id, layer, content, embedding) VALUES ($1, $2, 'p0', $3, $4)`,
			e.typ, e.id, e.txt, vec,
		); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Pool.Exec(ctx,
		`INSERT INTO cross_references (source_volume, source_book, source_chapter, source_verse, target_volume, target_book, target_chapter, target_verse, reference_type)
		 VALUES ('nt', 'john', 3, 16, 'nt', 'john', 3, 16, 'verse')`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx,
		`INSERT INTO graph_edges (src, dst, edge_type, reverse) VALUES
		 ('v:nt/john/3:16', 't:1#2', 'talk_cite', true),
		 ('t:1#2', 'v:nt/john/3:16', 'talk_cite', false)`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx,
		`INSERT INTO strongs_lexicon (number, lang, lemma, translit, pron, strongs_def, kjv_def, derivation, step_gloss, step_def)
		 VALUES ('G25', 'greek', 'ἀγαπάω', 'agapáō', 'ag-ap-ah-o', 'to love', 'love', 'from G26', 'to love', 'love deeply')`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx,
		`INSERT INTO kjv_words (volume, book, chapter, verse, position, word, numbers)
		 VALUES ('nt', 'john', 3, 16, 1, 'loved', ARRAY['G25'])`,
	); err != nil {
		t.Fatal(err)
	}

	// Mint an API key for the same user to prove the search page NEVER leaks it.
	tok, rawKey, err := d.CreateOwnedAPIToken(ctx, "google:sub-search-user", "my-key", nil, 600, 10)
	if err != nil {
		t.Fatal(err)
	}

	h := signin.New(d, signin.Config{ClientID: "cid", ClientSecret: "csec", CookieSecure: false})
	h.AuthURL = googleSrv.URL + "/auth"
	h.TokenURL = googleSrv.URL + "/token"
	h.UserInfoURL = googleSrv.URL + "/userinfo"
	limiter := ratelimit.New()
	searcher := search.NewSearcher(d, embed.New(embSrv.URL, "test", 5*time.Second), true, time.Minute, "both", "")
	s := &Server{
		Cfg:       &config.Config{},
		DB:        d,
		Searcher:  searcher,
		Limiter:   limiter,
		Citations: byuClient,
		Signin:    h,
	}
	site := httptest.NewServer(s.Router())
	defer site.Close()
	h.Cfg.RedirectURL = site.URL + "/auth/google/callback"

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if strings.HasPrefix(req.URL.String(), googleSrv.URL) {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}

	// Sign in from /search?speaker=Russell+M.+Nelson (with dots!) and confirm callback returns there.
	wantDest := "/search?speaker=Russell+M.+Nelson"
	resp, err := client.Get(site.URL + "/auth/google/login?next=" + url.QueryEscape(wantDest))
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := url.Parse(resp.Header.Get("Location"))
	resp.Body.Close()

	resp, err = client.Get(site.URL + "/auth/google/callback?" + url.Values{"state": {loc.Query().Get("state")}, "code": {"ok"}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	pageBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	page := string(pageBytes)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("after callback: status %d", resp.StatusCode)
	}
	if gotPath := resp.Request.URL.Path + "?" + resp.Request.URL.RawQuery; gotPath != wantDest {
		t.Errorf("post-login URL = %q, want %q", gotPath, wantDest)
	}
	if !strings.Contains(page, "reader@example.org") || !strings.Contains(page, "/search/app.js?v=") {
		t.Errorf("signed-in /search missing email or versioned app.js")
	}
	if strings.Contains(page, rawKey) || strings.Contains(page, db.TokenPrefix) {
		t.Errorf("signed-in /search leaked API key material")
	}

	// Session API without X-Requested-With must be 403.
	resp, err = client.Get(site.URL + "/search/api/filters")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("/search/api/filters without header: status %d, want 403", resp.StatusCode)
	}

	apiCall := func(path string) (int, map[string]any, http.Header) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, site.URL+path, nil)
		req.Header.Set("X-Requested-With", "gospel-search")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out, resp.Header
	}

	// Exercise every /search/api/* tool.
	if code, _, _ := apiCall("/search/api/filters"); code != 200 {
		t.Fatalf("filters: %d", code)
	}
	for _, mode := range []string{"hybrid", "keyword", "semantic"} {
		code, data, _ := apiCall("/search/api/search?q=loved&mode=" + mode)
		if code != 200 {
			t.Fatalf("search %s: %d", mode, code)
		}
		if res, _ := data["results"].([]any); len(res) == 0 {
			t.Errorf("search %s returned 0 results", mode)
		}
	}
	// Reference with cross_refs + strongs includes web_url.
	code, data, _ := apiCall("/search/api/get?reference=John+3:16&cross_refs=true&strongs=true")
	if code != 200 {
		t.Fatalf("get verse: %d", code)
	}
	verses, _ := data["verses"].([]any)
	if len(verses) != 1 {
		t.Fatalf("get verse count = %d", len(verses))
	}
	if webURL, _ := verses[0].(map[string]any)["web_url"].(string); !strings.HasPrefix(webURL, "https://www.churchofjesuschrist.org/") {
		t.Errorf("get verse web_url = %q", webURL)
	}
	// /search/api/search returns clean excerpt (no raw markdown/images/anchors),
	// while /api/search keeps raw snippet byte-for-byte unchanged with no excerpt.
	code, pageBookSearch, _ := apiCall("/search/api/search?q=principle&mode=keyword&sources=books")
	if code != 200 {
		t.Fatalf("/search/api/search books: %d", code)
	}
	pRes, _ := pageBookSearch["results"].([]any)
	if len(pRes) != 1 {
		t.Fatalf("/search/api/search books count = %d", len(pRes))
	}
	pHit := pRes[0].(map[string]any)
	pExcerpt, _ := pHit["excerpt"].(string)
	if !strings.Contains(pExcerpt, "Faith is the first principle") || strings.Contains(pExcerpt, "<a id=") || strings.Contains(pExcerpt, "**") || strings.Contains(pExcerpt, "# Faith") {
		t.Errorf("/search/api/search book excerpt not clean: %q", pExcerpt)
	}
	reqRawAPI, _ := http.NewRequest(http.MethodGet, site.URL+"/api/search?q=principle&mode=keyword&sources=books", nil)
	reqRawAPI.Header.Set("Authorization", "Bearer "+rawKey)
	respRawAPI, err := http.DefaultClient.Do(reqRawAPI)
	if err != nil {
		t.Fatal(err)
	}
	rawAPIBody, _ := io.ReadAll(respRawAPI.Body)
	respRawAPI.Body.Close()
	var rawAPIData map[string]any
	_ = json.Unmarshal(rawAPIBody, &rawAPIData)
	rawHits, _ := rawAPIData["results"].([]any)
	if len(rawHits) != 1 {
		t.Fatalf("/api/search books count = %d", len(rawHits))
	}
	rawHit := rawHits[0].(map[string]any)
	if _, hasExcerpt := rawHit["excerpt"]; hasExcerpt {
		t.Errorf("/api/search must not add excerpt field")
	}
	rawSnippet, _ := rawHit["snippet"].(string)
	if !strings.Contains(rawSnippet, "# Faith Defined") || !strings.Contains(rawSnippet, "<a id=\"1\"></a>") {
		t.Errorf("/api/search snippet changed from raw corpus text: %q", rawSnippet)
	}
	if pHit["snippet"] != rawSnippet {
		t.Errorf("snippet field drifted between /api/search and /search/api/search")
	}

	// Book full text with format=clean on /search/api/get strips headings/anchors/stars.
	code, data, _ = apiCall("/search/api/get?type=books&id=1&format=clean")
	if code != 200 || data["format"] != "clean" {
		t.Fatalf("get book clean: %d %v", code, data)
	}
	if ct, _ := data["content"].(string); strings.Contains(ct, "# Faith") || strings.Contains(ct, "**") || strings.Contains(ct, "<a id=") {
		t.Errorf("/search/api/get book clean left markup: %q", ct)
	}
	// Related on /search/api/related includes clean excerpt without image markup.
	code, data, _ = apiCall("/search/api/related?reference=John+3:16")
	if code != 200 {
		t.Fatalf("related: %d", code)
	}
	relItems, _ := data["results"].([]any)
	if len(relItems) != 1 {
		t.Fatalf("related count = %d", len(relItems))
	}
	relMap := relItems[0].(map[string]any)
	if webURL, _ := relMap["web_url"].(string); !strings.HasPrefix(webURL, "https://www.churchofjesuschrist.org/") {
		t.Errorf("related talk web_url = %q", webURL)
	}
	if relExcerpt, _ := relMap["excerpt"].(string); !strings.Contains(relExcerpt, "God loved the world") || strings.Contains(relExcerpt, "**") || strings.Contains(relExcerpt, "<sup>") {
		t.Errorf("/search/api/related excerpt not clean: %q", relExcerpt)
	}
	// /api/related must stay byte-for-byte unchanged (no excerpt field).
	reqRawRel, _ := http.NewRequest(http.MethodGet, site.URL+"/api/related?reference=John+3:16", nil)
	reqRawRel.Header.Set("Authorization", "Bearer "+rawKey)
	respRawRel, err := http.DefaultClient.Do(reqRawRel)
	if err != nil {
		t.Fatal(err)
	}
	rawRelBytes, _ := io.ReadAll(respRawRel.Body)
	respRawRel.Body.Close()
	var rawRelData map[string]any
	_ = json.Unmarshal(rawRelBytes, &rawRelData)
	rawRelItems, _ := rawRelData["results"].([]any)
	if len(rawRelItems) == 1 {
		if _, hasEx := rawRelItems[0].(map[string]any)["excerpt"]; hasEx {
			t.Errorf("/api/related must not add excerpt field")
		}
	}
	// Citations via fake BYU server.
	code, data, _ = apiCall("/search/api/citations?reference=John+3:16")
	if code != 200 || data["source"] != citations.Source {
		t.Fatalf("citations: %d %v", code, data)
	}
	// Strong's define, search, and verse (with web_url).
	if code, _, _ := apiCall("/search/api/strongs/define?number=G25"); code != 200 {
		t.Fatalf("strongs define: %d", code)
	}
	if code, _, _ := apiCall("/search/api/strongs/search?word=love"); code != 200 {
		t.Fatalf("strongs search: %d", code)
	}
	code, data, _ = apiCall("/search/api/strongs/verse?reference=John+3:16")
	if code != 200 {
		t.Fatalf("strongs verse: %d", code)
	}
	sv, _ := data["verses"].([]any)
	if len(sv) != 1 {
		t.Fatalf("strongs verse count = %d", len(sv))
	}
	if webURL, _ := sv[0].(map[string]any)["web_url"].(string); !strings.HasPrefix(webURL, "https://www.churchofjesuschrist.org/") {
		t.Errorf("strongs verse web_url = %q", webURL)
	}

	// A single refused query (too long for the embedder) must NOT trip the
	// global semantic gate for everyone else: Ping still succeeds, so the next
	// normal semantic query stays 200, while a refused hybrid query still sets
	// semantic_unavailable=true for that one response.
	longQ := url.QueryEscape(strings.Repeat("loved ", 12))
	code, _, _ = apiCall("/search/api/search?q=" + longQ + "&mode=semantic")
	if code != http.StatusServiceUnavailable {
		t.Errorf("long refused semantic query: status %d, want 503", code)
	}
	code, shortSem, _ := apiCall("/search/api/search?q=loved&mode=semantic")
	if code != http.StatusOK {
		t.Errorf("normal semantic query right after one refused query: status %d, want 200 (global gate tripped!)", code)
	}
	if res, _ := shortSem["results"].([]any); len(res) == 0 {
		t.Errorf("normal semantic query after refused query returned 0 results")
	}
	code, longHyb, _ := apiCall("/search/api/search?q=" + longQ + "&mode=hybrid")
	if code != http.StatusOK || longHyb["semantic_unavailable"] != true {
		t.Errorf("long hybrid query fallback: code=%d semantic_unavailable=%v", code, longHyb["semantic_unavailable"])
	}

	// When the embedding server goes down mid-run, semantic search must NOT leak
	// its internal URL/port on either /search/api/search or /api/search, and
	// hybrid search flags semantic_unavailable while still returning keyword hits.
	embURL := embSrv.URL
	embSrv.Close()
	reqSem, _ := http.NewRequest(http.MethodGet, site.URL+"/search/api/search?q=loved&mode=semantic", nil)
	reqSem.Header.Set("X-Requested-With", "gospel-search")
	respSem, err := client.Do(reqSem)
	if err != nil {
		t.Fatal(err)
	}
	semBodyBytes, _ := io.ReadAll(respSem.Body)
	respSem.Body.Close()
	semBody := string(semBodyBytes)
	if respSem.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("semantic with dead embedder: status %d, want 503 (body=%q)", respSem.StatusCode, semBody)
	}
	if strings.Contains(semBody, "127.0.0.1") || strings.Contains(semBody, embURL) || strings.Contains(semBody, "dial tcp") {
		t.Errorf("/search/api/search leaked internal embedder address: %q", semBody)
	}
	reqKeySem, _ := http.NewRequest(http.MethodGet, site.URL+"/api/search?q=loved&mode=semantic", nil)
	reqKeySem.Header.Set("Authorization", "Bearer "+rawKey)
	respKeySem, err := http.DefaultClient.Do(reqKeySem)
	if err != nil {
		t.Fatal(err)
	}
	keySemBytes, _ := io.ReadAll(respKeySem.Body)
	respKeySem.Body.Close()
	if strings.Contains(string(keySemBytes), "127.0.0.1") || strings.Contains(string(keySemBytes), "dial tcp") {
		t.Errorf("/api/search leaked internal embedder address: %q", string(keySemBytes))
	}
	code, hybData, _ := apiCall("/search/api/search?q=loved&mode=hybrid")
	if code != 200 || hybData["semantic_unavailable"] != true {
		t.Errorf("hybrid with dead embedder: code=%d semantic_unavailable=%v", code, hybData["semantic_unavailable"])
	}

	// Per-person rate limit uses -userID (disjoint from api_tokens.id).
	var userID int64
	if err := d.Pool.QueryRow(ctx, `SELECT id FROM users WHERE google_sub = 'sub-search-user'`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < h.RateLimit(); i++ {
		limiter.Allow(-userID, h.RateLimit())
	}
	code, _, hdr := apiCall("/search/api/filters")
	if code != http.StatusTooManyRequests {
		t.Errorf("over per-user rate limit: status %d, want 429", code)
	}
	if hdr.Get("Retry-After") == "" {
		t.Errorf("429 missing Retry-After header")
	}
	// Bearer API key with positive token ID must remain unaffected.
	req, _ := http.NewRequest(http.MethodGet, site.URL+"/api/filters", nil)
	req.Header.Set("Authorization", "Bearer "+rawKey)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || tok.ID != userID {
		if resp.StatusCode != http.StatusOK {
			t.Errorf("API key affected by user session rate limit: status %d", resp.StatusCode)
		}
	}

	// Sign out with unsafe next must NEVER leave the site (falls back to /keys).
	csrfMatch := regexp.MustCompile(`name="csrf" value="([0-9a-f]{32})"`).FindStringSubmatch(page)
	if csrfMatch == nil {
		t.Fatalf("no csrf token found on /search")
	}
	noFollow := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err = noFollow.PostForm(site.URL+"/auth/logout", url.Values{"csrf": {csrfMatch[1]}, "next": {"https://evil.example"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/keys" {
		t.Errorf("logout unsafe next: %d -> %q, want 303 /keys", resp.StatusCode, resp.Header.Get("Location"))
	}
	// Re-sign in briefly to test valid next=/search logout.
	resp, _ = client.Get(site.URL + "/auth/google/login?next=" + url.QueryEscape("/search"))
	loc2, _ := url.Parse(resp.Header.Get("Location"))
	resp.Body.Close()
	resp, _ = client.Get(site.URL + "/auth/google/callback?" + url.Values{"state": {loc2.Query().Get("state")}, "code": {"ok"}}.Encode())
	p2Bytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	csrf2 := regexp.MustCompile(`name="csrf" value="([0-9a-f]{32})"`).FindStringSubmatch(string(p2Bytes))[1]

	// Sign out with next=/search clears session and returns to signed-out /search.
	resp, err = client.PostForm(site.URL+"/auth/logout", url.Values{"csrf": {csrf2}, "next": {"/search"}})
	if err != nil {
		t.Fatal(err)
	}
	outBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.Request.URL.Path != "/search" || !strings.Contains(string(outBytes), "Sign in with Google") {
		t.Errorf("after logout: url=%s, body missing sign-in", resp.Request.URL.Path)
	}
	if code, _, _ := apiCall("/search/api/filters"); code != http.StatusUnauthorized {
		t.Errorf("after logout /search/api/filters: %d, want 401", code)
	}
}
