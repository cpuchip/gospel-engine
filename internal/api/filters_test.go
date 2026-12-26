package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cpuchip/gospel-engine/internal/auth"
	"github.com/cpuchip/gospel-engine/internal/config"
	"github.com/cpuchip/gospel-engine/internal/db"
	"github.com/cpuchip/gospel-engine/internal/embed"
	"github.com/cpuchip/gospel-engine/internal/search"
	"github.com/cpuchip/gospel-engine/internal/testdb"
	"github.com/pgvector/pgvector-go"
)

func TestSearchFiltersHTTPAndCatalog(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = d.Pool.Exec(context.Background(), `TRUNCATE scriptures, talks, manuals, books, study_aids, embeddings RESTART IDENTITY`)
		d.Close()
	}()

	if _, err := d.Pool.Exec(ctx, `TRUNCATE scriptures, talks, manuals, books, study_aids, embeddings RESTART IDENTITY`); err != nil {
		t.Fatal(err)
	}

	vec := func(axis int, w float32) pgvector.Vector {
		v := make([]float32, 768)
		v[axis] = w
		v[0] += 1 - w
		return pgvector.NewVector(v)
	}
	qVec := make([]float32, 768)
	qVec[0] = 1
	embSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"embedding": qVec}},
		})
	}))
	defer embSrv.Close()
	embClient := embed.New(embSrv.URL, "test-model", 5*time.Second)

	// Seed scriptures (OT, BoFM Alma + 5 Enos verses with far vectors).
	sc := []struct {
		vol, bk, ref, txt string
		ch, vs            int
		w                 float32
	}{
		{"ot", "gen", "Genesis 1:1", "In the beginning God spoke light and mercy.", 1, 1, 0.1},
		{"bofm", "alma", "Alma 32:21", "Faith is hope for light and mercy.", 32, 21, 0.12},
		{"bofm", "enos", "Enos 1:1", "Enos sought light and mercy.", 1, 1, 0.85},
		{"bofm", "enos", "Enos 1:2", "Enos prayed for light and mercy.", 1, 2, 0.86},
		{"bofm", "enos", "Enos 1:3", "Enos cried for light and mercy.", 1, 3, 0.87},
		{"bofm", "enos", "Enos 1:4", "Enos hungered for light and mercy.", 1, 4, 0.88},
		{"bofm", "enos", "Enos 1:5", "Enos heard a voice of light and mercy.", 1, 5, 0.89},
	}
	for i, r := range sc {
		var id int64
		if err := d.Pool.QueryRow(ctx,
			`INSERT INTO scriptures (volume, book, chapter, verse, reference, text, file_path) VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
			r.vol, r.bk, r.ch, r.vs, r.ref, r.txt, fmt.Sprintf("eng/scriptures/%s/%s/%d.md", r.vol, r.bk, r.ch),
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Pool.Exec(ctx,
			`INSERT INTO embeddings (source_type, source_id, layer, content, embedding) VALUES ('scriptures', $1, 'verse', $2, $3)`,
			id, r.txt, vec(1+i, r.w),
		); err != nil {
			t.Fatal(err)
		}
	}

	// Seed talks (1988, 2024) + manuals + books + study_aids.
	for i, tk := range []struct {
		yr int
		sp string
	}{{1988, "Elder Older"}, {2024, "Elder Newer"}} {
		var id int64
		txt := fmt.Sprintf("Conference talk %d on light and mercy.", tk.yr)
		if err := d.Pool.QueryRow(ctx,
			`INSERT INTO talks (year, month, speaker, title, content, file_path) VALUES ($1,'10',$2,'Talk',$3,$4) RETURNING id`,
			tk.yr, tk.sp, txt, fmt.Sprintf("eng/general-conference/%d/10/t%d.md", tk.yr, i),
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Pool.Exec(ctx,
			`INSERT INTO embeddings (source_type, source_id, layer, content, embedding) VALUES ('talks', $1, 'p0', $2, $3)`,
			id, txt, vec(20+i, 0.05),
		); err != nil {
			t.Fatal(err)
		}
	}

	var mid, bid, aid int64
	if err := d.Pool.QueryRow(ctx,
		`INSERT INTO manuals (content_type, collection_id, title, content, file_path) VALUES ('manual','general-handbook','Handbook','Light and mercy in service.','eng/manual/general-handbook/1.md') RETURNING id`,
	).Scan(&mid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `INSERT INTO embeddings (source_type, source_id, layer, content, embedding) VALUES ('manuals', $1, 'p0', 'Light and mercy in service.', $2)`, mid, vec(30, 0.7)); err != nil {
		t.Fatal(err)
	}
	if err := d.Pool.QueryRow(ctx,
		`INSERT INTO books (collection, section, title, content, file_path) VALUES ('lecture-on-faith','1','Lecture 1','Light and mercy through faith.','books/lecture-on-faith/1.md') RETURNING id`,
	).Scan(&bid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `INSERT INTO embeddings (source_type, source_id, layer, content, embedding) VALUES ('books', $1, 'p0', 'Light and mercy through faith.', $2)`, bid, vec(31, 0.7)); err != nil {
		t.Fatal(err)
	}
	if err := d.Pool.QueryRow(ctx,
		`INSERT INTO study_aids (aid_type, slug, title, content, file_path) VALUES ('tg','mercy','Mercy','Light and mercy in the Topical Guide.','eng/scriptures/tg/mercy.md') RETURNING id`,
	).Scan(&aid); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `INSERT INTO embeddings (source_type, source_id, layer, content, embedding) VALUES ('study_aids', $1, 'p0', 'Light and mercy in the Topical Guide.', $2)`, aid, vec(32, 0.7)); err != nil {
		t.Fatal(err)
	}

	searcher := search.NewSearcher(d, embClient, true, time.Minute, "both", "")
	router := (&Server{Cfg: &config.Config{}, DB: d, Searcher: searcher}).Router()

	doReq := func(target string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req = req.WithContext(auth.WithInternalTrusted(req.Context()))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	searchResults := func(target string) []search.Result {
		t.Helper()
		rec := doReq(target)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", target, rec.Code, rec.Body.String())
		}
		var out struct {
			Results []search.Result `json:"results"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Results
	}

	// All three modes for each filter kind.
	for _, mode := range []string{"keyword", "semantic", "hybrid"} {
		if got := searchResults("/api/search?q=light+mercy&mode=" + mode + "&volume=Old+Testament"); len(got) != 1 || got[0].Reference != "Genesis 1:1" {
			t.Errorf("mode=%s volume=Old Testament: %+v", mode, got)
		}
		if got := searchResults("/api/search?q=light+mercy&mode=" + mode + "&book=Enos&limit=5"); len(got) != 5 {
			t.Errorf("mode=%s book=Enos: got %d, want 5", mode, len(got))
		}
		if got := searchResults("/api/search?q=light+mercy&mode=" + mode + "&collection=general-handbook"); len(got) != 1 || got[0].SourceType != "manuals" {
			t.Errorf("mode=%s collection=general-handbook: %+v", mode, got)
		}
		if got := searchResults("/api/search?q=light+mercy&mode=" + mode + "&collection=lecture-on-faith"); len(got) != 1 || got[0].SourceType != "books" {
			t.Errorf("mode=%s collection=lecture-on-faith: %+v", mode, got)
		}
		if got := searchResults("/api/search?q=light+mercy&mode=" + mode + "&collection=Topical+Guide"); len(got) != 1 || got[0].AidType != "tg" {
			t.Errorf("mode=%s collection=Topical Guide: %+v", mode, got)
		}
		if got := searchResults("/api/search?q=light+mercy&mode=" + mode + "&from_year=2020&to_year=2025"); len(got) != 1 || got[0].Year != 2024 {
			t.Errorf("mode=%s years 2020..2025: %+v", mode, got)
		}
	}

	// Unknown / bad filters return HTTP 400 naming valid values.
	for _, tc := range []struct {
		target string
		want   string
	}{
		{"/api/search?q=light&volume=Nope", "Old Testament (ot)"},
		{"/api/search?q=light&book=Nope", "Alma"},
		{"/api/search?q=light&book=Official+Declaration", "not in this library"},
		{"/api/search?q=light&collection=Nope", "general-handbook"},
		{"/api/search?q=light&from_year=abc", "invalid from_year"},
		{"/api/search?q=light&from_year=99999999999", "invalid from_year"},
		{"/api/search?q=light&from_year=2025&to_year=2020", "less than or equal"},
		{"/api/search?q=light&sources=study-aids", "valid sources"},
	} {
		rec := doReq(tc.target)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (body=%s)", tc.target, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), tc.want) {
			t.Errorf("%s: body %q missing %q", tc.target, rec.Body.String(), tc.want)
		}
	}

	// /api/filters and /api/list?type=filters and /api/list?type=scriptures&volume=bofm.
	for _, ep := range []string{"/api/filters", "/api/list?type=filters"} {
		rec := doReq(ep)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", ep, rec.Code, rec.Body.String())
		}
		var cat struct {
			Scriptures struct {
				Volumes []struct {
					Slug string `json:"slug"`
				} `json:"volumes"`
			} `json:"scriptures"`
			Talks struct {
				MinYear int `json:"min_year"`
				MaxYear int `json:"max_year"`
			} `json:"talks"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &cat); err != nil {
			t.Fatalf("%s decode: %v", ep, err)
		}
		if len(cat.Scriptures.Volumes) != 2 || cat.Talks.MinYear != 1988 || cat.Talks.MaxYear != 2024 {
			t.Errorf("%s unexpected catalog: %+v", ep, cat)
		}
	}

	rec := doReq("/api/list?type=scriptures&volume=Book+of+Mormon")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"enos"`) || !strings.Contains(rec.Body.String(), `"alma"`) {
		t.Errorf("/api/list?type=scriptures&volume=Book of Mormon: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq("/api/list?type=scriptures&volume=Nope")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Old Testament (ot)") {
		t.Errorf("/api/list unknown volume: %d %s", rec.Code, rec.Body.String())
	}
}

