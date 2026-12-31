package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
)

const (
	AuthCookieName   = "pulse_token"
	AuthTokenEnvVar  = "PULSE_TOKEN"
	AuthTokenRandLen = 24 // 24 random bytes -> 32 URL-safe base64 characters (192 bits entropy)
)

// TokenAuth provides constant-time token authentication across HTTP, WebSocket,
// and HTTP/3 WebTransport endpoints using cookie, Bearer header, or query token.
type TokenAuth struct {
	enabled bool
	token   string
	digest  [32]byte
	source  string
}

// GenerateURLSafeToken generates a cryptographically random 32-character URL-safe token.
func GenerateURLSafeToken() (string, error) {
	var buf [AuthTokenRandLen]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("pulse-auth: generate token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// NewDisabledAuth returns a TokenAuth instance with authentication disabled.
func NewDisabledAuth() *TokenAuth {
	return &TokenAuth{
		enabled: false,
		source:  "disabled",
	}
}

// NewTokenAuth constructs an enabled TokenAuth for an explicit secret token.
func NewTokenAuth(token, source string) *TokenAuth {
	t := strings.TrimSpace(token)
	if t == "" {
		return NewDisabledAuth()
	}
	if source == "" {
		source = "explicit"
	}
	return &TokenAuth{
		enabled: true,
		token:   t,
		digest:  sha256.Sum256([]byte(t)),
		source:  source,
	}
}

// ResolveTokenAuth resolves authentication from --token flag, PULSE_TOKEN env var,
// or auto-generates a 32-char URL-safe token unless --no-auth is set.
func ResolveTokenAuth(flagToken string, noAuth bool) (*TokenAuth, error) {
	if noAuth {
		return NewDisabledAuth(), nil
	}
	if t := strings.TrimSpace(flagToken); t != "" {
		return NewTokenAuth(t, "flag"), nil
	}
	if t := strings.TrimSpace(os.Getenv(AuthTokenEnvVar)); t != "" {
		return NewTokenAuth(t, "env"), nil
	}
	tok, err := GenerateURLSafeToken()
	if err != nil {
		return nil, err
	}
	return NewTokenAuth(tok, "generated"), nil
}

func (a *TokenAuth) Enabled() bool {
	return a != nil && a.enabled
}

func (a *TokenAuth) Token() string {
	if a == nil {
		return ""
	}
	return a.token
}

func (a *TokenAuth) Source() string {
	if a == nil {
		return "disabled"
	}
	return a.source
}

// ValidToken performs a constant-time comparison against the configured token.
func (a *TokenAuth) ValidToken(candidate string) bool {
	if !a.Enabled() {
		return true
	}
	if candidate == "" {
		return false
	}
	candDigest := sha256.Sum256([]byte(candidate))
	digestOK := subtle.ConstantTimeCompare(candDigest[:], a.digest[:]) == 1
	rawOK := subtle.ConstantTimeCompare([]byte(candidate), []byte(a.token)) == 1
	return digestOK && rawOK
}

func extractBearerToken(r *http.Request) (string, bool) {
	if r == nil {
		return "", false
	}
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if authz == "" {
		return "", false
	}
	const prefix = "bearer "
	if len(authz) < len(prefix) || !strings.EqualFold(authz[:len(prefix)], prefix) {
		return "", true
	}
	return strings.TrimSpace(authz[len(prefix):]), true
}

// AuthenticateRequest verifies Authorization: Bearer, ?token=, or pulse_token cookie.
// It returns (authorized, shouldSetCookie).
func (a *TokenAuth) AuthenticateRequest(r *http.Request) (bool, bool) {
	if !a.Enabled() {
		return true, false
	}
	if r == nil {
		return false, false
	}

	if bearer, hasHeader := extractBearerToken(r); hasHeader {
		return a.ValidToken(bearer), false
	}

	if q := r.URL.Query(); q.Has("token") {
		tok := strings.TrimSpace(q.Get("token"))
		if a.ValidToken(tok) {
			return true, true
		}
		return false, false
	}

	if c, err := r.Cookie(AuthCookieName); err == nil && c != nil {
		return a.ValidToken(strings.TrimSpace(c.Value)), false
	}

	return false, false
}

func isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if idx := strings.IndexByte(proto, ','); idx >= 0 {
		proto = strings.TrimSpace(proto[:idx])
	}
	return strings.EqualFold(proto, "https")
}

// isPublicStaticAssetPath reports whether path is a public static viewer SDK asset
// that contains zero secrets and must load inside cross-origin iframes without auth gating.
func isPublicStaticAssetPath(path string) bool {
	switch path {
	case "/pulse-video-client.js",
		"/pulse-video-worker.js",
		"/pulse-audio-worklet.js",
		"/pulse-viewer.js",
		"/pulse-fec.wasm",
		"/viewer.js":
		return true
	default:
		return false
	}
}

// SetSessionCookie writes the HttpOnly pulse_token session cookie, using SameSite=None; Secure
// over HTTPS (for cross-origin iframe embeds) and SameSite=Lax on plain HTTP.
func (a *TokenAuth) SetSessionCookie(w http.ResponseWriter, r *http.Request) {
	if !a.Enabled() || w == nil {
		return
	}
	secure := isHTTPSRequest(r)
	sameSite := http.SameSiteLaxMode
	if secure {
		sameSite = http.SameSiteNoneMode
	}
	http.SetCookie(w, &http.Cookie{
		Name:     AuthCookieName,
		Value:    a.token,
		Path:     "/",
		HttpOnly: true,
		SameSite: sameSite,
		Secure:   secure,
	})
}

// WriteUnauthorized writes a 401 Unauthorized response without leaking token material.
func WriteUnauthorized(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="pulse"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error": "unauthorized",
	})
}

// Wrap protects an http.Handler with constant-time token authentication.
// When setCookieOnQuery is true, valid ?token=... requests also set the pulse_token cookie.
func (a *TokenAuth) Wrap(next http.Handler, setCookieOnQuery bool) http.Handler {
	if !a.Enabled() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok, fromQuery := a.AuthenticateRequest(r)
		if !ok {
			WriteUnauthorized(w, r)
			return
		}
		if setCookieOnQuery && fromQuery {
			a.SetSessionCookie(w, r)
		}
		next.ServeHTTP(w, r)
	})
}

// AppendTokenQuery attaches ?token=<secret> (or &token=<secret>) to rawURL when auth is enabled.
func (a *TokenAuth) AppendTokenQuery(rawURL string) string {
	if !a.Enabled() || rawURL == "" {
		return rawURL
	}
	if strings.Contains(rawURL, "?") {
		return rawURL + "&token=" + a.token
	}
	return rawURL + "?token=" + a.token
}

// WrapFunc is a convenience wrapper around Wrap for http.HandlerFunc.
func (a *TokenAuth) WrapFunc(next http.HandlerFunc, setCookieOnQuery bool) http.Handler {
	return a.Wrap(next, setCookieOnQuery)
}
