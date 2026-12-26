// Command gospel-mcp is the thin MCP client that bridges stdio JSON-RPC
// (used by VS Code Copilot, Claude Desktop, etc.) to the hosted
// gospel-engine HTTP API at engine.ibeco.me.
//
// On startup the client checks the server's /api/version endpoint and,
// if the running version differs from the server's, downloads the new
// platform-specific binary, verifies its SHA-256, and atomically swaps.
// Self-update can be disabled with GOSPEL_AUTO_UPDATE=false.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/cpuchip/gospel-engine/internal/selfupdate"
)

// Build-time version. The Dockerfile bakes this in via -ldflags.
var version = "dev"

// defaultEndpoint is where the client goes when GOSPEL_ENGINE_URL is unset.
// It must be the live host: study.ibeco.me answers 404, which made every
// search fail for anyone who ran the downloaded binary without setting the
// variable.
const defaultEndpoint = "https://engine.ibeco.me"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version" || os.Args[1] == "version") {
		fmt.Println("gospel-mcp " + version)
		return
	}

	endpoint := envOr("GOSPEL_ENGINE_URL", defaultEndpoint)
	token := os.Getenv("GOSPEL_ENGINE_TOKEN")
	autoUpdate := envOr("GOSPEL_AUTO_UPDATE", "true") != "false"

	if autoUpdate {
		// Best-effort, runs in the foreground so a successful update can
		// re-exec before we touch stdio.
		if err := selfupdate.Check(endpoint, version); err != nil {
			log.Printf("self-update skipped: %v", err)
		}
	}

	cli := &client{
		endpoint: strings.TrimRight(endpoint, "/"),
		token:    token,
		http:     &http.Client{Timeout: 30 * time.Second},
	}
	if err := cli.serve(); err != nil {
		log.Fatalf("mcp server error: %v", err)
	}
}

// ===== JSON-RPC types =====

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResp struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id,omitempty"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type contentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ===== client =====

type client struct {
	endpoint string
	token    string
	http     *http.Client
}

func (c *client) serve() error {
	reader := bufio.NewReader(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)

	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		var req rpcReq
		if err := json.Unmarshal(line, &req); err != nil {
			send(encoder, rpcResp{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
			continue
		}
		c.handle(encoder, &req)
	}
}

func (c *client) handle(enc *json.Encoder, req *rpcReq) {
	switch req.Method {
	case "initialize":
		send(enc, rpcResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
			"protocolVersion": "2024-11-05",
			"serverInfo":      map[string]string{"name": "gospel-engine", "version": version},
			"capabilities":    map[string]any{"tools": map[string]any{}},
		}})
	case "tools/list":
		send(enc, rpcResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": tools}})
	case "tools/call":
		c.handleToolCall(enc, req)
	case "notifications/initialized":
		// no-op
	default:
		// JSON-RPC 2.0: notifications (no id) MUST NOT receive a
		// response, even an error. Only error on real requests.
		if req.ID != nil {
			send(enc, rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32601, Message: "method not found"}})
		}
	}
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (c *client) handleToolCall(enc *json.Encoder, req *rpcReq) {
	var p toolCallParams
	if err := json.Unmarshal(req.Params, &p); err != nil {
		send(enc, rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: -32602, Message: "invalid params"}})
		return
	}
	text, err := c.dispatchTool(p.Name, p.Arguments)
	if err != nil {
		send(enc, rpcResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
			"content": []contentItem{{Type: "text", Text: fmt.Sprintf("Error: %v", err)}},
			"isError": true,
		}})
		return
	}
	send(enc, rpcResp{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
		"content": []contentItem{{Type: "text", Text: text}},
	}})
}

