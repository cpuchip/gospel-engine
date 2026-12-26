package mcpoauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	// Distinct signing purposes ensure a cookie token cannot pass as a consent
	// form token or vice versa.
	PurposePending = "mcp-oauth-pending"
	PurposeConsent = "mcp-oauth-consent"
)

// PendingRequest is the stateless payload carried in __Host-engine_mcp_req
// across the Google sign-in round trip.
type PendingRequest struct {
	ClientID      string `json:"cid"`
	RedirectURI   string `json:"redir"`
	CodeChallenge string `json:"ch"`
	Resource      string `json:"res"`
	Scope         string `json:"scp"`
	State         string `json:"st"`
	Exp           int64  `json:"exp"`
}

// ConsentPayload is the stateless payload embedded in the consent form's hidden
// req_sig field, bound to the current browser session's CSRF token so open tabs
// cannot cross-approve each other.
type ConsentPayload struct {
	CSRF          string `json:"csrf"`
	ClientID      string `json:"cid"`
	RedirectURI   string `json:"redir"`
	CodeChallenge string `json:"ch"`
	Resource      string `json:"res"`
	Scope         string `json:"scp"`
	State         string `json:"st"`
	Exp           int64  `json:"exp"`
}

// Signer signs and verifies short-lived stateless OAuth request payloads using
// an ephemeral 32-byte key generated at process start (never reusing
// GOOGLE_CLIENT_SECRET or DATABASE_URL).
type Signer struct {
	key []byte
}

// NewSigner creates a Signer with a fresh 32-byte crypto/rand key.
func NewSigner() *Signer {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic(err)
	}
	return &Signer{key: k}
}

// NewSignerWithKey creates a Signer with an explicit key (for tests).
func NewSignerWithKey(k []byte) *Signer {
	cp := make([]byte, len(k))
	copy(cp, k)
	return &Signer{key: cp}
}

// Sign marshals payload and appends a domain-separated HMAC-SHA256 tag.
func (s *Signer) Sign(purpose string, payload any) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding.EncodeToString(raw)
	tag := s.mac(purpose, enc)
	return enc + "." + tag, nil
}

// Verify checks the domain-separated HMAC-SHA256 tag and unmarshals the payload.
func (s *Signer) Verify(purpose, token string, out any) error {
	enc, tag, ok := strings.Cut(token, ".")
	if !ok || enc == "" || tag == "" {
		return errors.New("malformed signed token")
	}
	want := s.mac(purpose, enc)
	if !hmac.Equal([]byte(want), []byte(tag)) {
		return errors.New("invalid signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return errors.New("malformed payload encoding")
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errors.New("malformed payload json")
	}
	return nil
}

// VerifyPending verifies a PurposePending cookie token and checks expiry.
func (s *Signer) VerifyPending(token string, now time.Time) (*PendingRequest, error) {
	var p PendingRequest
	if err := s.Verify(PurposePending, token, &p); err != nil {
		return nil, err
	}
	if now.Unix() >= p.Exp {
		return nil, errors.New("pending request expired")
	}
	return &p, nil
}

// VerifyConsent verifies a PurposeConsent form token and checks expiry.
func (s *Signer) VerifyConsent(token string, now time.Time) (*ConsentPayload, error) {
	var c ConsentPayload
	if err := s.Verify(PurposeConsent, token, &c); err != nil {
		return nil, err
	}
	if now.Unix() >= c.Exp {
		return nil, errors.New("consent form expired")
	}
	return &c, nil
}

func (s *Signer) mac(purpose, enc string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(purpose))
	m.Write([]byte{0})
	m.Write([]byte(enc))
	return hex.EncodeToString(m.Sum(nil))
}
