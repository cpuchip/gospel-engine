package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSearchPageExcerptsAndRawSnippetCompat(t *testing.T) {
	// Real corpus shapes: manual with heading + audio link, talk with office
	// byline + image, book with headings + anchor + bold numbering + em-dash.
	manualRaw := "# Chapter 6: Faith\n\n🎧 [Listen to Audio](https://assets.churchofjesuschrist.org/laf3z-128k-en.mp3)\n\n" +
		"![chapel](https://www.churchofjesuschrist.org/imgs/chapel/full/default)\n\n" +
		"Introductory note before the main teaching.\n\n" +
		"Faith in Jesus Christ is the **first principle** of revealed religion<sup>[1](#fn-1)</sup> and leads to enduring repentance."

	talkRaw := "# Steadfast in Christ\n\nBy Elder Sample\n\nOf the Quorum of the Twelve Apostles\n\n" +
		"![Elder Sample](https://www.churchofjesuschrist.org/imgs/sample/full/default)\n\n" +
		"Brothers and sisters, let us remember that *faith*—even a small seed—grows when we act in obedience to the covenants we make."

	bookRaw := "# Faith Defined\n\n## Lecture First\n\n" +
		"<a id=\"1\"></a>**1.** Faith being the first principle in revealed religion, and the foundation of all righteousness, we seek a clear view of it."

	for _, tc := range []struct {
		name      string
		raw       string
		query     string
		wantSub   string
		forbidSub []string
	}{
		{
			name:    "manual",
			raw:     manualRaw,
			query:   "first principle",
			wantSub: "first principle of revealed religion",
			forbidSub: []string{
				"# Chapter", "🎧", "Listen to Audio", "assets.churchofjesuschrist.org",
				"![", "<sup>", "**",
			},
		},
		{
			name:    "talk",
			raw:     talkRaw,
			query:   "seed",
			wantSub: "faith—even a small seed—grows",
			forbidSub: []string{
				"Of the Quorum", "![", "churchofjesuschrist.org/imgs", "*",
			},
		},
		{
			name:    "book",
			raw:     bookRaw,
			query:   "first principle",
			wantSub: "1. Faith being the first principle in revealed religion",
			forbidSub: []string{
				"# Faith", "## Lecture", "<a id=", "**",
			},
		},
		{
			name:      "tg_nested_brackets_link",
			raw:       "# Well\n\nSee also [Well [adjective, adverb]](well-adjective-adverb.md) and [Good](good.md).",
			query:     "well",
			wantSub:   "Well [adjective, adverb]",
			forbidSub: []string{".md", "]("},
		},
		{
			name:      "manual_multiline_link_and_list_heading",
			raw:       "# Overview\n\n- ## [Conversion Is Our Goal \\\nTogether](conversion-is-our-goal.md)\n\nLive the gospel each day.",
			query:     "zzznomatch",
			wantSub:   "Conversion Is Our Goal",
			forbidSub: []string{".md", "](", "## "},
		},
		{
			name:      "old_talk_council_byline",
			raw:       "# Testimony\n\nOf the Council of the Twelve\n\nOf the First Council of the Seventy\n\nMy brothers and sisters, I bear witness of the Restoration.",
			query:     "zzznomatch",
			wantSub:   "My brothers and sisters, I bear witness",
			forbidSub: []string{"Of the Council", "Of the First Council"},
		},
		{
			name:      "bd_samson_preserved",
			raw:       "# Samson\n\nOf the sun. Son of Manoah, of the tribe of Dan.",
			query:     "zzznomatch",
			wantSub:   "Of the sun. Son of Manoah",
			forbidSub: []string{"# Samson"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := makeExcerpt(tc.raw, tc.query, 300)
			if !strings.Contains(got, tc.wantSub) {
				t.Errorf("excerpt missing %q:\n got: %q", tc.wantSub, got)
			}
			for _, bad := range tc.forbidSub {
				if strings.Contains(got, bad) {
					t.Errorf("excerpt still contains %q:\n got: %q", bad, got)
				}
			}
			if len([]rune(got)) > 320 {
				t.Errorf("excerpt too long (%d runes): %q", len([]rune(got)), got)
			}
		})
	}

	// Clean display prose for Read full text strips images, audio lines, anchors,
	// headings, footnote marks, and emphasis while keeping words and dashes verbatim.
	prose := cleanDisplayProse(talkRaw)
	if !strings.Contains(prose, "faith—even a small seed—grows") {
		t.Errorf("cleanDisplayProse altered words/dashes: %q", prose)
	}
	for _, bad := range []string{"![", "churchofjesuschrist.org/imgs", "# Steadfast", "*faith*"} {
		if strings.Contains(prose, bad) {
			t.Errorf("cleanDisplayProse left markup %q in %q", bad, prose)
		}
	}

	// Ensure unused helper compile sanity.
	_ = json.Valid
	_ = http.MethodGet
	_ = httptest.NewRecorder
}
