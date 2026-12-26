package api

import (
	"net/http"

	"github.com/cpuchip/gospel-engine/internal/mcpoauth"
)

// xRealIPOnly sets r.RemoteAddr from X-Real-IP only (falling back to the
// connection address when absent or invalid). Unlike chi's middleware.RealIP,
// it ignores True-Client-IP and X-Forwarded-For, because Traefik overwrites
// X-Real-IP on every ingress request while passing True-Client-IP through from
// outside callers.
func xRealIPOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ip := mcpoauth.RealIPFromRequest(r); ip != "" {
			r.RemoteAddr = ip
		}
		next.ServeHTTP(w, r)
	})
}
