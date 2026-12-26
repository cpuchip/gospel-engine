// Package mcpserver exposes gospel-engine over MCP as a streamable-HTTP
// endpoint (mounted at /mcp), so a remote bridge can dial it like exa-search
// or dnd-tools — no local stdio binary required.
//
// The tools (gospel_search / gospel_get / gospel_related / gospel_citations / gospel_list) are intentionally
// identical to the ones the stdio gospel-mcp client exposes. Rather than
// re-implement the search/get/list logic, each handler issues an in-process
// request against the server's own chi router (carrying a trusted context so
// the bearer-auth middleware is skipped — the /mcp endpoint has its own ?key=
// gate). This guarantees the MCP path and the REST path never diverge:
// semantic search, cross-references, reference parsing, and JSON shapes are all
// exactly what /api/search, /api/get, and /api/list return today.
package mcpserver

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/cpuchip/gospel-engine/internal/auth"
)

// Server wraps an mcp-go MCPServer whose tool handlers proxy in-process to the
// gospel-engine chi router.
type Server struct {
	mcp    *server.MCPServer
	router http.Handler
}

// New builds the MCP server. router is the gospel-engine chi router (from
// api.Server.Router()); the tool handlers call it in-process.
func New(router http.Handler, version string) *Server {
	m := server.NewMCPServer("gospel-engine", version, server.WithToolCapabilities(true))
	s := &Server{mcp: m, router: router}
	s.register()
	return s
}

// HTTPHandler returns the MCP server as a streamable-HTTP handler, mounted at
// /mcp so a remote bridge can dial it (exa-search / dnd-tools style).
func (s *Server) HTTPHandler() http.Handler {
	return server.NewStreamableHTTPServer(s.mcp, server.WithEndpointPath("/mcp"))
}

// callAPI performs an in-process GET against the chi router and returns the
// response body. The request carries a trusted context so the auth middleware
// passes without a bearer token (the /mcp endpoint is gated separately by
// ?key=). Non-2xx responses surface as an error with the body text.
func (s *Server) callAPI(ctx context.Context, path string) (string, error) {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req = req.WithContext(auth.WithInternalTrusted(ctx))
	req.Header.Set("Accept", "application/json")

	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)

	body, _ := io.ReadAll(rec.Body)
	if rec.Code >= 400 {
		return "", fmt.Errorf("HTTP %d: %s", rec.Code, strings.TrimSpace(string(body)))
	}
	return string(body), nil
}

// readOnlyAnnotations marks a tool as a read-only lookup in the engine's own
// corpus. Without it the MCP library advertises every tool as destructive and
// open-world, which makes clients ask for approval on harmless searches.
func readOnlyAnnotations() mcp.ToolOption {
	return func(t *mcp.Tool) {
		for _, opt := range []mcp.ToolOption{
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithOpenWorldHintAnnotation(false),
		} {
			opt(t)
		}
	}
}

// rawArgString extracts an optional parameter as text without silently dropping
// malformed values (e.g. "1990s", 1990.5, or 0 for a year parameter), so
// /api/search validates and returns a 400 naming the parameter instead of
// treating it as unset.
func rawArgString(args map[string]any, key string) (string, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return "", false
	}
	switch x := v.(type) {
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return "", false
		}
		return s, true
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && math.Trunc(x) == x && x >= -1e15 && x <= 1e15 {
			return strconv.FormatInt(int64(x), 10), true
		}
		return strconv.FormatFloat(x, 'f', -1, 64), true
	case int:
		return strconv.Itoa(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	default:
		return fmt.Sprint(x), true
	}
}

