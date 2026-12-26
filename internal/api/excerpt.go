package api

import (
	"context"
	"regexp"
	"strings"
	"unicode"
)

var (
	mdImageRe   = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	headingRe   = regexp.MustCompile(`^#{1,6}\s+`)
	hrLineRe    = regexp.MustCompile(`^\s*([-*_]\s*){3,}$`)
	bareNumRe   = regexp.MustCompile(`^\s*\d+(\\\.)?(\.\d+)*\.?\s*$`)
	boldStarRe  = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	boldUnderRe = regexp.MustCompile(`__([^_]+)__`)
	italStarRe  = regexp.MustCompile(`\*([^*\n]+)\*`)
)

// cleanInlineMarkdown removes markdown/HTML formatting from a line while
// keeping every word and punctuation character (including dashes) verbatim.
func cleanInlineMarkdown(s string) string {
	s = mdImageRe.ReplaceAllString(s, "")
	s = supRe.ReplaceAllString(s, "")
	s = anchorRe.ReplaceAllString(s, "")
	s = mdLinkRe.ReplaceAllString(s, "$1")
	s = tagRe.ReplaceAllString(s, "")
	s = strings.NewReplacer(`\[`, "[", `\]`, "]", `\.`, ".", `\*`, "*").Replace(s)
	// Unwrap paired bold/italic markers (two passes handle ***text***).
	for range 2 {
		s = boldStarRe.ReplaceAllString(s, "$1")
		s = boldUnderRe.ReplaceAllString(s, "$1")
		s = italStarRe.ReplaceAllString(s, "$1")
	}
	return s
}

func isAudioLine(line string) bool {
	return strings.Contains(line, "🎧") || strings.Contains(line, "Listen to Audio")
}

func isPreambleByline(line string) bool {
	l := strings.TrimSpace(line)
	if l == "" || len([]rune(l)) > 140 {
		return false
	}
	low := strings.ToLower(l)
	for _, p := range []string{
		"by elder ", "by president ", "by sister ", "by brother ", "by bishop ",
		"presented by ", "of the quorum of the twelve", "of the first presidency",
		"first counselor in ", "second counselor in ", "president of the church",
		"general young ", "general relief society", "general primary", "general sunday school",
		"presiding bishop", "emeritus general authority",
	} {
		if strings.HasPrefix(low, p) {
			return true
		}
	}
	// Manual citation boilerplate line: “1. Title,” General Handbook...
	if (strings.HasPrefix(l, "“") || strings.HasPrefix(l, "\"")) && strings.Contains(l, "General Handbook") {
		return true
	}
	return false
}

// cleanDisplayProse formats stored corpus content as readable plain prose for
// the /search reader (format=clean): removes images, audio lines, footnote
// markers, anchors, tags, heading hashes, and emphasis stars while preserving
// paragraph breaks, words, and dashes.
func cleanDisplayProse(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if isAudioLine(trimmed) || hrLineRe.MatchString(trimmed) {
			continue
		}
		trimmed = headingRe.ReplaceAllString(trimmed, "")
		cleaned := strings.TrimSpace(cleanInlineMarkdown(trimmed))
		if cleaned == "" {
			if len(out) > 0 && out[len(out)-1] != "" {
				out = append(out, "")
			}
			continue
		}
		out = append(out, cleaned)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

var excerptStopWords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "of": true,
	"in": true, "to": true, "for": true, "on": true, "at": true, "by": true,
	"is": true, "it": true, "as": true, "be": true, "that": true, "this": true,
	"with": true, "from": true,
}

func extractQueryWords(query string) []string {
	var all, significant []string
	cur := strings.Builder{}
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		w := strings.ToLower(cur.String())
		cur.Reset()
		if len([]rune(w)) < 2 {
			return
		}
		all = append(all, w)
		if !excerptStopWords[w] {
			significant = append(significant, w)
		}
	}
	for _, r := range query {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	if len(significant) > 0 {
		return significant
	}
	return all
}

