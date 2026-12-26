package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestXRealIPOnlyUsesXRealIP(t *testing.T) {
	var got string
	h := xRealIPOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.RemoteAddr
	}))

	// X-Real-IP wins; True-Client-IP and X-Forwarded-For are ignored.
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.RemoteAddr = "172.18.0.2:41234"
	req.Header.Set("True-Client-IP", "192.0.2.77")
	req.Header.Set("X-Forwarded-For", "198.51.100.42, 172.18.0.2")
	req.Header.Set("X-Real-IP", "203.0.113.9")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got != "203.0.113.9" {
		t.Fatalf("RemoteAddr = %q, want 203.0.113.9", got)
	}

	// Without X-Real-IP, True-Client-IP is still ignored and the connection IP is kept.
	req = httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.RemoteAddr = "172.18.0.2:41234"
	req.Header.Set("True-Client-IP", "192.0.2.77")
	req.Header.Set("X-Forwarded-For", "198.51.100.42")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got != "172.18.0.2" {
		t.Fatalf("RemoteAddr without X-Real-IP = %q, want 172.18.0.2", got)
	}

	// Invalid X-Real-IP falls back to the connection IP.
	req = httptest.NewRequest(http.MethodGet, "/api/health", nil)
	req.RemoteAddr = "172.18.0.2:41234"
	req.Header.Set("X-Real-IP", "not-an-ip")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got != "172.18.0.2" {
		t.Fatalf("RemoteAddr with invalid X-Real-IP = %q, want 172.18.0.2", got)
	}
}
