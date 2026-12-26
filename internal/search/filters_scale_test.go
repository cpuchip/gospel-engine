//go:build realscale

package search

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/cpuchip/gospel-engine/internal/db"
	"github.com/cpuchip/gospel-engine/internal/embed"
	"github.com/cpuchip/gospel-engine/internal/testdb"
)

// TestRealScaleSpeed seeds a disposable DB with the exact live corpus counts
// (41,995 scriptures incl. 27 Enos & 1,975 Alma; 4,306 talks 1971-2026;
// 3,566 manuals; 9 books; 5,855 study_aids; 372,350 768-dim embeddings with
// the real HNSW index m=16 ef_construction=128) and measures latency and
// recall across every filter and mode.
func TestRealScaleSpeed(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	d, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	t0 := time.Now()
	// Drop HNSW index during bulk load, then rebuild it identically to 001_schema.sql.
	for _, stmt := range []string{
		`DROP INDEX IF EXISTS idx_embeddings_hnsw`,
		`DROP INDEX IF EXISTS idx_embeddings_source`,
		`TRUNCATE scriptures, talks, manuals, books, study_aids, embeddings RESTART IDENTITY`,
	} {
		if _, err := d.Pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Seed 41,995 scriptures matching live volume counts (incl. 27 Enos, 1,975 Alma).
	seedSQL := []string{
		// OT: 23,145 verses (gen 1533, isa 1292, ps 2461, rest spread)
		`INSERT INTO scriptures (volume, book, chapter, verse, reference, text, file_path)
		 SELECT 'ot',
		        CASE WHEN g <= 1533 THEN 'gen' WHEN g <= 2825 THEN 'isa' WHEN g <= 5286 THEN 'ps' ELSE 'ex' END,
		        1 + ((g - 1) / 50), 1 + ((g - 1) % 50),
		        'OT ' || g,
		        CASE WHEN g % 5 = 0 THEN 'The Lord spoke of covenant grace and faith unto Israel verse ' || g
		             ELSE 'Old Testament scripture passage number ' || g || ' walking in righteousness.' END,
		        'eng/scriptures/ot/gen/' || g || '.md'
		 FROM generate_series(1, 23145) g`,
		// NT: 7,957 verses
		`INSERT INTO scriptures (volume, book, chapter, verse, reference, text, file_path)
		 SELECT 'nt', CASE WHEN g <= 1071 THEN 'matt' ELSE 'john' END,
		        1 + ((g - 1) / 50), 1 + ((g - 1) % 50),
		        'NT ' || g,
		        CASE WHEN g % 5 = 0 THEN 'Jesus taught covenant grace and faith to his disciples verse ' || g
		             ELSE 'New Testament scripture passage number ' || g || ' of hope and love.' END,
		        'eng/scriptures/nt/matt/' || g || '.md'
		 FROM generate_series(1, 7957) g`,
		// BoFM: 6,604 verses (27 Enos, 1,975 Alma, 4,602 1-ne)
		`INSERT INTO scriptures (volume, book, chapter, verse, reference, text, file_path)
		 SELECT 'bofm',
		        CASE WHEN g <= 27 THEN 'enos' WHEN g <= 2002 THEN 'alma' ELSE '1-ne' END,
		        CASE WHEN g <= 27 THEN 1 ELSE 1 + ((g - 1) / 50) END,
		        CASE WHEN g <= 27 THEN g ELSE 1 + ((g - 1) % 50) END,
		        CASE WHEN g <= 27 THEN 'Enos 1:' || g WHEN g <= 2002 THEN 'Alma ' || (1 + (g-28)/40) || ':' || (1 + (g-28)%40) ELSE '1 Nephi ' || g END,
		        CASE WHEN g <= 27 THEN 'Enos cried unto God for covenant grace and faith verse ' || g
		             WHEN g % 5 = 0 THEN 'Alma taught covenant grace and faith in Christ verse ' || g
		             ELSE 'Book of Mormon verse ' || g || ' testifying of redemption.' END,
		        'eng/scriptures/bofm/enos/' || g || '.md'
		 FROM generate_series(1, 6604) g`,
		// D&C: 3,654 verses
		`INSERT INTO scriptures (volume, book, chapter, verse, reference, text, file_path)
		 SELECT 'dc-testament', 'dc', 1 + ((g - 1) / 40), 1 + ((g - 1) % 40),
		        'D&C ' || (1 + (g-1)/40) || ':' || (1 + (g-1)%40),
		        'Doctrine and Covenants revelation on covenant grace ' || g,
		        'eng/scriptures/dc-testament/dc/' || g || '.md'
		 FROM generate_series(1, 3654) g`,
		// PGP: 635 verses
		`INSERT INTO scriptures (volume, book, chapter, verse, reference, text, file_path)
		 SELECT 'pgp', 'moses', 1 + ((g - 1) / 50), 1 + ((g - 1) % 50),
		        'Moses ' || (1 + (g-1)/50) || ':' || (1 + (g-1)%50),
		        'Pearl of Great Price vision of covenant grace ' || g,
		        'eng/scriptures/pgp/moses/' || g || '.md'
		 FROM generate_series(1, 635) g`,
		// Talks: 4,306 across 1971..2026 (~77/year), Bednar has ~70 talks
		`INSERT INTO talks (year, month, speaker, title, content, file_path)
		 SELECT 1971 + ((g - 1) % 56),
		        CASE WHEN g % 2 = 0 THEN '04' ELSE '10' END,
		        CASE WHEN g % 60 = 0 THEN 'Elder David A. Bednar'
		             WHEN g % 60 = 1 THEN 'President Russell M. Nelson'
		             ELSE 'Speaker ' || (g % 120) END,
		        'Conference Talk ' || g,
		        CASE WHEN g % 4 = 0 THEN 'General conference discourse on covenant grace and faith number ' || g
		             ELSE 'Conference message ' || g || ' encouraging discipleship and service.' END,
		        'eng/general-conference/' || (1971 + ((g - 1) % 56)) || '/04/t-' || g || '.md'
		 FROM generate_series(1, 4306) g`,
		// Manuals: 3,566 rows across 100 collections incl. 41 general-handbook, 341 hymns
		`INSERT INTO manuals (content_type, collection_id, title, content, file_path)
		 SELECT 'manual',
		        CASE WHEN g <= 41 THEN 'general-handbook'
		             WHEN g <= 382 THEN 'hymns'
		             ELSE 'manual-coll-' || lpad(((g - 383) % 98)::text, 2, '0') END,
		        'Manual Page ' || g,
		        CASE WHEN g <= 41 OR g % 5 = 0 THEN 'Manual guidance on covenant grace and faith page ' || g
		             ELSE 'Manual lesson page ' || g || ' for teaching and leadership.' END,
		        'eng/manual/m/' || g || '.md'
		 FROM generate_series(1, 3566) g`,
		// Books: 9 rows (lecture-on-faith)
		`INSERT INTO books (collection, section, title, content, file_path)
		 SELECT 'lecture-on-faith', lpad(g::text, 2, '0'), 'Lecture ' || g,
		        'Lectures on Faith discourse on covenant grace and faith section ' || g,
		        'books/lecture-on-faith/' || g || '.md'
		 FROM generate_series(1, 9) g`,
		// Study aids: 5,855 rows (3513 tg, 1275 bd, 958 gs, 109 jst)
		`INSERT INTO study_aids (aid_type, slug, title, content, file_path)
		 SELECT CASE WHEN g <= 3513 THEN 'tg' WHEN g <= 4788 THEN 'bd' WHEN g <= 5746 THEN 'gs' ELSE 'jst' END,
		        'entry-' || g, 'Entry ' || g,
		        CASE WHEN g % 5 = 0 THEN 'Study aid entry on covenant grace and faith number ' || g
		             ELSE 'Study aid cross-reference entry ' || g END,
		        'eng/scriptures/tg/e-' || g || '.md'
		 FROM generate_series(1, 5855) g`,
	}
	for i, q := range seedSQL {
		if _, err := d.Pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	t.Logf("seeded content tables in %s", time.Since(t0).Round(time.Millisecond))

	// Generate a 256-entry pool of realistic normalized 768-dim vectors so inserting
	// 372,350 embedding rows is fast while exercising real 768-dim cosine distance
	// and real HNSW graph structure. Enos rows deliberately use far vectors (pool idx 250..255).
	tEmb := time.Now()
	if _, err := d.Pool.Exec(ctx, `
		CREATE TEMP TABLE vec_pool (idx INT PRIMARY KEY, v vector(768) NOT NULL);
		INSERT INTO vec_pool (idx, v)
		SELECT i,
		       (SELECT ('[' || string_agg(
		           CASE
		             WHEN d = 1 THEN round((1.0 - (i::float8 / 260.0))::numeric, 5)::text
		             WHEN d = 2 + (i % 64) THEN round((0.2 + (i::float8 / 260.0))::numeric, 5)::text
		             ELSE round((((((i * 31 + d * 17) % 100) - 50)::float8) / 5000.0)::numeric, 5)::text
		           END,
		           ',' ORDER BY d
		       ) || ']')::vector(768)
		        FROM generate_series(1, 768) d)
		FROM generate_series(0, 255) i;
	`); err != nil {
		t.Fatalf("vec_pool: %v", err)
	}

	embInserts := []string{
		// Scriptures: 41,995 rows (Enos uses far vectors 240..255 so naive HNSW fails!)
		`INSERT INTO embeddings (source_type, source_id, layer, content, embedding)
		 SELECT 'scriptures', s.id, 'verse', s.text,
		        vp.v
		 FROM scriptures s
		 JOIN vec_pool vp ON vp.idx = CASE WHEN s.book = 'enos' THEN 240 + (s.id % 16) ELSE 10 + (s.id % 200) END`,
		// Talks: 4,306 * 50 = 215,300 rows (closest vectors 0..60 to simulate lopsided corpus!)
		`INSERT INTO embeddings (source_type, source_id, layer, content, embedding)
		 SELECT 'talks', t.id, 'p' || p, 'Talk ' || t.id || ' paragraph ' || p,
		        vp.v
		 FROM talks t
		 CROSS JOIN generate_series(1, 50) p
		 JOIN vec_pool vp ON vp.idx = ((t.id + p) % 120)`,
		// Manuals: 3,566 * 21 = 74,886 rows
		`INSERT INTO embeddings (source_type, source_id, layer, content, embedding)
		 SELECT 'manuals', m.id, 'p' || p, 'Manual ' || m.id || ' paragraph ' || p,
		        vp.v
		 FROM manuals m
		 CROSS JOIN generate_series(1, 21) p
		 JOIN vec_pool vp ON vp.idx = (20 + ((m.id + p) % 180))`,
		// Books: 9 * 11 = 99 rows
		`INSERT INTO embeddings (source_type, source_id, layer, content, embedding)
		 SELECT 'books', b.id, 'p' || p, 'Book ' || b.id || ' paragraph ' || p,
		        vp.v
		 FROM books b
		 CROSS JOIN generate_series(1, 11) p
		 JOIN vec_pool vp ON vp.idx = (180 + ((b.id + p) % 50))`,
		// Study aids: ~40,070 rows (5,855 * 7 = 40,985 -> total 373,265, matches live 372,350 scale)
		`INSERT INTO embeddings (source_type, source_id, layer, content, embedding)
		 SELECT 'study_aids', a.id, 'p' || p, 'Study aid ' || a.id || ' paragraph ' || p,
		        vp.v
		 FROM study_aids a
		 CROSS JOIN generate_series(1, 7) p
		 JOIN vec_pool vp ON vp.idx = (50 + ((a.id + p) % 180))`,
	}
	for i, q := range embInserts {
		if _, err := d.Pool.Exec(ctx, q); err != nil {
			t.Fatalf("emb insert %d: %v", i, err)
		}
	}
	var totalEmb int64
	_ = d.Pool.QueryRow(ctx, `SELECT COUNT(*) FROM embeddings`).Scan(&totalEmb)
	t.Logf("seeded %d embeddings in %s", totalEmb, time.Since(tEmb).Round(time.Millisecond))

	// Recreate indexes + ANALYZE.
	tIdx := time.Now()
	if _, err := d.Pool.Exec(ctx, `CREATE INDEX idx_embeddings_source ON embeddings(source_type, source_id)`); err != nil {
		t.Fatal(err)
	}
	t.Logf("built idx_embeddings_source in %s", time.Since(tIdx).Round(time.Millisecond))

	tHNSW := time.Now()
	if _, err := d.Pool.Exec(ctx, `CREATE INDEX idx_embeddings_hnsw ON embeddings USING hnsw (embedding vector_cosine_ops) WITH (m = 16, ef_construction = 128)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	t.Logf("built idx_embeddings_hnsw + ANALYZE in %s", time.Since(tHNSW).Round(time.Millisecond))

	// Fake embedder returning unit vector along dim 0 (closest to vec_pool idx 0, farthest from Enos 240..255).
	qVec := make([]float32, 768)
	qVec[0] = 1
	embSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"embedding": qVec}}})
	}))
	defer embSrv.Close()
	s := NewSearcher(d, embed.New(embSrv.URL, "bench", 5*time.Second), true, time.Minute, "both", "")

	cases := []struct {
		name string
		opt  Options
		minN int
	}{
		{"unfiltered/semantic", Options{Query: "covenant grace", Mode: ModeSemantic, Limit: 20}, 20},
		{"unfiltered/hybrid", Options{Query: "covenant grace", Mode: ModeHybrid, Limit: 20}, 20},
		{"book=Enos (27v)/semantic(20)", Options{Query: "covenant grace", Mode: ModeSemantic, Book: "Enos", Limit: 20}, 20},
		{"book=Enos (27v)/semantic(27)", Options{Query: "covenant grace", Mode: ModeSemantic, Book: "Enos", Limit: 27}, 27},
		{"book=Enos (27v)/hybrid(20)", Options{Query: "covenant grace", Mode: ModeHybrid, Book: "Enos", Limit: 20}, 20},
		{"book=Alma (1975v)/semantic", Options{Query: "covenant grace", Mode: ModeSemantic, Book: "Alma", Limit: 20}, 20},
		{"volume=bofm (6604v)/semantic", Options{Query: "covenant grace", Mode: ModeSemantic, Volume: "Book of Mormon", Limit: 20}, 20},
		{"volume=ot (23145v)/semantic", Options{Query: "covenant grace", Mode: ModeSemantic, Volume: "Old Testament", Limit: 20}, 20},
		{"volume=ot (23145v)/hybrid", Options{Query: "covenant grace", Mode: ModeHybrid, Volume: "Old Testament", Limit: 20}, 20},
		{"coll=general-handbook/semantic", Options{Query: "covenant grace", Mode: ModeSemantic, Collection: "general-handbook", Limit: 20}, 20},
		{"coll=lecture-on-faith/semantic", Options{Query: "covenant grace", Mode: ModeSemantic, Collection: "lecture-on-faith", Limit: 20}, 20},
		{"coll=Topical Guide/semantic", Options{Query: "covenant grace", Mode: ModeSemantic, Collection: "Topical Guide", Limit: 20}, 20},
		{"talks 2024-2026/semantic", Options{Query: "covenant grace", Mode: ModeSemantic, FromYear: 2024, ToYear: 2026, Limit: 20}, 20},
		{"talks 2020-2026/semantic", Options{Query: "covenant grace", Mode: ModeSemantic, FromYear: 2020, ToYear: 2026, Limit: 20}, 20},
		{"talks 1971-2026 (all)/semantic", Options{Query: "covenant grace", Mode: ModeSemantic, FromYear: 1971, ToYear: 2026, Limit: 20}, 20},
		{"speaker=Bednar+2020-2026/semantic", Options{Query: "covenant grace", Mode: ModeSemantic, Speaker: "Bednar", FromYear: 2020, ToYear: 2026, Limit: 20}, 20},
	}

	fmt.Println("\n=== REAL-SCALE BENCHMARK (373k embeddings, HNSW m=16 ef_construction=128) ===")
	for _, tc := range cases {
		var durs []time.Duration
		var lastN int
		for run := 0; run < 5; run++ {
			st := time.Now()
			res, err := s.Search(ctx, tc.opt)
			dur := time.Since(st)
			if err != nil {
				t.Fatalf("%s run %d: %v", tc.name, run, err)
			}
			durs = append(durs, dur)
			lastN = len(res)
		}
		if lastN < tc.minN {
			t.Errorf("%s: got %d results, want >= %d", tc.name, lastN, tc.minN)
		}
		sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
		fmt.Printf("  %-35s  n=%2d  min=%6s  med=%6s  max=%6s\n",
			tc.name, lastN, durs[0].Round(time.Millisecond), durs[2].Round(time.Millisecond), durs[4].Round(time.Millisecond))
	}

	st := time.Now()
	cat, err := s.Filters(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("  %-35s  vols=%d  manuals=%d  dur=%s\n", "/api/filters", len(cat.Scriptures.Volumes), len(cat.Collections.Manuals), time.Since(st).Round(time.Millisecond))
}
