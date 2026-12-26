package api

import (
	"context"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxExcerptSourceBytes = 256 << 10 // cap per-record cleaning cost on huge chapters
	maxExcerptQueryWords  = 16
)

var (
	headingRe     = regexp.MustCompile(`^#{1,6}\s+`)
	listHeadingRe = regexp.MustCompile(`^[-*]\s+#{1,6}\s+`)
	hrLineRe      = regexp.MustCompile(`^\s*([-*_]\s*){3,}$`)
	bareNumRe     = regexp.MustCompile(`^\s*\d+(\\\.)?(\.\d+)*\.?\s*$`)
	boldStarRe    = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	boldUnderRe   = regexp.MustCompile(`__([^_]+)__`)
	italStarRe    = regexp.MustCompile(`\*([^*\n]+)\*`)
)

// unwrapMarkdownLinks replaces markdown images `![alt](url)` with "" and
// markdown links `[label](url)` with `label`, handling nested brackets inside
// the label (e.g. `[Well [adjective, adverb]](well-adjective-adverb.md)`) and
// labels that span multiple lines. Runs in O(n) with bounded lookahead.
func unwrapMarkdownLinks(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	i := 0
	for i < n {
		isImg := false
		start := i
		if s[i] == '!' && i+1 < n && s[i+1] == '[' {
			isImg = true
			i++
		}
		if s[i] == '[' {
			// Find matching ']' with balanced nested brackets (max 2000 bytes for long image alt text).
			depth := 1
			j := i + 1
			limit := min(n, i+2000)
			for j < limit && depth > 0 {
				switch s[j] {
				case '\\':
					j += 2
					continue
				case '[':
					depth++
				case ']':
					depth--
				}
				j++
			}
			if depth == 0 && j < n && s[j] == '(' {
				// Find matching ')' for the URL (max 600 bytes).
				pDepth := 1
				k := j + 1
				urlLimit := min(n, j+600)
				for k < urlLimit && pDepth > 0 {
					switch s[k] {
					case '\\':
						k += 2
						continue
					case '(':
						pDepth++
					case ')':
						pDepth--
					}
					k++
				}
				if pDepth == 0 {
					if !isImg {
						label := s[i+1 : j-1]
						// Collapse line-continuation backslashes and newlines inside multi-line link labels.
						label = strings.ReplaceAll(label, "\\\n", " ")
						label = strings.ReplaceAll(label, "\n", " ")
						b.WriteString(strings.TrimSpace(label))
					}
					i = k
					continue
				}
			}
		}
		b.WriteByte(s[start])
		i = start + 1
	}
	return b.String()
}

// cleanInlineMarkdown removes markdown/HTML formatting from a line while
// keeping every word and punctuation character (including dashes) verbatim.
func cleanInlineMarkdown(s string) string {
	s = supRe.ReplaceAllString(s, "")
	s = anchorRe.ReplaceAllString(s, "")
	s = unwrapMarkdownLinks(s)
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
	// Never drop a real sentence such as "Of the sun. Son of Manoah..." in the
	// Bible Dictionary: standalone office bylines do not contain mid-line
	// sentence breaks.
	if strings.Contains(l, ". ") && !strings.HasPrefix(strings.ToLower(l), "by ") && !strings.HasPrefix(strings.ToLower(l), "presented by ") {
		return false
	}
	low := strings.ToLower(l)
	for _, p := range []string{
		"by elder ", "by president ", "by sister ", "by brother ", "by bishop ",
		"presented by ",
		"of the quorum of the twelve", "of the council of the twelve",
		"of the presidency of the ",
		"of the first council of the seventy", "of the first quorum of the seventy",
		"of the second quorum of the seventy", "of the quorum of the seventy",
		"of the seventy", "of the first presidency", "of the presiding bishopric",
		"assistant to the council of the twelve", "assistant to the twelve",
		"patriarch to the church", "president of the ",
		"first counselor", "second counselor", "counselor in the ",
		"member of the ", "general young ", "general relief society",
		"general primary", "general sunday school", "presiding bishop",
		"emeritus general authority",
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
	// Unwrap multi-line links and strip images across line boundaries first,
	// preserving audio lines for the line-level filter below.
	lines := strings.Split(s, "\n")
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if isAudioLine(trimmed) || hrLineRe.MatchString(trimmed) {
			continue
		}
		filtered = append(filtered, line)
	}
	s = unwrapMarkdownLinks(strings.Join(filtered, "\n"))
	lines = strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		trimmed = strings.TrimSuffix(trimmed, `\`)
		trimmed = listHeadingRe.ReplaceAllString(trimmed, "")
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
		if len(all) < maxExcerptQueryWords {
			all = append(all, w)
		}
		if !excerptStopWords[w] && len(significant) < maxExcerptQueryWords {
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
	if len(raw) > maxExcerptSourceBytes {
		// Trim safely on a UTF-8 rune boundary.
		cut := maxExcerptSourceBytes
		for cut > 0 && !utf8.RuneStart(raw[cut]) {
			cut--
		}
		raw = raw[:cut]
	}
	s := strings.ReplaceAll(raw, "\r\n", "\n")

	// Drop audio/HR lines before unwrapping multi-line links so audio labels
	// never leak into prose.
	rawLines := strings.Split(s, "\n")
	pre := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if isAudioLine(trimmed) || hrLineRe.MatchString(trimmed) {
			continue
		}
		pre = append(pre, line)
	}
	s = unwrapMarkdownLinks(strings.Join(pre, "\n"))
	lines := strings.Split(s, "\n")

	var bodyParts []string
	var headingFallback []string
	seenBody := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), `\`))
		if trimmed == "" || bareNumRe.MatchString(trimmed) {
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
		if listHeadingRe.MatchString(trimmed) {
			trimmed = strings.TrimSpace(listHeadingRe.ReplaceAllString(trimmed, ""))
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
	return utf8.RuneCountInString(low[:bestByte])
}

func findWordStart(haystack, needle string) int {
	// Prefer a word-boundary match first, checking the preceding rune in O(1).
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
		r, _ := utf8.DecodeLastRuneInString(haystack[:pos])
		if !unicode.IsLetter(r) {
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
