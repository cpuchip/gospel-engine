package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cpuchip/gospel-engine/internal/db"
	"github.com/cpuchip/gospel-engine/internal/embed"
	"github.com/cpuchip/gospel-engine/internal/testdb"
	"github.com/pgvector/pgvector-go"
)

func TestNormalizeVolumeAndBook(t *testing.T) {
	volCases := map[string]string{
		"Old Testament":          "ot",
		"ot":                     "ot",
		"New Testament":          "nt",
		"Book of Mormon":         "bofm",
		"bofm":                   "bofm",
		"bom":                    "bofm",
		"Doctrine and Covenants": "dc-testament",
		"D&C":                    "dc-testament",
		"dc-testament":           "dc-testament",
		"Pearl of Great Price":   "pgp",
		"pgp":                    "pgp",
	}
	for in, want := range volCases {
		got, ok := NormalizeVolume(in)
		if !ok || got != want {
			t.Errorf("NormalizeVolume(%q) = (%q, %v), want (%q, true)", in, got, ok, want)
		}
	}
	if got, ok := NormalizeVolume("Apocrypha"); ok {
		t.Errorf("NormalizeVolume(Apocrypha) = (%q, true), want false", got)
	}

	bookCases := map[string]string{
		"Alma":                 "alma",
		"Enos":                 "enos",
		"1 Nephi":              "1-ne",
		"1-ne":                 "1-ne",
		"D&C":                  "dc",
		"Official Declaration": "od",
		"JS—H":                 "js-h",
		"Articles of Faith":    "a-of-f",
	}
	for in, want := range bookCases {
		got, ok := NormalizeBook(in)
		if !ok || got != want {
			t.Errorf("NormalizeBook(%q) = (%q, %v), want (%q, true)", in, got, ok, want)
		}
	}
	if got, ok := NormalizeBook("Narnia"); ok {
		t.Errorf("NormalizeBook(Narnia) = (%q, true), want false", got)
	}

	aidCases := map[string]string{
		"tg":                       "tg",
		"Topical Guide":            "tg",
		"bd":                       "bd",
		"Bible Dictionary":         "bd",
		"gs":                       "gs",
		"Guide to the Scriptures":  "gs",
		"jst":                      "jst",
		"Joseph Smith Translation": "jst",
	}
	for in, want := range aidCases {
		got, ok := NormalizeStudyAid(in)
		if !ok || got != want {
			t.Errorf("NormalizeStudyAid(%q) = (%q, %v), want (%q, true)", in, got, ok, want)
		}
	}
}

// fakeEmbedServer returns a constant 768-dim unit vector along axis 0.
func fakeEmbedServer(t *testing.T) *embed.Client {
	t.Helper()
	vec := make([]float32, 768)
	vec[0] = 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"embedding": vec}},
		})
	}))
	t.Cleanup(srv.Close)
	return embed.New(srv.URL, "test-model", 5*time.Second)
}

func axisVec(axis int, w float32) pgvector.Vector {
	v := make([]float32, 768)
	v[axis] = w
	v[0] += 1 - w
	return pgvector.NewVector(v)
}