// makeExcerpt cleans raw corpus text (dropping titles, headings, audio lines,
// images, anchors, footnote marks, and emphasis markers) and returns a window
// of roughly maxRunes characters centered around the first matching query word,
// or from the opening real sentence when no query word appears.
func makeExcerpt(raw, query string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = 300
	}
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	lines := strings.Split(s, "\n")

	var bodyParts []string
	var headingFallback []string
	seenBody := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || isAudioLine(trimmed) || hrLineRe.MatchString(trimmed) || bareNumRe.MatchString(trimmed) {
			continue
		}
		if headingRe.MatchString(trimmed) {
			h := strings.TrimSpace(cleanInlineMarkdown(headingRe.ReplaceAllString(trimmed, "")))
			if seenBody && strings.EqualFold(h, "footnotes") {
				break
			}
			if h != "" {
				headingFallback = append(headingFallback, h)
			}
			continue
		}
		cleaned := strings.TrimSpace(cleanInlineMarkdown(trimmed))
		if cleaned == "" || bareNumRe.MatchString(cleaned) {
			continue
		}
		if !seenBody && isPreambleByline(cleaned) {
			continue
		}
		seenBody = true
		bodyParts = append(bodyParts, cleaned)
	}

	prose := strings.Join(strings.Fields(strings.Join(bodyParts, " ")), " ")
	if prose == "" {
		prose = strings.Join(strings.Fields(strings.Join(headingFallback, " ")), " ")
	}
	runes := []rune(prose)
	if len(runes) <= maxRunes {
		return prose
	}

	matchRune := findFirstQueryWord(prose, extractQueryWords(query))
	start := 0
	if matchRune > 0 {
		lead := maxRunes / 5 // ~60 runes of context before the first match
		if matchRune > lead {
			start = matchRune - lead
			// Snap forward to next word boundary so we don't start mid-word.
			for start < matchRune && !unicode.IsSpace(runes[start]) {
				start++
			}
			for start < matchRune && unicode.IsSpace(runes[start]) {
				start++
			}
		}
	}
	end := min(start+maxRunes, len(runes))
	if end < len(runes) {
		// Snap backward to a word boundary so we don't cut mid-word.
		cut := end
		for cut > start+maxRunes/2 && !unicode.IsSpace(runes[cut-1]) {
			cut--
		}
		if cut > start+maxRunes/2 {
			end = cut
		}
	}
	chunk := strings.TrimSpace(string(runes[start:end]))
	if start > 0 {
		chunk = "…" + chunk
	}
	if end < len(runes) {
		chunk += "…"
	}
	return chunk
}

// findFirstQueryWord returns the rune offset of the earliest query word in
// prose, or -1 if none appears.
func findFirstQueryWord(prose string, words []string) int {
	if len(words) == 0 {
		return -1
	}
	low := strings.ToLower(prose)
	bestByte := -1
	for _, w := range words {
		idx := findWordStart(low, w)
		if idx >= 0 && (bestByte < 0 || idx < bestByte) {
			bestByte = idx
		}
	}
	if bestByte < 0 {
		return -1
	}
	return len([]rune(low[:bestByte]))
}

func findWordStart(haystack, needle string) int {
	// Prefer a word-boundary match first.
	off := 0
	for {
		i := strings.Index(haystack[off:], needle)
		if i < 0 {
			break
		}
		pos := off + i
		if pos == 0 {
			return pos
		}
		prev := []rune(haystack[:pos])
		if len(prev) == 0 || !unicode.IsLetter(prev[len(prev)-1]) {
			return pos
		}
		off = pos + len(needle)
	}
	return strings.Index(haystack, needle)
}

// fetchFullTexts loads full stored content for non-scripture search hits using
// one batched PK query per source type (at most 4 tiny queries per search).
func (s *Server) fetchFullTexts(ctx context.Context, idsByType map[string][]int64) map[string]map[int64]string {
	out := map[string]map[int64]string{}
	for typ, table := range map[string]string{
		"talks":      "talks",
		"manuals":    "manuals",
		"books":      "books",
		"study_aids": "study_aids",
	} {
		ids := idsByType[typ]
		if len(ids) == 0 {
			continue
		}
		rows, err := s.DB.Pool.Query(ctx, `SELECT id, content FROM `+table+` WHERE id = ANY($1)`, ids)
		if err != nil {
			continue
		}
		m := make(map[int64]string, len(ids))
		for rows.Next() {
			var id int64
			var content string
			if err := rows.Scan(&id, &content); err == nil {
				m[id] = content
			}
		}
		rows.Close()
		out[typ] = m
	}
	return out
}