// TestSearchBackCompatSpeakerAndMixedSources pins two existing behaviors from
// main so callers never break: (1) speaker alone overrides sources even when
// sources lacks talks; (2) a mix of known and unknown source words searches
// the known ones instead of returning 400. Green on both main and this branch.
func TestSearchBackCompatSpeakerAndMixedSources(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = d.Pool.Exec(context.Background(), `TRUNCATE scriptures, talks, manuals, books, study_aids, embeddings RESTART IDENTITY`)
		d.Close()
	}()
	if _, err := d.Pool.Exec(ctx, `TRUNCATE scriptures, talks, manuals, books, study_aids, embeddings RESTART IDENTITY`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `INSERT INTO talks (year, month, speaker, title, content, file_path) VALUES
		(2021, '10', 'Elder David A. Bednar', 'Covenants', 'Honoring covenants with faith.', 'a')`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `INSERT INTO scriptures (volume, book, chapter, verse, reference, text, file_path) VALUES
		('bofm','moro',7,39,'Moroni 7:39','ye have faith in Christ','c')`); err != nil {
		t.Fatal(err)
	}
	router := (&Server{Cfg: &config.Config{}, DB: d, Searcher: &search.Searcher{DB: d}}).Router()
	get := func(target string) []search.Result {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req = req.WithContext(auth.WithInternalTrusted(req.Context()))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", target, rec.Code, rec.Body.String())
		}
		var out struct {
			Results []search.Result `json:"results"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Results
	}

	// 1. speaker with sources=scriptures still answers 200 with talks.
	got := get("/api/search?q=faith&mode=keyword&speaker=Bednar&sources=scriptures")
	if len(got) != 1 || got[0].SourceType != "talks" || got[0].Speaker != "Elder David A. Bednar" {
		t.Errorf("speaker=Bednar&sources=scriptures: %+v, want Bednar talk", got)
	}

	// 2. sources=talks,study-aids ignores the unknown word and searches talks.
	got = get("/api/search?q=faith&mode=keyword&sources=talks,study-aids")
	if len(got) != 1 || got[0].SourceType != "talks" {
		t.Errorf("sources=talks,study-aids: %+v, want 1 talk", got)
	}
}