func (c *client) dispatchTool(name string, args json.RawMessage) (string, error) {
	switch name {
	case "gospel_search":
		// Decode into a struct of json.RawMessage so keys match case-insensitively
		// (e.g. "Query", "LIMIT" as Go struct unmarshaling did) while each field
		// decodes independently: mistyped pre-existing fields keep tolerant
		// behavior without dropping valid new filters, and new text/year fields
		// validate strictly.
		var raw struct {
			Query      json.RawMessage `json:"query"`
			Mode       json.RawMessage `json:"mode"`
			Sources    json.RawMessage `json:"sources"`
			Limit      json.RawMessage `json:"limit"`
			Speaker    json.RawMessage `json:"speaker"`
			Volume     json.RawMessage `json:"volume"`
			Book       json.RawMessage `json:"book"`
			Collection json.RawMessage `json:"collection"`
			FromYear   json.RawMessage `json:"from_year"`
			ToYear     json.RawMessage `json:"to_year"`
		}
		_ = json.Unmarshal(args, &raw)

		var (
			query   string
			mode    string
			sources []string
			limit   int
			speaker string
		)
		if len(raw.Query) > 0 {
			_ = json.Unmarshal(raw.Query, &query)
		}
		if len(raw.Mode) > 0 {
			_ = json.Unmarshal(raw.Mode, &mode)
		}
		if len(raw.Sources) > 0 {
			_ = json.Unmarshal(raw.Sources, &sources)
		}
		if len(raw.Limit) > 0 {
			_ = json.Unmarshal(raw.Limit, &limit)
		}
		if len(raw.Speaker) > 0 {
			_ = json.Unmarshal(raw.Speaker, &speaker)
		}

		q := url.Values{}
		q.Set("q", query)
		if mode != "" {
			q.Set("mode", mode)
		}
		if limit > 0 {
			q.Set("limit", fmt.Sprint(limit))
		}
		if len(sources) > 0 {
			q.Set("sources", strings.Join(sources, ","))
		}
		if strings.TrimSpace(speaker) != "" {
			q.Set("speaker", strings.TrimSpace(speaker))
		}
		for _, item := range []struct {
			name string
			val  json.RawMessage
		}{
			{"volume", raw.Volume},
			{"book", raw.Book},
			{"collection", raw.Collection},
		} {
			trimmed := bytes.TrimSpace(item.val)
			if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			var s string
			if err := json.Unmarshal(trimmed, &s); err != nil {
				return "", fmt.Errorf("invalid %s: must be a string", item.name)
			}
			if strings.TrimSpace(s) != "" {
				q.Set(item.name, strings.TrimSpace(s))
			}
		}
		if s, ok := rawJSONScalar(raw.FromYear); ok {
			q.Set("from_year", s)
		}
		if s, ok := rawJSONScalar(raw.ToYear); ok {
			q.Set("to_year", s)
		}
		return c.callJSON("GET", "/api/search?"+q.Encode(), nil)

	case "gospel_get":
		var a struct {
			Reference string `json:"reference"`
			Type      string `json:"type"`
			ID        int64  `json:"id"`
			CrossRefs bool   `json:"cross_refs"`
			Strongs   bool   `json:"strongs"`
		}
		_ = json.Unmarshal(args, &a)
		q := url.Values{}
		if a.Reference != "" {
			q.Set("reference", a.Reference)
		} else {
			q.Set("type", a.Type)
			q.Set("id", fmt.Sprint(a.ID))
		}
		if a.CrossRefs {
			q.Set("cross_refs", "true")
		}
		if a.Strongs {
			q.Set("strongs", "true")
		}
		return c.callJSON("GET", "/api/get?"+q.Encode(), nil)

	case "gospel_related":
		var a struct {
			Reference string   `json:"reference"`
			Type      string   `json:"type"`
			ID        int64    `json:"id"`
			Hops      int      `json:"hops"`
			Kinds     []string `json:"kinds"`
			Limit     int      `json:"limit"`
		}
		_ = json.Unmarshal(args, &a)
		q := url.Values{}
		if a.Reference != "" {
			q.Set("reference", a.Reference)
		} else {
			q.Set("type", a.Type)
			q.Set("id", fmt.Sprint(a.ID))
		}
		if a.Hops > 0 {
			q.Set("hops", fmt.Sprint(a.Hops))
		}
		if len(a.Kinds) > 0 {
			q.Set("kinds", strings.Join(a.Kinds, ","))
		}
		if a.Limit > 0 {
			q.Set("limit", fmt.Sprint(a.Limit))
		}
		return c.callJSON("GET", "/api/related?"+q.Encode(), nil)

	case "gospel_citations":
		var a struct {
			Reference string `json:"reference"`
		}
		_ = json.Unmarshal(args, &a)
		return c.callJSON("GET", "/api/citations?"+url.Values{"reference": {a.Reference}}.Encode(), nil)

	case "strongs_define":
		var a struct {
			Number string `json:"number"`
		}
		_ = json.Unmarshal(args, &a)
		return c.callJSON("GET", "/api/strongs/define?"+url.Values{"number": {a.Number}}.Encode(), nil)

	case "strongs_search":
		var a struct {
			Word       string `json:"word"`
			MaxResults int    `json:"max_results"`
		}
		_ = json.Unmarshal(args, &a)
		q := url.Values{"word": {a.Word}}
		if a.MaxResults > 0 {
			q.Set("limit", fmt.Sprint(a.MaxResults))
		}
		return c.callJSON("GET", "/api/strongs/search?"+q.Encode(), nil)

	case "strongs_for_verse":
		var a struct {
			Reference string `json:"reference"`
		}
		_ = json.Unmarshal(args, &a)
		return c.callJSON("GET", "/api/strongs/verse?"+url.Values{"reference": {a.Reference}}.Encode(), nil)

	case "gospel_list":
		var a struct {
			Type   string `json:"type"`
			Volume string `json:"volume"`
		}
		_ = json.Unmarshal(args, &a)
		q := url.Values{}
		if a.Type != "" {
			q.Set("type", a.Type)
		}
		if strings.TrimSpace(a.Volume) != "" {
			q.Set("volume", strings.TrimSpace(a.Volume))
		}
		return c.callJSON("GET", "/api/list?"+q.Encode(), nil)

	default:
		return "", fmt.Errorf("unknown tool: %s", name)
	}
}