func seedFilterCorpus(t *testing.T, ctx context.Context, d *db.DB) {
	t.Helper()
	if _, err := d.Pool.Exec(ctx, `TRUNCATE scriptures, talks, manuals, books, study_aids, embeddings RESTART IDENTITY`); err != nil {
		t.Fatal(err)
	}

	// Scriptures: OT (Genesis, Isaiah), NT (John), BoFM (Alma, Enos x5).
	// Notice Enos verses deliberately get FARTHER vectors (w=0.80..0.90) than
	// distractors (w=0.05..0.15) so any post-HNSW-scan filter would miss them.
	type scSeed struct {
		vol, book string
		ch, vs    int
		ref, text string
		w         float32
	}
	scRows := []scSeed{
		{"ot", "gen", 1, 1, "Genesis 1:1", "In the beginning God created covenant grace and light.", 0.12},
		{"ot", "isa", 53, 5, "Isaiah 53:5", "He was wounded for our covenant grace and peace.", 0.14},
		{"nt", "john", 3, 16, "John 3:16", "For God so loved the world with covenant grace.", 0.10},
		{"bofm", "alma", 32, 21, "Alma 32:21", "Faith and covenant grace are things hoped for.", 0.15},
		{"bofm", "enos", 1, 1, "Enos 1:1", "Enos prayed with mighty covenant grace in the forest.", 0.80},
		{"bofm", "enos", 1, 2, "Enos 1:2", "Enos wrestled before God for covenant grace.", 0.82},
		{"bofm", "enos", 1, 3, "Enos 1:3", "Enos remembered his father teaching covenant grace.", 0.84},
		{"bofm", "enos", 1, 4, "Enos 1:4", "Enos soul hungered for covenant grace all day.", 0.86},
		{"bofm", "enos", 1, 5, "Enos 1:5", "A voice came to Enos granting covenant grace.", 0.88},
	}
	for i, r := range scRows {
		var id int64
		fp := fmt.Sprintf("eng/scriptures/%s/%s/%d.md", r.vol, r.book, r.ch)
		if err := d.Pool.QueryRow(ctx,
			`INSERT INTO scriptures (volume, book, chapter, verse, reference, text, file_path) VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
			r.vol, r.book, r.ch, r.vs, r.ref, r.text, fp,
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Pool.Exec(ctx,
			`INSERT INTO embeddings (source_type, source_id, layer, content, embedding) VALUES ('scriptures', $1, 'verse', $2, $3)`,
			id, r.text, axisVec(1+(i%10), r.w),
		); err != nil {
			t.Fatal(err)
		}
	}

	// Add 120 close-vector distractor talks (2018-2025) so Enos is buried far
	// below the top of an unfiltered HNSW scan.
	talkSeeds := []struct {
		year    int
		month   string
		speaker string
		title   string
		content string
		w       float32
	}{
		{1985, "04", "Elder Neal A. Maxwell", "Patience and Covenant Grace", "Enduring with covenant grace in 1985.", 0.60},
		{2015, "10", "Elder David A. Bednar", "Chosen to Bear Testimony", "Standing with covenant grace in 2015.", 0.55},
		{2022, "04", "Elder David A. Bednar", "But We Heeded Them Not", "Honoring covenant grace in 2022.", 0.50},
		{2025, "10", "President Russell M. Nelson", "Rejoice in Covenant Grace", "Living with covenant grace in 2025.", 0.45},
	}
	for i, tk := range talkSeeds {
		var id int64
		fp := fmt.Sprintf("eng/general-conference/%d/%s/talk-%d.md", tk.year, tk.month, i)
		if err := d.Pool.QueryRow(ctx,
			`INSERT INTO talks (year, month, speaker, title, content, file_path) VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
			tk.year, tk.month, tk.speaker, tk.title, tk.content, fp,
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Pool.Exec(ctx,
			`INSERT INTO embeddings (source_type, source_id, layer, content, embedding) VALUES ('talks', $1, 'p0', $2, $3)`,
			id, tk.content, axisVec(20+i, tk.w),
		); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 120; i++ {
		var id int64
		fp := fmt.Sprintf("eng/general-conference/2000/04/distractor-%d.md", i)
		txt := fmt.Sprintf("Distractor conference paragraph %d about devotion.", i)
		if err := d.Pool.QueryRow(ctx,
			`INSERT INTO talks (year, month, speaker, title, content, file_path) VALUES (2000, '04', 'Elder Distractor', $1, $2, $3) RETURNING id`,
			fmt.Sprintf("Distractor %d", i), txt, fp,
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Pool.Exec(ctx,
			`INSERT INTO embeddings (source_type, source_id, layer, content, embedding) VALUES ('talks', $1, 'p0', $2, $3)`,
			id, txt, axisVec(30+(i%50), 0.05),
		); err != nil {
			t.Fatal(err)
		}
	}

	// Manuals: two collections.
	for _, m := range []struct {
		coll, title, content string
		w                    float32
	}{
		{"general-handbook", "Handbook Chapter 1", "Serving with covenant grace under priesthood keys.", 0.70},
		{"preach-my-gospel-2023", "Lesson 1", "Teaching covenant grace to friends.", 0.72},
	} {
		var id int64
		fp := fmt.Sprintf("eng/manual/%s/ch1.md", m.coll)
		if err := d.Pool.QueryRow(ctx,
			`INSERT INTO manuals (content_type, collection_id, title, content, file_path) VALUES ('manual', $1, $2, $3, $4) RETURNING id`,
			m.coll, m.title, m.content, fp,
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Pool.Exec(ctx,
			`INSERT INTO embeddings (source_type, source_id, layer, content, embedding) VALUES ('manuals', $1, 'p0', $2, $3)`,
			id, m.content, axisVec(100, m.w),
		); err != nil {
			t.Fatal(err)
		}
	}

	// Books: two collections.
	for _, b := range []struct {
		coll, sec, title, content string
		w                         float32
	}{
		{"lecture-on-faith", "01", "Lecture First", "Faith and covenant grace are the first principle.", 0.74},
		{"teachings-sample", "01", "Sample Chapter", "A sample book about covenant grace.", 0.76},
	} {
		var id int64
		fp := fmt.Sprintf("books/%s/%s.md", b.coll, b.sec)
		if err := d.Pool.QueryRow(ctx,
			`INSERT INTO books (collection, section, title, content, file_path) VALUES ($1, $2, $3, $4, $5) RETURNING id`,
			b.coll, b.sec, b.title, b.content, fp,
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Pool.Exec(ctx,
			`INSERT INTO embeddings (source_type, source_id, layer, content, embedding) VALUES ('books', $1, 'p0', $2, $3)`,
			id, b.content, axisVec(110, b.w),
		); err != nil {
			t.Fatal(err)
		}
	}

	// Study aids: tg and bd.
	for _, a := range []struct {
		typ, slug, title, content string
		w                         float32
	}{
		{"tg", "grace", "Grace", "Topical Guide entry on covenant grace.", 0.75},
		{"bd", "grace", "Grace", "Bible Dictionary entry on covenant grace.", 0.77},
	} {
		var id int64
		fp := fmt.Sprintf("eng/scriptures/%s/%s.md", a.typ, a.slug)
		if err := d.Pool.QueryRow(ctx,
			`INSERT INTO study_aids (aid_type, slug, title, content, file_path) VALUES ($1, $2, $3, $4, $5) RETURNING id`,
			a.typ, a.slug, a.title, a.content, fp,
		).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Pool.Exec(ctx,
			`INSERT INTO embeddings (source_type, source_id, layer, content, embedding) VALUES ('study_aids', $1, 'p0', $2, $3)`,
			id, a.content, axisVec(120, a.w),
		); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSearchFiltersAllModes(t *testing.T) {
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
	seedFilterCorpus(t, ctx, d)

	s := NewSearcher(d, fakeEmbedServer(t), true, time.Minute, "both", "")
	modes := []Mode{ModeKeyword, ModeSemantic, ModeHybrid}

	// 1. Volume filter: Old Testament (display name) -> only Genesis and Isaiah.
	for _, mode := range modes {
		res, err := s.Search(ctx, Options{Query: "covenant grace", Mode: mode, Volume: "Old Testament", Limit: 10})
		if err != nil {
			t.Fatalf("volume=Old Testament mode=%s: %v", mode, err)
		}
		if len(res) != 2 {
			t.Errorf("volume=Old Testament mode=%s: got %d results (%+v), want 2", mode, len(res), res)
		}
		for _, r := range res {
			if r.SourceType != "scriptures" || (!strings.HasPrefix(r.Reference, "Genesis") && !strings.HasPrefix(r.Reference, "Isaiah")) {
				t.Errorf("volume=Old Testament mode=%s: unexpected result %+v", mode, r)
			}
		}
	}

	// 2. Small book (Enos, 5 verses buried behind 120 closer distractors):
	// every mode including semantic MUST return all 5 Enos verses.
	for _, mode := range modes {
		res, err := s.Search(ctx, Options{Query: "covenant grace", Mode: mode, Book: "Enos", Limit: 5})
		if err != nil {
			t.Fatalf("book=Enos mode=%s: %v", mode, err)
		}
		if len(res) != 5 {
			t.Errorf("book=Enos mode=%s: got %d results, want all 5 Enos verses", mode, len(res))
		}
		for _, r := range res {
			if r.SourceType != "scriptures" || !strings.HasPrefix(r.Reference, "Enos 1:") {
				t.Errorf("book=Enos mode=%s: unexpected result %+v", mode, r)
			}
		}
	}

	// 3. Volume + Book matching (Book of Mormon + Alma).
	for _, mode := range modes {
		res, err := s.Search(ctx, Options{Query: "covenant grace", Mode: mode, Volume: "bofm", Book: "Alma", Limit: 5})
		if err != nil {
			t.Fatalf("volume+book mode=%s: %v", mode, err)
		}
		if len(res) != 1 || res[0].Reference != "Alma 32:21" {
			t.Errorf("volume=bofm book=Alma mode=%s: got %+v, want Alma 32:21", mode, res)
		}
	}

	// 4. Collection filter across manuals, books, and study_aids (slug + display name).
	collCases := []struct {
		coll     string
		wantType string
		wantText string
	}{
		{"General-Handbook", "manuals", "Handbook Chapter 1"},
		{"lecture-on-faith", "books", "Lecture First"},
		{"Topical Guide", "study_aids", "tg"},
		{"bd", "study_aids", "bd"},
	}
	for _, tc := range collCases {
		for _, mode := range modes {
			res, err := s.Search(ctx, Options{Query: "covenant grace", Mode: mode, Collection: tc.coll, Limit: 5})
			if err != nil {
				t.Fatalf("collection=%q mode=%s: %v", tc.coll, mode, err)
			}
			if len(res) != 1 || res[0].SourceType != tc.wantType {
				t.Errorf("collection=%q mode=%s: got %+v, want 1 %s", tc.coll, mode, res, tc.wantType)
				continue
			}
			if tc.wantType == "study_aids" && res[0].AidType != tc.wantText {
				t.Errorf("collection=%q mode=%s: aid_type=%q, want %q", tc.coll, mode, res[0].AidType, tc.wantText)
			}
			if tc.wantType != "study_aids" && res[0].Title != tc.wantText {
				t.Errorf("collection=%q mode=%s: title=%q, want %q", tc.coll, mode, res[0].Title, tc.wantText)
			}
		}
	}

	// 5. Talk year range filters (from_year, to_year, both, and combined with speaker).
	for _, mode := range modes {
		res, err := s.Search(ctx, Options{Query: "covenant grace", Mode: mode, FromYear: 2015, ToYear: 2023, Limit: 10})
		if err != nil {
			t.Fatalf("years 2015..2023 mode=%s: %v", mode, err)
		}
		if len(res) != 2 {
			t.Errorf("years 2015..2023 mode=%s: got %d (%+v), want 2 (2015 and 2022)", mode, len(res), res)
		}
		for _, r := range res {
			if r.SourceType != "talks" || r.Year < 2015 || r.Year > 2023 {
				t.Errorf("years 2015..2023 mode=%s: out of range %+v", mode, r)
			}
		}

		// Single-sided to_year=1990 -> only 1985 talk.
		res, err = s.Search(ctx, Options{Query: "covenant grace", Mode: mode, ToYear: 1990, Limit: 10})
		if err != nil {
			t.Fatalf("to_year=1990 mode=%s: %v", mode, err)
		}
		if len(res) != 1 || res[0].Year != 1985 {
			t.Errorf("to_year=1990 mode=%s: got %+v, want only 1985", mode, res)
		}

		// Combined speaker + from_year -> only Bednar 2022.
		res, err = s.Search(ctx, Options{Query: "covenant grace", Mode: mode, Speaker: "Bednar", FromYear: 2020, Limit: 10})
		if err != nil {
			t.Fatalf("speaker+from_year mode=%s: %v", mode, err)
		}
		if len(res) != 1 || res[0].Year != 2022 || !strings.Contains(res[0].Speaker, "Bednar") {
			t.Errorf("speaker=Bednar from_year=2020 mode=%s: got %+v, want Bednar 2022", mode, res)
		}
	}

	// 6. Unknown names and conflicting filters return *InvalidFilterError listing valid names.
	errCases := []struct {
		name        string
		opt         Options
		wantContain string
	}{
		{"unknown volume", Options{Query: "grace", Mode: ModeKeyword, Volume: "Apocrypha"}, "Old Testament (ot)"},
		{"unknown book", Options{Query: "grace", Mode: ModeKeyword, Book: "Narnia"}, "Alma"},
		{"unindexed book Official Declaration", Options{Query: "grace", Mode: ModeKeyword, Book: "Official Declaration"}, "not in this library"},
		{"mismatched volume+book", Options{Query: "grace", Mode: ModeKeyword, Volume: "Old Testament", Book: "Alma"}, "Book of Mormon"},
		{"unknown collection", Options{Query: "grace", Mode: ModeKeyword, Collection: "no-such-coll"}, "general-handbook"},
		{"collection in wrong source", Options{Query: "grace", Mode: ModeKeyword, Sources: []Source{SourceManuals}, Collection: "lecture-on-faith"}, "general-handbook"},
		{"from_year > to_year", Options{Query: "grace", Mode: ModeKeyword, FromYear: 2025, ToYear: 2020}, "less than or equal"},
		{"from_year huge overflow", Options{Query: "grace", Mode: ModeKeyword, FromYear: 99999999999}, "1 and 9999"},
		{"all unknown sources", Options{Query: "grace", Mode: ModeKeyword, Sources: []Source{"study-aids"}}, "valid sources"},
		{"conflicting book and year", Options{Query: "grace", Mode: ModeKeyword, Book: "Alma", FromYear: 2020}, "conflicting filters"},
		{"book with sources=talks", Options{Query: "grace", Mode: ModeKeyword, Sources: []Source{SourceTalks}, Book: "Alma"}, "scriptures"},
		{"year with sources=scriptures", Options{Query: "grace", Mode: ModeKeyword, Sources: []Source{SourceScriptures}, FromYear: 2020}, "talks"},
		{"collection with sources=scriptures", Options{Query: "grace", Mode: ModeKeyword, Sources: []Source{SourceScriptures}, Collection: "general-handbook"}, "manuals, books, and study_aids"},
	}
	for _, tc := range errCases {
		_, err := s.Search(ctx, tc.opt)
		var fe *InvalidFilterError
		if !errors.As(err, &fe) {
			t.Errorf("%s: err = %v, want *InvalidFilterError", tc.name, err)
			continue
		}
		if !strings.Contains(fe.Error(), tc.wantContain) {
			t.Errorf("%s: error %q does not mention %q", tc.name, fe.Error(), tc.wantContain)
		}
	}

	// 7. No filter given -> unfiltered search still returns across sources.
	unfiltered, err := s.Search(ctx, Options{Query: "covenant grace", Mode: ModeKeyword, Limit: 30})
	if err != nil {
		t.Fatalf("unfiltered keyword: %v", err)
	}
	seenTypes := map[string]bool{}
	for _, r := range unfiltered {
		seenTypes[r.SourceType] = true
	}
	for _, want := range []string{"scriptures", "talks", "manuals", "books", "study_aids"} {
		if !seenTypes[want] {
			t.Errorf("unfiltered keyword missing source %q (got %v)", want, seenTypes)
		}
	}

	// 8. Filter catalog.
	cat, err := s.Filters(ctx)
	if err != nil {
		t.Fatalf("Filters: %v", err)
	}
	if len(cat.Scriptures.Volumes) != 3 { // ot, nt, bofm seeded
		t.Fatalf("Filters volumes = %d, want 3 (ot, nt, bofm)", len(cat.Scriptures.Volumes))
	}
	if cat.Scriptures.Volumes[0].Slug != "ot" || cat.Scriptures.Volumes[1].Slug != "nt" || cat.Scriptures.Volumes[2].Slug != "bofm" {
		t.Errorf("Filters volume order = %+v, want ot, nt, bofm", cat.Scriptures.Volumes)
	}
	if cat.Talks.MinYear != 1985 || cat.Talks.MaxYear != 2025 {
		t.Errorf("Filters talk years = %d..%d, want 1985..2025", cat.Talks.MinYear, cat.Talks.MaxYear)
	}
	if len(cat.Collections.Manuals) != 2 || len(cat.Collections.Books) != 2 || len(cat.Collections.StudyAids) != 2 {
		t.Errorf("Filters collections counts = %d/%d/%d, want 2/2/2",
			len(cat.Collections.Manuals), len(cat.Collections.Books), len(cat.Collections.StudyAids))
	}

	// 9. Unknown book error must NOT list books absent from the DB (e.g. Official Declaration).
	_, err = s.Search(ctx, Options{Query: "grace", Mode: ModeKeyword, Book: "Narnia"})
	if err == nil || strings.Contains(err.Error(), "Official Declaration") {
		t.Errorf("unknown book error should omit unindexed books; got %v", err)
	}
}

// TestWideTalkYearFastPath lowers wideTalkYearThreshold so the EXISTS +
// hnsw.iterative_scan fast path runs on the test DB and verifies BOTH from_year
// and to_year bounds are enforced (as well as exact fallback when < Limit).
func TestWideTalkYearFastPath(t *testing.T) {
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
	seedFilterCorpus(t, ctx, d)

	orig := wideTalkYearThreshold
	wideTalkYearThreshold = 1
	defer func() { wideTalkYearThreshold = orig }()

	s := NewSearcher(d, fakeEmbedServer(t), true, time.Minute, "both", "")

	// Fast path hits Limit=2 cleanly inside 1995..2016 (distractors at 2000 + 2015 talk; excludes 1985, 2022, 2025).
	res, err := s.Search(ctx, Options{Query: "devotion", Mode: ModeSemantic, FromYear: 1995, ToYear: 2016, Limit: 2})
	if err != nil {
		t.Fatalf("wide fast path 1995..2016: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("wide fast path 1995..2016: got %d, want 2", len(res))
	}
	for _, r := range res {
		if r.Year < 1995 || r.Year > 2016 {
			t.Errorf("wide fast path returned out-of-range year %d (%+v)", r.Year, r)
		}
	}

	// Upper bound strictly enforced: 2015..2022 excludes 2025 (which has closer vector w=0.45 than 2022 w=0.50 and 2015 w=0.55).
	res, err = s.Search(ctx, Options{Query: "covenant grace", Mode: ModeSemantic, FromYear: 2015, ToYear: 2022, Limit: 2})
	if err != nil {
		t.Fatalf("wide fast path 2015..2022: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("wide fast path 2015..2022: got %d, want 2", len(res))
	}
	for _, r := range res {
		if r.Year < 2015 || r.Year > 2022 {
			t.Errorf("wide fast path upper bound leaked year %d (%+v)", r.Year, r)
		}
	}

	// Lower bound strictly enforced: 2022..2025 excludes 2000 distractors (w=0.05) and 2015 (w=0.55).
	res, err = s.Search(ctx, Options{Query: "covenant grace", Mode: ModeSemantic, FromYear: 2022, ToYear: 2025, Limit: 2})
	if err != nil {
		t.Fatalf("wide fast path 2022..2025: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("wide fast path 2022..2025: got %d, want 2", len(res))
	}
	for _, r := range res {
		if r.Year < 2022 || r.Year > 2025 {
			t.Errorf("wide fast path lower bound leaked year %d (%+v)", r.Year, r)
		}
	}
}

// TestUnknownCollectionCompactOnManyManuals ensures a wrong collection name
// does not dump 150+ manual slugs into the error, instead returning the closest
// suggestions plus a pointer to /api/filters and gospel_list(type="filters").
func TestUnknownCollectionCompactOnManyManuals(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	d, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = d.Pool.Exec(context.Background(), `TRUNCATE manuals RESTART IDENTITY`)
		d.Close()
	}()
	if _, err := d.Pool.Exec(ctx, `TRUNCATE manuals RESTART IDENTITY`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `
		INSERT INTO manuals (content_type, collection_id, title, content, file_path)
		SELECT 'manual', 'manual-topic-' || lpad(g::text, 3, '0'), 'T', 'body', 'eng/manual/m/' || g || '.md'
		FROM generate_series(1, 40) g
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `
		INSERT INTO manuals (content_type, collection_id, title, content, file_path)
		VALUES ('manual', 'general-handbook', 'H', 'body', 'eng/manual/general-handbook/1.md')
	`); err != nil {
		t.Fatal(err)
	}

	s := NewSearcher(d, nil, false, time.Minute, "both", "")
	_, err = s.Search(ctx, Options{Query: "body", Mode: ModeKeyword, Sources: []Source{SourceManuals}, Collection: "handbook"})
	var fe *InvalidFilterError
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v, want *InvalidFilterError", err)
	}
	if !strings.Contains(fe.Error(), "general-handbook") {
		t.Errorf("error missing closest match general-handbook: %s", fe.Error())
	}
	if !strings.Contains(fe.Error(), "/api/filters") || !strings.Contains(fe.Error(), "41") {
		t.Errorf("error missing /api/filters pointer or total count 41: %s", fe.Error())
	}
	if len(fe.Error()) > 600 {
		t.Errorf("error too long (%d bytes), want compact suggestions: %s", len(fe.Error()), fe.Error())
	}
}
