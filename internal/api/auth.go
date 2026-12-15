package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "orch_session"
	sessionTTL    = 30 * 24 * time.Hour
)

// auth validates requests by bearer token or a signed session cookie. The cookie
// is stateless (expiry + HMAC keyed by the token) so restarts keep users logged
// in and rotating the token logs everyone out.
type auth struct {
	token          []byte
	key            []byte
	secure         bool
	allowedOrigins map[string]bool
	// tailscaleUsers may authenticate with the identity header that
	// `tailscale serve` adds; empty disables it.
	tailscaleUsers map[string]bool
	originHosts    map[string]bool // hosts (with and without port) of allowedOrigins
	now            func() time.Time

	// failMu serializes the delay after a wrong token, so guesses are limited
	// to about 2/s in total rather than 2/s per connection.
	failMu    sync.Mutex
	failDelay time.Duration
}

// penalize delays the response to a failed authentication attempt.
func (a *auth) penalize() {
	a.failMu.Lock()
	defer a.failMu.Unlock()
	time.Sleep(a.failDelay)
}

func newAuth(token string, secure bool, origins, tailscaleUsers []string) *auth {
	k := sha256.Sum256([]byte("orch-session-v1:" + token))
	a := &auth{token: []byte(token), key: k[:], secure: secure, allowedOrigins: map[string]bool{},
		tailscaleUsers: map[string]bool{}, originHosts: map[string]bool{}, now: time.Now, failDelay: 500 * time.Millisecond}
	for _, o := range origins {
		o = strings.TrimRight(o, "/")
		a.allowedOrigins[o] = true
		if u, err := url.Parse(o); err == nil && u.Host != "" {
			a.originHosts[strings.ToLower(u.Host)] = true
			a.originHosts[strings.ToLower(u.Hostname())] = true
		}
	}
	for _, u := range tailscaleUsers {
		a.tailscaleUsers[strings.ToLower(strings.TrimSpace(u))] = true
	}
	return a
}

func (a *auth) checkToken(t string) bool {
	return subtle.ConstantTimeCompare([]byte(t), a.token) == 1
}

func (a *auth) sign(exp int64) string {
	m := hmac.New(sha256.New, a.key)
	m.Write([]byte(strconv.FormatInt(exp, 10)))
	return hex.EncodeToString(m.Sum(nil))
}

func (a *auth) newSession() *http.Cookie {
	exp := a.now().Add(sessionTTL).Unix()
	// Secure is configurable only for plain-http local development.
	return &http.Cookie{ //nolint:gosec // G124: HttpOnly+SameSite=Strict always set; Secure defaults to true
		Name: sessionCookie, Value: strconv.FormatInt(exp, 10) + "." + a.sign(exp), Path: "/api",
		Expires: time.Unix(exp, 0), HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteStrictMode,
	}
}

func (a *auth) clearSession() *http.Cookie {
	return &http.Cookie{ //nolint:gosec // G124: see newSession
		Name: sessionCookie, Value: "", Path: "/api", MaxAge: -1, HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteStrictMode}
}

func (a *auth) validSession(v string) bool {
	expStr, sig, ok := strings.Cut(v, ".")
	if !ok {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || a.now().Unix() > exp {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(a.sign(exp)))
}

type authKind int

const (
	authNone authKind = iota
	authBearer
	authCookie
	authTailscale
)

func (a *auth) identify(r *http.Request) authKind {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		if a.checkToken(strings.TrimPrefix(h, "Bearer ")) {
			return authBearer
		}
		return authNone
	}
	if c, err := r.Cookie(sessionCookie); err == nil && a.validSession(c.Value) {
		return authCookie
	}
	if a.tailscaleUser(r) != "" {
		return authTailscale
	}
	return authNone
}

// tailscaleHeader is set by `tailscale serve` to the requester's login (and
// stripped from incoming requests, so clients cannot supply it through serve).
const tailscaleHeader = "Tailscale-User-Login"

// tailscaleUser returns the allowed Tailscale login of r, or "". The header is
// trusted only on connections from loopback, where `tailscale serve` proxies
// from; the server itself listens on loopback only.
func (a *auth) tailscaleUser(r *http.Request) string {
	if len(a.tailscaleUsers) == 0 {
		return ""
	}
	login := strings.TrimSpace(r.Header.Get(tailscaleHeader))
	if login == "" || !a.tailscaleUsers[strings.ToLower(login)] || !fromLoopback(r) || !a.knownHost(r.Host) {
		return ""
	}
	return login
}

// knownHost reports whether host (the request's Host header) names this
// server: a loopback name or the host of an allowed origin. A page that
// rebinds its own DNS name to 127.0.0.1 sends its own name, so the identity
// header it adds is not trusted.
func (a *auth) knownHost(host string) bool {
	h := host
	if hh, _, err := net.SplitHostPort(host); err == nil {
		h = hh
	}
	h = strings.ToLower(strings.Trim(h, "[]"))
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return a.originHosts[strings.ToLower(host)] || a.originHosts[h]
}

func fromLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// originOK implements CSRF protection for cookie-authenticated, state-changing
// requests: the Origin must be the API's own host or an allowed origin.
func (a *auth) originOK(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return false // browsers always send Origin on cross-site and same-site POSTs
	}
	if a.allowedOrigins[o] {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && u.Host != "" && u.Host == r.Host
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := s.auth.identify(r)
		if kind == authNone {
			if r.Header.Get("Authorization") != "" {
				s.auth.penalize() // a wrong bearer token is a guess
			}
			writeError(w, http.StatusUnauthorized, "unauthorized", "login required")
			return
		}
		// Browser-based sessions (cookie, Tailscale identity) need CSRF protection.
		if (kind == authCookie || kind == authTailscale) && !safeMethod(r.Method) && !s.auth.originOK(r) {
			writeError(w, http.StatusForbidden, "forbidden", "origin not allowed")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}