func (c *client) callJSON(method, path string, body any) (string, error) {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.endpoint+path, rdr)
	if err != nil {
		return "", err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(raw))
	}
	// Pretty-print for the LLM.
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err == nil {
		return pretty.String(), nil
	}
	return string(raw), nil
}

func send(enc *json.Encoder, resp rpcResp) {
	_ = enc.Encode(resp)
}

// rawJSONScalar converts a JSON scalar (string or number) to text so /api/search
// can validate it (e.g. "1990" works; "1990s", 1990.5, and 0 are rejected with
// a 400 naming the field instead of being silently dropped).
func rawJSONScalar(raw json.RawMessage) (string, bool) {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return "", false
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return "", false
		}
		return s, true
	}
	return string(b), true
}

func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// ===== tool definitions exposed to the MCP client =====

var tools = []map[string]any{
	{
		"name":        "gospel_search",
		"description": "Search scriptures, conference talks, manuals, books, and study aids (Topical Guide, Bible Dictionary, Guide to the Scriptures, JST excerpts). Modes: keyword (FTS), semantic (vector), hybrid (RRF merge — default).",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":      map[string]any{"type": "string", "description": "Natural-language search query"},
				"mode":       map[string]any{"type": "string", "enum": []string{"keyword", "semantic", "hybrid"}, "description": "Search mode (default: hybrid)"},
				"sources":    map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"scriptures", "talks", "manuals", "books", "study_aids"}}, "description": "Subset of: scriptures, talks, manuals, books, study_aids"},
				"limit":      map[string]any{"type": "integer", "description": "Max results (default 20, cap 100)"},
				"speaker":    map[string]any{"type": "string", "description": "Only talks by this speaker (case-insensitive substring); implies sources = talks"},
				"volume":     map[string]any{"type": "string", "description": "Narrow scriptures to one standard work (e.g. Old Testament, ot, Book of Mormon, bofm)"},
				"book":       map[string]any{"type": "string", "description": "Narrow scriptures to one book (e.g. Alma, 1 Nephi, Enos, D&C)"},
				"collection": map[string]any{"type": "string", "description": "Narrow manuals, books, or study_aids to one collection (e.g. general-handbook, lecture-on-faith, tg)"},
				"from_year":  map[string]any{"type": "integer", "description": "Only talks from this conference year onward (inclusive)"},
				"to_year":    map[string]any{"type": "integer", "description": "Only talks up to this conference year (inclusive)"},
			},
			"required": []string{"query"},
		},
	},
	{
		"name": "gospel_get",
		"description": "Retrieve scripture by reference, or any other record by type+id.\n\n" +
			"`reference` accepts:\n" +
			"  • single verse — \"1 Nephi 3:7\", \"Matt 5:14\"\n" +
			"  • verse range  — \"D&C 93:24-30\" (capped at 50 verses)\n" +
			"  • whole chapter — \"Mosiah 4\" (returns chapters row with full_content)\n\n" +
			"Response shape:\n" +
			"  • single/range → {source_type:\"scriptures\", reference_query, verses:[...]}\n" +
			"  • chapter      → {source_type:\"chapters\", reference_query, chapter:{...}}\n\n" +
			"Set `cross_refs: true` on a single-verse or verse-range query to also " +
			"receive a `cross_references` array (footnote-derived links to other " +
			"passages, deduped across the range). Off by default to keep responses lean.\n\n" +
			"For talks/manuals/books/study_aids, omit `reference` and pass `type` + `id`.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"reference": map[string]any{
					"type":        "string",
					"description": "Scripture reference: \"1 Nephi 3:7\", \"D&C 93:24-30\", \"Mosiah 4\".",
				},
				"type": map[string]any{"type": "string", "enum": []string{"scriptures", "talks", "manuals", "books", "study_aids"}},
				"id":   map[string]any{"type": "integer"},
				"strongs": map[string]any{
					"type":        "boolean",
					"description": "Include the KJV's word-by-word Strong's tagging for returned Old/New Testament verses (opt-in; default false).",
				},
				"cross_refs": map[string]any{
					"type":        "boolean",
					"description": "Include footnote-derived cross-references for returned verses (opt-in; default false). Ignored for chapter and type+id lookups.",
				},
			},
		},
	},
	{
		"name":        "gospel_related",
		"description": "Passages the library itself links to a passage, one or two hops out: chapter footnotes, Topical Guide / Bible Dictionary / Guide to the Scriptures entries, and the scripture citations in conference talks and manuals. Seed with a scripture `reference` (verse, range, or chapter) or with `type` (talks, manuals, study_aids) + `id`. Each result says how it was reached (via.edge, via.direction: out = the seed's own link, in = a link pointing at the seed; via.through names the passage in between on a two-hop result). Ranked by hops, then by how many links reach it.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"reference": map[string]any{"type": "string", "description": "Scripture reference: \"Ether 12:27\", \"D&C 93:24-30\", \"Mosiah 4\"."},
				"type":      map[string]any{"type": "string", "enum": []string{"talks", "manuals", "study_aids"}},
				"id":        map[string]any{"type": "integer"},
				"hops":      map[string]any{"type": "integer", "description": "1 (default) or 2"},
				"kinds":     map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": []string{"verses", "talks", "manuals", "aids"}}, "description": "Subset of: verses, talks, manuals, aids (default all)"},
				"limit":     map[string]any{"type": "integer", "description": "Max results (default 30, cap 200)"},
			},
		},
	},
	{
		"name":        "gospel_citations",
		"description": "Who has cited a verse: General Conference talks, Journal of Discourses and other sources, answered live by the BYU Scripture Citation Index (scriptures.byu.edu) and kept for a day. Each citation has the index's locator (e.g. \"1989-O:54\"), speaker, title, a link to it in the index, and for conference talks a link to the talk at churchofjesuschrist.org. The data is BYU's.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"reference": map[string]any{"type": "string", "description": "A verse or verse range: \"Ether 12:27\", \"D&C 93:24-30\"."},
			},
			"required": []string{"reference"},
		},
	},
	{
		"name":        "strongs_define",
		"description": "Look up a Strong's number (H7225 Hebrew, G26 Greek): lemma, transliteration, Strong's 1890 definition and KJV usage, derivation, the STEPBible modern gloss and definition, and how many KJV verses carry it.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"number": map[string]any{"type": "string", "description": "A Strong's number: H7225, G26."},
		}, "required": []string{"number"}},
	},
	{
		"name":        "strongs_search",
		"description": "Reverse lookup: Strong's entries for an English word, gloss or transliteration (e.g. \"love\" -> G25, G26, G5368, H157...), best matches first.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"word":        map[string]any{"type": "string", "description": "An English word, gloss or transliteration."},
			"max_results": map[string]any{"type": "integer", "description": "Max results (default 20, cap 100)"},
		}, "required": []string{"word"}},
	},
	{
		"name":        "strongs_for_verse",
		"description": "A KJV verse or range (\"John 3:16\", \"Genesis 1:1-3\") with its word-by-word Strong's tagging from CrossWire's KJV: each word or phrase with the Hebrew/Greek number(s) behind it, the lemma and a brief gloss. KJV Old and New Testaments only.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"reference": map[string]any{"type": "string", "description": "A KJV verse or range: \"John 3:16\"."},
		}, "required": []string{"reference"}},
	},
	{
		"name":        "gospel_list",
		"description": "List available content and filter values. type=scriptures returns volume summaries (pass volume for books); type=talks lists conference sessions; type=manuals lists collections; type=books lists collections; type=study_aids returns per-aid-type counts (tg/bd/gs/jst); type=filters returns the full search filter catalog; omit type for overall stats.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"type":   map[string]any{"type": "string", "enum": []string{"scriptures", "talks", "manuals", "books", "study_aids", "filters"}},
				"volume": map[string]any{"type": "string", "description": "With type=scriptures, list books in this volume"},
			},
		},
	},
}
