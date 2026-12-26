// Package mcpoauth implements OAuth 2.1 authorization with PKCE (S256),
// RFC 9728 Protected Resource Metadata, RFC 8414 Authorization Server Metadata,
// and RFC 7591 Dynamic Client Registration for gospel-engine's /mcp endpoint.
package mcpoauth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	// AccessTokenPrefix and RefreshTokenPrefix distinguish OAuth bearer tokens
	// from api_tokens ("stdy_") so malformed inputs are rejected before hitting
	// Postgres and OAuth tokens are never confused with API keys.
	AccessTokenPrefix  = "mcp_at_"
	RefreshTokenPrefix = "mcp_rt_"

	ScopeRead = "mcp:read"
)

// DefaultHostedRedirects are the exact HTTPS callback URLs allowlisted for
// remote/hosted MCP clients (Antigravity local & Remote Agents, claude.ai).
var DefaultHostedRedirects = []string{
	"https://antigravity.google/oauth-callback",
	"https://antigravity.google.com/oauth/callback",
	"https://claude.ai/api/mcp/auth_callback",
	"https://claude.com/api/mcp/auth_callback",
}

// LooksLikeAccessToken reports whether raw has the exact shape of an OAuth
// access token: "mcp_at_" followed by 64 lowercase hex characters.
func LooksLikeAccessToken(raw string) bool {
	return looksLikePrefixedHex(raw, AccessTokenPrefix, 64)
}

// LooksLikeRefreshToken reports whether raw has the exact shape of an OAuth
// refresh token: "mcp_rt_" followed by 64 lowercase hex characters.
func LooksLikeRefreshToken(raw string) bool {
	return looksLikePrefixedHex(raw, RefreshTokenPrefix, 64)
}

// LooksLikeAuthCode reports whether raw has the exact shape of an authorization
// code issued by this server (64 lowercase hex characters).
func LooksLikeAuthCode(raw string) bool {
	return looksLikePrefixedHex(raw, "", 64)
}

