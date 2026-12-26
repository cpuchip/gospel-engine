package mcpserver

import (
	"context"
	"net/http"
	"net/url"
	"sort"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

// Every tool here only reads the engine's own corpus. The MCP library's
// defaults advertise tools as destructive and open-world, so each hint is
// asserted explicitly rather than trusting absence.
func TestToolsAdvertiseReadOnly(t *testing.T) {
	s := New(http.NotFoundHandler(), "test")
	tools := s.mcp.ListTools()

	var names []string
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	want := []string{"gospel_citations", "gospel_get", "gospel_list", "gospel_related", "gospel_search", "strongs_define", "strongs_for_verse", "strongs_search"}
	if len(names) != len(want) {
		t.Fatalf("registered tools = %v, want %v", names, want)
	}

	for _, name := range want {
		st, ok := tools[name]
		if !ok {
			t.Errorf("%s: not registered", name)
			continue
		}
		a := st.Tool.Annotations
		for label, got := range map[string]*bool{
			"readOnlyHint":    a.ReadOnlyHint,
			"destructiveHint": a.DestructiveHint,
			"idempotentHint":  a.IdempotentHint,
			"openWorldHint":   a.OpenWorldHint,
		} {
			if got == nil {
				t.Errorf("%s: %s unset (library default applies)", name, label)
			}
		}
		if a.ReadOnlyHint != nil && !*a.ReadOnlyHint {
			t.Errorf("%s: readOnlyHint = false, want true", name)
		}
		if a.DestructiveHint != nil && *a.DestructiveHint {
			t.Errorf("%s: destructiveHint = true, want false", name)
		}
		if a.IdempotentHint != nil && !*a.IdempotentHint {
			t.Errorf("%s: idempotentHint = false, want true", name)
		}
		// gospel_citations asks BYU's site, so it is honestly open-world; every
		// other tool reads only the engine's own corpus.
		wantOpen := name == "gospel_citations"
		if a.OpenWorldHint != nil && *a.OpenWorldHint != wantOpen {
			t.Errorf("%s: openWorldHint = %v, want %v", name, *a.OpenWorldHint, wantOpen)
		}
	}
}

func TestSearchAndListForwardFilters(t *testing.T) {
	var lastPath string
	var lastQuery url.Values
	stub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		lastQuery = r.URL.Query()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	s := New(stub, "test")
	tools := s.mcp.ListTools()

	res, err := tools["gospel_search"].Handler(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name: "gospel_search",
			Arguments: map[string]any{
				"query":      "faith",
				"mode":       "semantic",
				"volume":     "Book of Mormon",
				"book":       "Enos",
				"collection": "general-handbook",
				"from_year":  2020,
				"to_year":    2025,
				"speaker":    "Bednar",
				"limit":      5,
			},
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("gospel_search call failed: err=%v res=%+v", err, res)
	}
	if lastPath != "/api/search" {
		t.Fatalf("path = %q, want /api/search", lastPath)
	}
	wantParams := map[string]string{
		"q":          "faith",
		"mode":       "semantic",
		"volume":     "Book of Mormon",
		"book":       "Enos",
		"collection": "general-handbook",
		"from_year":  "2020",
		"to_year":    "2025",
		"speaker":    "Bednar",
		"limit":      "5",
	}
	for k, want := range wantParams {
		if got := lastQuery.Get(k); got != want {
			t.Errorf("query param %s = %q, want %q", k, got, want)
		}
	}

	res, err = tools["gospel_list"].Handler(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name: "gospel_list",
			Arguments: map[string]any{
				"type":   "scriptures",
				"volume": "Old Testament",
			},
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("gospel_list call failed: err=%v res=%+v", err, res)
	}
	if lastPath != "/api/list" || lastQuery.Get("type") != "scriptures" || lastQuery.Get("volume") != "Old Testament" {
		t.Errorf("gospel_list forwarded path=%q query=%v", lastPath, lastQuery)
	}
}

func TestSearchYearParsingNotDroppedSilently(t *testing.T) {
	stub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fy := r.URL.Query().Get("from_year")
		ty := r.URL.Query().Get("to_year")
		if fy != "" && fy != "1990" {
			http.Error(w, "invalid from_year "+fy, http.StatusBadRequest)
			return
		}
		if ty != "" && ty != "2020" {
			http.Error(w, "invalid to_year "+ty, http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	s := New(stub, "test")
	tool := s.mcp.ListTools()["gospel_search"]

	// String "1990" works.
	res, err := tool.Handler(context.Background(), mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      "gospel_search",
			Arguments: map[string]any{"query": "faith", "from_year": "1990", "to_year": float64(2020)},
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("quoted 1990 failed: err=%v res=%+v", err, res)
	}

	// "1990s", 1990.5, 0 must NOT be dropped silently; they must reach /api/search and error naming the field.
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"string 1990s", map[string]any{"query": "faith", "from_year": "1990s"}, "from_year"},
		{"float 1990.5", map[string]any{"query": "faith", "from_year": 1990.5}, "from_year"},
		{"zero from_year", map[string]any{"query": "faith", "from_year": float64(0)}, "from_year"},
		{"string to_year", map[string]any{"query": "faith", "to_year": "2020s"}, "to_year"},
	} {
		res, err := tool.Handler(context.Background(), mcp.CallToolRequest{
			Params: mcp.CallToolParams{Name: "gospel_search", Arguments: tc.args},
		})
		if err != nil {
			t.Fatalf("%s: unexpected transport error: %v", tc.name, err)
		}
		if !res.IsError {
			t.Errorf("%s: expected tool error, got success: %+v", tc.name, res)
			continue
		}
		if len(res.Content) == 0 {
			t.Errorf("%s: empty error content", tc.name)
			continue
		}
		tcText, _ := res.Content[0].(mcp.TextContent)
		if tcText.Text == "" || !containsStr(tcText.Text, tc.want) {
			t.Errorf("%s: error text %q does not name %q", tc.name, tcText.Text, tc.want)
		}
	}
}

func containsStr(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