func (s *Server) register() {
	// --- gospel_search -------------------------------------------------
	s.mcp.AddTool(
		mcp.NewTool("gospel_search",
			mcp.WithDescription("Search scriptures, conference talks, manuals, books, and study aids (Topical Guide, Bible Dictionary, Guide to the Scriptures, JST excerpts). Modes: keyword (full-text search), semantic (vector similarity), hybrid (the two merged by reciprocal rank fusion; the default). Scores are not comparable across modes: keyword is Postgres ts_rank (roughly 0 to 1), semantic is cosine similarity (about 0.6 to 0.9 on this corpus), hybrid is a rank-fusion sum (1/(60+rank) per list, so about 0.016 to 0.033). The response's mode field is the mode that ran."),
			readOnlyAnnotations(),
			mcp.WithString("query", mcp.Required(), mcp.Description("Natural-language search query")),
			mcp.WithString("mode", mcp.Description("Search mode: keyword | semantic | hybrid (default: hybrid)"),
				mcp.Enum("keyword", "semantic", "hybrid")),
			mcp.WithArray("sources", mcp.Description("Subset of: scriptures, talks, manuals, books, study_aids"),
				mcp.Items(map[string]any{"type": "string", "enum": []string{"scriptures", "talks", "manuals", "books", "study_aids"}})),
			mcp.WithNumber("limit", mcp.Description("Max results (default 20, cap 100)")),
			mcp.WithString("speaker", mcp.Description("Only talks by this speaker, matched inside the name as the corpus has it (\"Bednar\", \"Russell M. Nelson\"); implies sources = talks. Use it for a known talk instead of putting the name in the query, where it pulls in talks that merely quote the speaker.")),
			mcp.WithString("volume", mcp.Description("Narrow scriptures to one standard work: \"Old Testament\" (ot), \"New Testament\" (nt), \"Book of Mormon\" (bofm), \"Doctrine and Covenants\" (dc-testament), or \"Pearl of Great Price\" (pgp). Implies sources = scriptures.")),
			mcp.WithString("book", mcp.Description("Narrow scriptures to one book (\"Alma\", \"1 Nephi\", \"Enos\", \"Matt\", \"D&C\"). Implies sources = scriptures.")),
			mcp.WithString("collection", mcp.Description("Narrow manuals, books, or study_aids to one collection (e.g. \"general-handbook\", \"lecture-on-faith\", \"tg\" or \"Topical Guide\"). Use gospel_list(type=\"filters\") for valid names.")),
			mcp.WithNumber("from_year", mcp.Description("Only talks from this conference year onward (inclusive). Implies sources = talks.")),
			mcp.WithNumber("to_year", mcp.Description("Only talks up to this conference year (inclusive). Implies sources = talks.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			query := strings.TrimSpace(req.GetString("query", ""))
			if query == "" {
				return mcp.NewToolResultError("query is required"), nil
			}
			q := url.Values{}
			q.Set("q", query)
			if mode := req.GetString("mode", ""); mode != "" {
				q.Set("mode", mode)
			}
			if limit := req.GetInt("limit", 0); limit > 0 {
				q.Set("limit", fmt.Sprint(limit))
			}
			if sources := req.GetStringSlice("sources", nil); len(sources) > 0 {
				q.Set("sources", strings.Join(sources, ","))
			}
			if speaker := strings.TrimSpace(req.GetString("speaker", "")); speaker != "" {
				q.Set("speaker", speaker)
			}
			if volume := strings.TrimSpace(req.GetString("volume", "")); volume != "" {
				q.Set("volume", volume)
			}
			if book := strings.TrimSpace(req.GetString("book", "")); book != "" {
				q.Set("book", book)
			}
			if collection := strings.TrimSpace(req.GetString("collection", "")); collection != "" {
				q.Set("collection", collection)
			}
			argsMap := req.GetArguments()
			if fromYear, ok := rawArgString(argsMap, "from_year"); ok {
				q.Set("from_year", fromYear)
			}
			if toYear, ok := rawArgString(argsMap, "to_year"); ok {
				q.Set("to_year", toYear)
			}
			body, err := s.callAPI(ctx, "/api/search?"+q.Encode())
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(body), nil
		},
	)

	// --- gospel_get ----------------------------------------------------
	s.mcp.AddTool(
		mcp.NewTool("gospel_get",
			mcp.WithDescription("Retrieve scripture by reference, or any other record by type+id.\n\n"+
				"`reference` accepts:\n"+
				"  • single verse — \"1 Nephi 3:7\", \"Matt 5:14\"\n"+
				"  • verse range  — \"D&C 93:24-30\" (capped at 50 verses)\n"+
				"  • whole chapter — \"Mosiah 4\" (returns chapters row with full_content)\n"+
				"Book names may be full, the Church's abbreviations (1 Ne., Hel., Moro., JS-H, A of F), common short forms (Eth, Mt, Jn), or spoken ordinals (First Nephi); an unknown name is a 400, never a guess.\n\n"+
				"Set `cross_refs: true` on a single-verse or verse-range query to also "+
				"receive footnote-derived cross-references. Off by default.\n\n"+
				"For talks/manuals/books/study_aids, omit `reference` and pass `type` + `id`."),
			readOnlyAnnotations(),
			mcp.WithString("reference", mcp.Description("Scripture reference: \"1 Nephi 3:7\", \"D&C 93:24-30\", \"Mosiah 4\".")),
			mcp.WithString("type", mcp.Description("Record type for id lookups"),
				mcp.Enum("scriptures", "talks", "manuals", "books", "study_aids")),
			mcp.WithNumber("id", mcp.Description("Record id (with type=)")),
			mcp.WithBoolean("cross_refs", mcp.Description("Include footnote-derived cross-references (opt-in; default false). Ignored for chapter and type+id lookups.")),
			mcp.WithBoolean("strongs", mcp.Description("Include the KJV's word-by-word Strong's tagging for returned Old/New Testament verses (opt-in; default false).")),
			mcp.WithString("format", mcp.Description("For type+id fetches of talks, manuals, books and study aids: \"clean\" returns the content as plain prose, without the corpus's footnote markers, anchors and link targets (for a knowledge base; the default keeps them)."),
				mcp.Enum("clean")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			q := url.Values{}
			if ref := strings.TrimSpace(req.GetString("reference", "")); ref != "" {
				q.Set("reference", ref)
			} else {
				typ := strings.TrimSpace(req.GetString("type", ""))
				id := req.GetInt("id", 0)
				if typ == "" || id == 0 {
					return mcp.NewToolResultError("provide either reference, or both type and id"), nil
				}
				q.Set("type", typ)
				q.Set("id", fmt.Sprint(id))
			}
			if req.GetBool("cross_refs", false) {
				q.Set("cross_refs", "true")
			}
			if req.GetBool("strongs", false) {
				q.Set("strongs", "true")
			}
			if req.GetString("format", "") == "clean" {
				q.Set("format", "clean")
			}
			body, err := s.callAPI(ctx, "/api/get?"+q.Encode())
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(body), nil
		},
	)

	// --- gospel_related -------------------------------------------------
	s.mcp.AddTool(
		mcp.NewTool("gospel_related",
			mcp.WithDescription("Passages the library itself links to a passage, one or two hops out: chapter footnotes, Topical Guide / Bible Dictionary / Guide to the Scriptures entries, and the scripture citations in conference talks and manuals. Seed with a scripture `reference` (verse, range, or chapter) or with `type` (talks, manuals, study_aids) + `id`. Each result says how it was reached (via.edge, via.direction: out = the seed's own link, in = a link pointing at the seed; via.through names the passage in between on a two-hop result). Ranked by hops, then by how many links reach it. The list fills with the nearest hop first, so on a well-cited verse the default limit of 30 can hold nothing but one-hop manual citations; raise limit (cap 200) to reach talks and two-hop results."),
			readOnlyAnnotations(),
			mcp.WithString("reference", mcp.Description("Scripture reference: \"Ether 12:27\", \"D&C 93:24-30\", \"Mosiah 4\".")),
			mcp.WithString("type", mcp.Description("Record type for id seeds"), mcp.Enum("talks", "manuals", "study_aids")),
			mcp.WithNumber("id", mcp.Description("Record id (with type=)")),
			mcp.WithNumber("hops", mcp.Description("1 (default) or 2")),
			mcp.WithArray("kinds", mcp.Description("Subset of: verses, talks, manuals, aids (default all)"),
				mcp.Items(map[string]any{"type": "string", "enum": []string{"verses", "talks", "manuals", "aids"}})),
			mcp.WithNumber("limit", mcp.Description("Max results (default 30, cap 200)")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			q := url.Values{}
			if ref := strings.TrimSpace(req.GetString("reference", "")); ref != "" {
				q.Set("reference", ref)
			} else {
				typ := strings.TrimSpace(req.GetString("type", ""))
				id := req.GetInt("id", 0)
				if typ == "" || id == 0 {
					return mcp.NewToolResultError("provide either reference, or both type and id"), nil
				}
				q.Set("type", typ)
				q.Set("id", fmt.Sprint(id))
			}
			if hops := req.GetInt("hops", 0); hops > 0 {
				q.Set("hops", fmt.Sprint(hops))
			}
			if kinds := req.GetStringSlice("kinds", nil); len(kinds) > 0 {
				q.Set("kinds", strings.Join(kinds, ","))
			}
			if limit := req.GetInt("limit", 0); limit > 0 {
				q.Set("limit", fmt.Sprint(limit))
			}
			body, err := s.callAPI(ctx, "/api/related?"+q.Encode())
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(body), nil
		},
	)

	// --- gospel_citations ----------------------------------------------
	s.mcp.AddTool(
		mcp.NewTool("gospel_citations",
			mcp.WithDescription("Who has cited a verse: General Conference talks, Journal of Discourses and other sources, answered live by the BYU Scripture Citation Index (scriptures.byu.edu) and kept for a day. Each citation has the index's locator (reference), speaker, title, a link to it in the index (index_url), and where the index carries one a link to the talk at churchofjesuschrist.org (talk_url; many rows have only index_url). The locator is the index's own: conference talks are year, A or O for the April or October conference, and a number the index assigns (\"1989-O:54\"; recent conferences show 0); Journal of Discourses entries are volume:page (\"JD 19:81b\"). count is the number of citation rows, one per place a talk cites the verse, so a talk citing it three times appears three times; unique_sources is the number of distinct citing talks. limit trims the rows returned (newest conference first, as the index orders them) without changing either count. The data is BYU's."),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithOpenWorldHintAnnotation(true), // it asks BYU's site
			mcp.WithString("reference", mcp.Required(), mcp.Description("A verse or verse range: \"Ether 12:27\", \"D&C 93:24-30\".")),
			mcp.WithNumber("limit", mcp.Description("Return only the first N citation rows (default all)")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			ref := strings.TrimSpace(req.GetString("reference", ""))
			if ref == "" {
				return mcp.NewToolResultError("reference is required"), nil
			}
			q := url.Values{"reference": {ref}}
			if limit := req.GetInt("limit", 0); limit > 0 {
				q.Set("limit", fmt.Sprint(limit))
			}
			body, err := s.callAPI(ctx, "/api/citations?"+q.Encode())
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(body), nil
		},
	)

	// --- Strong's concordance ------------------------------------------
	s.mcp.AddTool(
		mcp.NewTool("strongs_define",
			mcp.WithDescription("Look up a Strong's number (H7225 Hebrew, G26 Greek): lemma, transliteration, Strong's 1890 definition and KJV usage, derivation, the STEPBible modern gloss and definition, and how many KJV verses carry it."),
			readOnlyAnnotations(),
			mcp.WithString("number", mcp.Required(), mcp.Description("A Strong's number: H7225, G26 (leading zeros are fine).")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			n := strings.TrimSpace(req.GetString("number", ""))
			if n == "" {
				return mcp.NewToolResultError("number is required (e.g. H7225 or G26)"), nil
			}
			body, err := s.callAPI(ctx, "/api/strongs/define?"+url.Values{"number": {n}}.Encode())
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(body), nil
		},
	)

	s.mcp.AddTool(
		mcp.NewTool("strongs_search",
			mcp.WithDescription("Reverse lookup: Strong's entries for an English word, gloss or transliteration (e.g. \"love\" -> G25, G26, G5368, H157...), best matches first. It matches English text, not concepts: an exact gloss or transliteration scores 100, the word in the KJV definition 60, the word inside the gloss 40, the word in Strong's definition 20. An entry whose gloss uses a different English word does not appear (H2603 chanan is under \"gracious\", not \"grace\"); search the related word too."),
			readOnlyAnnotations(),
			mcp.WithString("word", mcp.Required(), mcp.Description("An English word, gloss or transliteration.")),
			mcp.WithNumber("max_results", mcp.Description("Max results (default 20, cap 100)")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			word := strings.TrimSpace(req.GetString("word", ""))
			if word == "" {
				return mcp.NewToolResultError("word is required"), nil
			}
			q := url.Values{"word": {word}}
			if n := req.GetInt("max_results", 0); n > 0 {
				q.Set("limit", fmt.Sprint(n))
			}
			body, err := s.callAPI(ctx, "/api/strongs/search?"+q.Encode())
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(body), nil
		},
	)

	s.mcp.AddTool(
		mcp.NewTool("strongs_for_verse",
			mcp.WithDescription("A KJV verse or range (\"John 3:16\", \"Genesis 1:1-3\") with its word-by-word Strong's tagging from CrossWire's KJV: each word or phrase with the Hebrew/Greek number(s) behind it, the lemma and a brief gloss. KJV Old and New Testaments only."),
			readOnlyAnnotations(),
			mcp.WithString("reference", mcp.Required(), mcp.Description("A KJV verse or range: \"John 3:16\", \"Genesis 1:1-3\".")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			ref := strings.TrimSpace(req.GetString("reference", ""))
			if ref == "" {
				return mcp.NewToolResultError("reference is required"), nil
			}
			body, err := s.callAPI(ctx, "/api/strongs/verse?"+url.Values{"reference": {ref}}.Encode())
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(body), nil
		},
	)

	// --- gospel_list ---------------------------------------------------
	s.mcp.AddTool(
		mcp.NewTool("gospel_list",
			mcp.WithDescription("List available content and filter values. type=scriptures returns volume summaries (pass volume to list books in that volume); type=talks lists every conference session with its talk count, newest first; type=manuals lists collections; type=books lists collections; type=study_aids returns per-aid-type counts (tg/bd/gs/jst); type=filters returns the full search filter catalog (volumes/books, talk year bounds, and all collections); omit type for overall stats."),
			readOnlyAnnotations(),
			mcp.WithString("type", mcp.Description("Content type to list (omit for overall stats)"),
				mcp.Enum("scriptures", "talks", "manuals", "books", "study_aids", "filters")),
			mcp.WithString("volume", mcp.Description("With type=scriptures, list books inside this volume (e.g. \"Book of Mormon\" or \"bofm\").")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			q := url.Values{}
			if typ := strings.TrimSpace(req.GetString("type", "")); typ != "" {
				q.Set("type", typ)
			}
			if vol := strings.TrimSpace(req.GetString("volume", "")); vol != "" {
				q.Set("volume", vol)
			}
			body, err := s.callAPI(ctx, "/api/list?"+q.Encode())
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(body), nil
		},
	)
}
