package api

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cpuchip/gospel-engine/internal/config"
	"github.com/go-chi/chi/v5/middleware"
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

// TestRouterIgnoresForgedTrueClientIPAndXForwardedFor exercises Server.Router()
// end to end so swapping chi's middleware.RealIP back in fails immediately.
func TestRouterIgnoresForgedTrueClientIPAndXForwardedFor(t *testing.T) {
	var buf bytes.Buffer
	saved := middleware.DefaultLogger
	middleware.DefaultLogger = middleware.RequestLogger(&middleware.DefaultLogFormatter{
		Logger:  log.New(&buf, "", 0),
		NoColor: true,
	})
	defer func() { middleware.DefaultLogger = saved }()

	router := (&Server{Cfg: &config.Config{Version: "test"}}).Router()

	// 1. With X-Real-IP present, forged True-Client-IP and X-Forwarded-For do not count.
	req := httptest.NewRequest(http.MethodGet, "/api/version", nil)
	req.RemoteAddr = "172.18.0.2:41234"
	req.Header.Set("True-Client-IP", "192.0.2.77")
	req.Header.Set("X-Forwarded-For", "198.51.100.42, 172.18.0.2")
	req.Header.Set("X-Real-IP", "203.0.113.9")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/version status = %d", rec.Code)
	}
	line := buf.String()
	if !strings.Contains(line, "203.0.113.9") || strings.Contains(line, "192.0.2.77") || strings.Contains(line, "198.51.100.42") {
		t.Fatalf("Router() logged wrong IP with X-Real-IP: %q", line)
	}

	// 2. Without X-Real-IP, forged True-Client-IP is ignored and the connection IP is logged.
	buf.Reset()
	req = httptest.NewRequest(http.MethodGet, "/api/version", nil)
	req.RemoteAddr = "172.18.0.2:41234"
	req.Header.Set("True-Client-IP", "192.0.2.77")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/version status = %d", rec.Code)
	}
	line = buf.String()
	if !strings.Contains(line, "172.18.0.2") || strings.Contains(line, "192.0.2.77") {
		t.Fatalf("Router() accepted forged True-Client-IP: %q", line)
	}

	// 3. Without X-Real-IP, forged X-Forwarded-For alone is ignored and the connection IP is logged.
	buf.Reset()
	req = httptest.NewRequest(http.MethodGet, "/api/version", nil)
	req.RemoteAddr = "172.18.0.2:41234"
	req.Header.Set("X-Forwarded-For", "198.51.100.42")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/version status = %d", rec.Code)
	}
	line = buf.String()
	if !strings.Contains(line, "172.18.0.2") || strings.Contains(line, "198.51.100.42") {
		t.Fatalf("Router() accepted forged X-Forwarded-For: %q", line)
	}
}
