package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

const (
	AuthCookieName   = "pulse_token"
	AuthQueryParam   = "token"
	authTokenRawSize = 24 // 24 random bytes -> 32 URL-safe base64 chars (192 bits)
)

// GenerateAuthToken generates a cryptographically random 32-character URL-safe token.
func GenerateAuthToken() (string, error) {
	var raw [authTokenRawSize]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("pulse-auth: generate token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// TokenAuth implements zero-friction constant-time token authentication over query param
// (?token=..., which sets an HttpOnly SameSite=Lax cookie), Authorization: Bearer header,
// or pulse_token cookie.
type TokenAuth struct {
	token string
}

// NewTokenAuth returns a TokenAuth enforcing token (or disabled when token is empty).
func NewTokenAuth(token string) *TokenAuth {
	return &TokenAuth{token: strings.TrimSpace(token)}
}

// Enabled reports whether token authentication is active.
func (a *TokenAuth) Enabled() bool {
	return a != nil && a.token != ""
}

// Token returns the active secret token (empty when disabled).
func (a *TokenAuth) Token() string {
	if a == nil {
		return ""
	}
	return a.token
}

// Verify compares candidate against the configured token in constant time.
func (a *TokenAuth) Verify(candidate string) bool {
	if !a.Enabled() {
		return true
	}
	if len(candidate) == 0 || len(candidate) != len(a.token) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(a.token)) == 1
}

// AppendTokenQuery appends ?token=<tok> (or &token=<tok>) to rawURL when auth is enabled.
func (a *TokenAuth) AppendTokenQuery(rawURL string) string {
	if !a.Enabled() || rawURL == "" {
		return rawURL
	}
	sep := "?"
	if strings.Contains(rawURL, "?") {
		sep = "&"
	}
	return rawURL + sep + AuthQueryParam + "=" + url.QueryEscape(a.token)
}

func isPublicHealthPath(path string) bool {
	return path == "/health" || path == "/healthz"
}

func isPublicViewerAssetPath(path string) bool {
	switch path {
	case "/pulse-video-client.js",
		"/pulse-video-worker.js",
		"/pulse-audio-worklet.js",
		"/pulse-viewer.js",
		"/pulse-fec.wasm":
		return true
	default:
		return false
	}
}

func isRequestHTTPS(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	xfp := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	if idx := strings.IndexByte(xfp, ','); idx >= 0 {
		xfp = strings.TrimSpace(xfp[:idx])
	}
	return strings.EqualFold(xfp, "https")
}

func extractBearerToken(r *http.Request) string {
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authz) < 7 || !strings.EqualFold(authz[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(authz[7:])
}

// AuthenticateRequest verifies r against ?token=, Authorization: Bearer, or pulse_token cookie.
// The second return value is true when authentication succeeded via ?token=.
func (a *TokenAuth) AuthenticateRequest(r *http.Request) (ok bool, fromQuery bool) {
	if !a.Enabled() {
		return true, false
	}
	if r == nil {
		return false, false
	}
	if qTok := r.URL.Query().Get(AuthQueryParam); qTok != "" {
		if a.Verify(qTok) {
			return true, true
		}
	}
	if bearer := extractBearerToken(r); bearer != "" {
		if a.Verify(bearer) {
			return true, false
		}
	}
	if c, err := r.Cookie(AuthCookieName); err == nil && c != nil && c.Value != "" {
		if a.Verify(c.Value) {
			return true, false
		}
	}
	return false, false
}

// SetSessionCookie writes the HttpOnly pulse_token cookie on w.
// Uses SameSite=None; Secure on HTTPS (including reverse proxies setting X-Forwarded-Proto: https)
// so cross-origin <iframe> embeds work cleanly, and SameSite=Lax on plain HTTP.
func (a *TokenAuth) SetSessionCookie(w http.ResponseWriter, r *http.Request) {
	if !a.Enabled() {
		return
	}
	https := isRequestHTTPS(r)
	sameSite := http.SameSiteLaxMode
	if https {
		sameSite = http.SameSiteNoneMode
	}
	http.SetCookie(w, &http.Cookie{
		Name:     AuthCookieName,
		Value:    a.token,
		Path:     "/",
		HttpOnly: true,
		SameSite: sameSite,
		Secure:   https,
	})
}

// Wrap protects next with constant-time token authentication, leaving /health, /healthz,
// and static public viewer SDK assets open while protecting /, /ws, /wt, /api/*, /stats,
// /wt-cert-hash, /wt-info, /wt-punch, /clipboard, and /wait.
func (a *TokenAuth) Wrap(next http.Handler) http.Handler {
	if !a.Enabled() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPublicHealthPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && isPublicViewerAssetPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodOptions && (r.URL.Path == "/wt-cert-hash" || r.URL.Path == "/wt-info") {
			next.ServeHTTP(w, r)
			return
		}
		ok, fromQuery := a.AuthenticateRequest(r)
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("WWW-Authenticate", `Bearer realm="pulse"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}` + "\n"))
			return
		}
		if fromQuery {
			a.SetSessionCookie(w, r)
		}
		next.ServeHTTP(w, r)
	})
}

// FormatAccessURL formats the clickable local URL printed in the startup banner.
func FormatAccessURL(listenAddr, token string) string {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		host = "127.0.0.1"
		port = strings.TrimPrefix(listenAddr, ":")
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		host = "127.0.0.1"
	}
	base := "http://" + net.JoinHostPort(host, port) + "/"
	if strings.TrimSpace(token) != "" {
		return base + "?" + AuthQueryParam + "=" + url.QueryEscape(strings.TrimSpace(token))
	}
	return base
}
