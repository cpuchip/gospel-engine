package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestDispatchSearchYearForwarding(t *testing.T) {
	var lastQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastQuery = r.URL.RawQuery
		fy := r.URL.Query().Get("from_year")
		ty := r.URL.Query().Get("to_year")
		if fy == "1990s" || fy == "0" || fy == "1990.5" {
			http.Error(w, "invalid from_year "+fy, http.StatusBadRequest)
			return
		}
		if ty == "2020s" {
			http.Error(w, "invalid to_year "+ty, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()

	cli := &client{endpoint: srv.URL, http: srv.Client()}

	// Quoted string year "1990" works.
	if _, err := cli.dispatchTool("gospel_search", json.RawMessage(`{"query":"faith","from_year":"1990","to_year":2025}`)); err != nil {
		t.Fatalf("quoted from_year failed: %v", err)
	}
	if !strings.Contains(lastQuery, "from_year=1990") || !strings.Contains(lastQuery, "to_year=2025") {
		t.Errorf("unexpected query %q", lastQuery)
	}

	// Unreadable, fractional, or zero years are forwarded and rejected (never dropped).
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{`{"query":"faith","from_year":"1990s"}`, "from_year"},
		{`{"query":"faith","from_year":1990.5}`, "from_year"},
		{`{"query":"faith","from_year":0}`, "from_year"},
		{`{"query":"faith","to_year":"2020s"}`, "to_year"},
	} {
		_, err := cli.dispatchTool("gospel_search", json.RawMessage(tc.raw))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want error naming %q", tc.raw, err, tc.want)
		}
	}
}

// TestDispatchSearchOldFieldsWrongTypeCompat pins pre-existing tolerant
// behavior on old gospel_search fields (query, mode, sources, limit, speaker):
// green on 77bade9, red on 852ca11, green here.
func TestDispatchSearchOldFieldsWrongTypeCompat(t *testing.T) {
	var lastQ url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastQ = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()
	cli := &client{endpoint: srv.URL, http: srv.Client()}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"quoted limit", `{"query":"faith","limit":"20"}`},
		{"numeric mode", `{"query":"faith","mode":123}`},
		{"string sources", `{"query":"faith","sources":"scriptures"}`},
		{"numeric speaker", `{"query":"faith","speaker":42}`},
	} {
		lastQ = nil
		if _, err := cli.dispatchTool("gospel_search", json.RawMessage(tc.raw)); err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
			continue
		}
		if lastQ.Get("q") != "faith" {
			t.Errorf("%s: q = %q, want faith", tc.name, lastQ.Get("q"))
		}
	}
}

// TestDispatchSearchMistypedOldFieldKeepsNewFilters verifies that a mistyped
// old field never silently drops valid new filters (or skips year validation).
func TestDispatchSearchMistypedOldFieldKeepsNewFilters(t *testing.T) {
	var lastQ url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastQ = r.URL.Query()
		if fy := lastQ.Get("from_year"); fy == "1990s" {
			http.Error(w, "invalid from_year 1990s", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()
	cli := &client{endpoint: srv.URL, http: srv.Client()}

	if _, err := cli.dispatchTool("gospel_search", json.RawMessage(`{"query":"faith","limit":"20","volume":"Book of Mormon","book":"Enos"}`)); err != nil {
		t.Fatalf("limit string + volume/book: %v", err)
	}
	if lastQ.Get("volume") != "Book of Mormon" || lastQ.Get("book") != "Enos" {
		t.Errorf("filters dropped: %v", lastQ)
	}

	if _, err := cli.dispatchTool("gospel_search", json.RawMessage(`{"query":"faith","sources":"scriptures","collection":"general-handbook"}`)); err != nil {
		t.Fatalf("sources string + collection: %v", err)
	}
	if lastQ.Get("collection") != "general-handbook" {
		t.Errorf("collection dropped: %v", lastQ)
	}

	if _, err := cli.dispatchTool("gospel_search", json.RawMessage(`{"query":"faith","mode":123,"from_year":2020,"to_year":"2025"}`)); err != nil {
		t.Fatalf("mode int + years: %v", err)
	}
	if lastQ.Get("from_year") != "2020" || lastQ.Get("to_year") != "2025" {
		t.Errorf("years dropped: %v", lastQ)
	}

	_, err := cli.dispatchTool("gospel_search", json.RawMessage(`{"query":"faith","limit":"20","from_year":"1990s"}`))
	if err == nil || !strings.Contains(err.Error(), "from_year") {
		t.Errorf("mistyped limit + bad from_year: err = %v, want error naming from_year", err)
	}
}

// TestDispatchSearchNewTextFieldsWrongType verifies wrong-typed volume, book,
// or collection returns an error naming the offending field.
func TestDispatchSearchNewTextFieldsWrongType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request should not have reached server: %s", r.URL.RawQuery)
	}))
	defer srv.Close()
	cli := &client{endpoint: srv.URL, http: srv.Client()}

	for _, tc := range []struct {
		field string
		raw   string
	}{
		{"volume", `{"query":"faith","volume":123}`},
		{"book", `{"query":"faith","book":["Alma"]}`},
		{"collection", `{"query":"faith","collection":true}`},
	} {
		_, err := cli.dispatchTool("gospel_search", json.RawMessage(tc.raw))
		if err == nil || !strings.Contains(err.Error(), tc.field) {
			t.Errorf("%s: err = %v, want error naming %q", tc.raw, err, tc.field)
		}
	}
}

// TestDispatchSearchCaseInsensitiveKeys verifies case-insensitive JSON keys
// (e.g. "Query", "LIMIT") continue to work as Go struct unmarshaling did.
func TestDispatchSearchCaseInsensitiveKeys(t *testing.T) {
	var lastQ url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastQ = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()
	cli := &client{endpoint: srv.URL, http: srv.Client()}

	raw := `{"Query":"faith","LIMIT":10,"Mode":"keyword","Book":"Enos","FROM_YEAR":"2020"}`
	if _, err := cli.dispatchTool("gospel_search", json.RawMessage(raw)); err != nil {
		t.Fatalf("case-insensitive keys failed: %v", err)
	}
	if lastQ.Get("q") != "faith" || lastQ.Get("limit") != "10" || lastQ.Get("mode") != "keyword" ||
		lastQ.Get("book") != "Enos" || lastQ.Get("from_year") != "2020" {
		t.Errorf("unexpected query params: %v", lastQ)
	}
}
