// Package api — reference parsing for /api/get.
//
// Ported from scripts/gospel-mcp/internal/tools/get.go (already battle-tested
// against the markdown corpus). Handles "1 Nephi 3:7", "D&C 93:24-30",
// "Mosiah 4" (chapter-only), and the various book-name spellings that show up
// in real agent traffic. Volume is intentionally omitted from the parsed
// result — book abbreviations are globally unique across the standard works,
// so (book, chapter[, verse]) is enough to hit the indexed columns.
package api

import (
	"fmt"
	"strings"

	"github.com/cpuchip/gospel-engine/internal/search"
)

// parsedRef is the result of parsing a scripture reference. EndVerse == 0
// means single-verse; Verse == 0 means chapter-only.
type parsedRef struct {
	Book     string // canonical lowercase abbreviation, e.g. "1-ne", "mosiah", "matt", "dc"
	Chapter  int
	Verse    int
	EndVerse int
}

// parseReference parses scripture references into their structural pieces.
// Returns ok=false if the reference can't be normalized to a known book.
func parseReference(ref string) (parsedRef, bool) {
	original := strings.TrimSpace(ref)
	if original == "" {
		return parsedRef{}, false
	}
	normalized := strings.ToLower(original)
	normalized = strings.ReplaceAll(normalized, "doctrine and covenants", "dc")
	normalized = strings.ReplaceAll(normalized, "d&c", "dc")

	parts := strings.Fields(normalized)
	if len(parts) < 2 {
		return parsedRef{}, false
	}

	last := parts[len(parts)-1]
	bookParts := parts[:len(parts)-1]

	if colonIdx := strings.Index(last, ":"); colonIdx > 0 {
		// "chapter:verse" or "chapter:verse-endverse"
		chapterStr := last[:colonIdx]
		verseStr := last[colonIdx+1:]

		var chapter int
		if _, err := fmt.Sscanf(chapterStr, "%d", &chapter); err != nil || chapter <= 0 {
			return parsedRef{}, false
		}

		var verse, endVerse int
		if dashIdx := strings.Index(verseStr, "-"); dashIdx > 0 {
			fmt.Sscanf(verseStr[:dashIdx], "%d", &verse)
			fmt.Sscanf(verseStr[dashIdx+1:], "%d", &endVerse)
		} else {
			fmt.Sscanf(verseStr, "%d", &verse)
		}
		if verse <= 0 {
			return parsedRef{}, false
		}

		book := normalizeBookName(strings.Join(bookParts, " "))
		if book == "" {
			return parsedRef{}, false
		}
		return parsedRef{Book: book, Chapter: chapter, Verse: verse, EndVerse: endVerse}, true
	}

	// Chapter-only: "Mosiah 4"
	var chapter int
	if _, err := fmt.Sscanf(last, "%d", &chapter); err != nil || chapter <= 0 {
		return parsedRef{}, false
	}
	book := normalizeBookName(strings.Join(bookParts, " "))
	if book == "" {
		return parsedRef{}, false
	}
	return parsedRef{Book: book, Chapter: chapter}, true
}

// normalizeBookName delegates to search.NormalizeBook so reference parsing and
// search book-filtering share one canonical book table.
func normalizeBookName(name string) string {
	slug, _ := search.NormalizeBook(name)
	return slug
}
