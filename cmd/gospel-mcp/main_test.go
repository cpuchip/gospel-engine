package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
