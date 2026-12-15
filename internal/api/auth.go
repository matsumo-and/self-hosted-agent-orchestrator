package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"net/url"
	"strconv"
	"strings"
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
	now            func() time.Time
}

func newAuth(token string, secure bool, origins []string) *auth {
	k := sha256.Sum256([]byte("orch-session-v1:" + token))
	a := &auth{token: []byte(token), key: k[:], secure: secure, allowedOrigins: map[string]bool{}, now: time.Now}
	for _, o := range origins {
		a.allowedOrigins[strings.TrimRight(o, "/")] = true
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
	return authNone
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
			writeError(w, http.StatusUnauthorized, "unauthorized", "login required")
			return
		}
		if kind == authCookie && !safeMethod(r.Method) && !s.auth.originOK(r) {
			writeError(w, http.StatusForbidden, "forbidden", "origin not allowed")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}