func looksLikePrefixedHex(raw, prefix string, hexLen int) bool {
	if len(raw) != len(prefix)+hexLen || !strings.HasPrefix(raw, prefix) {
		return false
	}
	for i := len(prefix); i < len(raw); i++ {
		c := raw[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// HashSecret returns the lowercase SHA-256 hex digest of raw.
func HashSecret(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// RandomHex returns n random bytes encoded as 2*n lowercase hex characters.
func RandomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("crypto/rand: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// ValidateRedirectURI checks whether raw is an allowed MCP OAuth redirect URI:
// either a loopback HTTP URI with an explicit port (1..65535) or an exact match
// in the hosted HTTPS allowlist (DefaultHostedRedirects + extraHosted).
func ValidateRedirectURI(raw string, extraHosted []string) (isLoopback bool, host string, err error) {
	if raw == "" || len(raw) > 512 {
		return false, "", errors.New("redirect_uri is empty or too long")
	}
	if strings.ContainsAny(raw, "\x00\r\n\t ") {
		return false, "", errors.New("redirect_uri contains whitespace or control bytes")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false, "", errors.New("redirect_uri is not a valid URL")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return false, "", errors.New("redirect_uri must not contain a fragment")
	}
	if u.User != nil {
		return false, "", errors.New("redirect_uri must not contain userinfo")
	}
	if strings.Contains(u.Path, "..") || strings.Contains(u.RawPath, "..") {
		return false, "", errors.New("redirect_uri path must not contain ..")
	}

	switch u.Scheme {
	case "http":
		h := u.Hostname()
		if h != "127.0.0.1" && h != "localhost" && h != "::1" {
			return false, "", errors.New("http redirect_uri must use loopback host")
		}
		pStr := u.Port()
		if pStr == "" {
			return false, "", errors.New("loopback redirect_uri must include an explicit port")
		}
		p, err := strconv.Atoi(pStr)
		if err != nil || p < 1 || p > 65535 {
			return false, "", errors.New("loopback redirect_uri port out of range")
		}
		return true, h, nil
	case "https":
		if slices.Contains(DefaultHostedRedirects, raw) {
			return false, u.Hostname(), nil
		}
		for _, extra := range extraHosted {
			if strings.HasPrefix(extra, "https://") && raw == extra {
				return false, u.Hostname(), nil
			}
		}
		return false, "", errors.New("https redirect_uri is not on the allowlist")
	default:
		return false, "", errors.New("redirect_uri scheme must be http (loopback) or https (allowlisted)")
	}
}

// RedirectMatchesRegistered checks whether supplied matches one of registered.
// Hosted HTTPS URIs require exact byte-for-byte equality.
// Loopback HTTP URIs follow RFC 8252 section 7.3: exact byte-for-byte match on
// scheme, host, path, and query, allowing any valid ephemeral port 1..65535.
func RedirectMatchesRegistered(supplied string, registered []string, extraHosted []string) bool {
	isLoop, _, err := ValidateRedirectURI(supplied, extraHosted)
	if err != nil {
		return false
	}
	if !isLoop {
		return slices.Contains(registered, supplied)
	}
	su, err := url.Parse(supplied)
	if err != nil {
		return false
	}
	for _, reg := range registered {
		regLoop, _, rerr := ValidateRedirectURI(reg, extraHosted)
		if rerr != nil || !regLoop {
			continue
		}
		ru, rerr := url.Parse(reg)
		if rerr != nil {
			continue
		}
		if su.Scheme == ru.Scheme &&
			su.Hostname() == ru.Hostname() &&
			su.EscapedPath() == ru.EscapedPath() &&
			su.RawQuery == ru.RawQuery {
			return true
		}
	}
	return false
}

// ClientKindFromRedirect derives a bounded client category for structured
// audit logs purely from the redirect URI, never from free-form client_name.
func ClientKindFromRedirect(redir string) string {
	u, err := url.Parse(redir)
	if err != nil {
		return "other"
	}
	h := strings.ToLower(u.Hostname())
	switch {
	case h == "antigravity.google" || h == "antigravity.google.com":
		return "agy"
	case h == "claude.ai" || h == "claude.com":
		return "claude"
	case h == "127.0.0.1" && (u.Path == "/callback" || strings.HasPrefix(u.Path, "/callback/")):
		return "codex"
	case (h == "localhost" || h == "::1") && u.Path == "/callback":
		return "claude"
	default:
		return "other"
	}
}

// TargetDescription renders a human-readable destination for the consent page.
func TargetDescription(redir string) string {
	u, err := url.Parse(redir)
	if err != nil {
		return "unknown destination"
	}
	h := u.Hostname()
	switch h {
	case "127.0.0.1", "localhost", "::1":
		return fmt.Sprintf("a program on this computer (%s)", h)
	default:
		return h
	}
}

// SanitizeClientName strips Unicode control (Cc) and format/BiDi (Cf) runes,
// collapses whitespace, and caps length at 80 runes.
func SanitizeClientName(raw string) string {
	var b strings.Builder
	inSpace := true
	runes := 0
	for _, r := range raw {
		if unicode.IsSpace(r) {
			if !inSpace && runes < 80 {
				b.WriteByte(' ')
				runes++
				inSpace = true
			}
			continue
		}
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) || isBiDiRune(r) {
			continue
		}
		if runes >= 80 {
			break
		}
		b.WriteRune(r)
		runes++
		inSpace = false
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "Unnamed app"
	}
	return out
}

func isBiDiRune(r rune) bool {
	return (r >= 0x202A && r <= 0x202E) ||
		(r >= 0x2066 && r <= 0x2069) ||
		r == 0x200E || r == 0x200F || r == 0x061C
}

// ValidCodeChallenge checks an RFC 7636 S256 code_challenge (43..128 unpadded
// base64url characters).
func ValidCodeChallenge(s string) bool {
	if len(s) < 43 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}

// VerifyPKCES256 verifies an RFC 7636 code_verifier against an S256 challenge.
func VerifyPKCES256(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 || !ValidCodeChallenge(challenge) {
		return false
	}
	for i := 0; i < len(verifier); i++ {
		c := verifier[i]
		ok := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '.' || c == '_' || c == '~'
		if !ok {
			return false
		}
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

// RealIPFromRequest extracts the caller IP from X-Real-IP ONLY (which Traefik
// overwrites at the edge), falling back to r.RemoteAddr when absent or invalid.
// It deliberately ignores True-Client-IP and X-Forwarded-For so outside callers
// cannot spoof their IP.
func RealIPFromRequest(r *http.Request) string {
	if raw := strings.TrimSpace(r.Header.Get("X-Real-IP")); raw != "" {
		if addr, err := netip.ParseAddr(raw); err == nil {
			return addr.Unmap().String()
		}
	}
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	if addr, err := netip.ParseAddr(strings.TrimSpace(host)); err == nil {
		return addr.Unmap().String()
	}
	return host
}

// ClientIPKey returns the rate-limit bucket key for r: exact IPv4 address, or
// the /64 prefix for IPv6 addresses (RFC 6177 / single-subscriber granularity).
func ClientIPKey(r *http.Request) string {
	ipStr := RealIPFromRequest(r)
	addr, err := netip.ParseAddr(ipStr)
	if err != nil {
		return ipStr
	}
	addr = addr.Unmap()
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}
