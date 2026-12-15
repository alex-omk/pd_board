// Package auth protects the board with a sign-in: a single local user from
// the environment, an OpenID Connect provider (e.g. Authentik) and/or
// PagerDuty OAuth, in any combination. Signed-in users get a signed session
// cookie that carries a random session ID.
//
// Every session also needs a PagerDuty credential, kept only in this
// process's memory under the session ID: the user's OAuth token for
// "Sign in with PagerDuty", or a REST API key that users who signed in with a
// password or OIDC type in on /pd-key. Nothing PagerDuty-related is written
// to disk or sent to the browser; a restart forgets every credential.
package auth

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pdboard/internal/config"
	"pdboard/internal/theme"
)

//go:embed login.html key.html
var loginFS embed.FS

const (
	sessionCookie = "pdboard_session"
	flowCookie    = "pdboard_oidc"
	flowTTL       = 10 * time.Minute

	methodLocal = "local"
	methodOIDC  = "oidc"
	methodPD    = "pagerduty"
)

// Options configure Auth.
type Options struct {
	LocalUser     string // empty = no local sign-in
	LocalPassword string
	OIDC          *config.OIDC    // nil = no OIDC sign-in
	PDOAuth       *config.PDOAuth // nil = no "Sign in with PagerDuty"
	PDAPIURL      string          // PagerDuty REST API (for GET /users/me)
	BoardURL      string          // public URL; https makes cookies Secure
	Secret        []byte          // signs cookies, at least 32 bytes
	TTL           time.Duration
	Log           *slog.Logger

	// CheckPDKey asks PagerDuty whether an API key typed in on /pd-key works;
	// the error's text is shown to the user.
	CheckPDKey func(ctx context.Context, key string) error
	// OnSignOut runs after a session ended and its credential was forgotten.
	OnSignOut func()
}

// User is the signed-in person.
type User struct {
	Name    string // shown in the header
	Subject string // for logs: username (local), preferred username/email (OIDC, PagerDuty)
	ID      string // stable ID within the method: username, OIDC "sub", PagerDuty user ID
	Method  string // "local", "oidc" or "pagerduty"
	// PD is the session's PagerDuty credential; PD.Token is empty until a
	// password/OIDC user has entered an API key.
	PD PDCredential
}

// Key identifies the user's profile. Each sign-in method is separate: the same
// person signing in with a password and with PagerDuty has two profiles.
func (u User) Key() string { return u.Method + ":" + u.ID }

// PDCredential is what the board talks to PagerDuty with for one session.
type PDCredential struct {
	Token string // OAuth access token or REST API key
	OAuth bool   // Token is a user OAuth token (Bearer), else an API key
	Email string // OAuth only: the user's PagerDuty email
}

type Auth struct {
	opt       Options
	tmpl      *template.Template
	sessions  signer
	oidcFlows redirectFlow
	localKey  string // fingerprint of the local credentials; changes log everyone out
	oidc      *oidcClient
	pd        *pdClient
	pdFlows   redirectFlow
	tokens    *tokenStore
	limiter   *limiter
	now       func() time.Time
}

func New(opt Options) (*Auth, error) {
	tmpl, err := template.ParseFS(loginFS, "*.html")
	if err != nil {
		return nil, err
	}
	a := &Auth{
		opt:       opt,
		tmpl:      tmpl,
		sessions:  newSigner(opt.Secret, "session"),
		oidcFlows: redirectFlow{cookie: flowCookie, signer: newSigner(opt.Secret, "oidc-flow"), label: "OIDC"},
		pdFlows:   redirectFlow{cookie: pdFlowCookie, signer: newSigner(opt.Secret, "pd-flow"), label: "PagerDuty"},
		tokens:    newTokenStore(),
		limiter:   newLimiter(loginAttempts, loginWindow),
		now:       time.Now,
	}
	if a.localEnabled() {
		sum := sha256.Sum256([]byte(string(opt.Secret) + "\x00" + opt.LocalUser + "\x00" + opt.LocalPassword))
		a.localKey = hex.EncodeToString(sum[:8])
	}
	if opt.OIDC != nil {
		a.oidc = newOIDCClient(*opt.OIDC, opt.Log)
	}
	if opt.PDOAuth != nil {
		a.pd = newPDClient(*opt.PDOAuth, opt.PDAPIURL)
	}
	return a, nil
}

func (a *Auth) localEnabled() bool { return a.opt.LocalUser != "" && a.opt.LocalPassword != "" }

// Warmup fetches the OIDC provider's configuration in the background so a
// wrong OIDC_ISSUER shows up in the log at startup rather than at first login.
func (a *Auth) Warmup(ctx context.Context) {
	if a.oidc != nil {
		go func() {
			if _, err := a.oidc.get(ctx); err != nil {
				a.opt.Log.Warn("OIDC provider is not reachable yet; will retry on sign-in", "issuer", a.opt.OIDC.Issuer, "err", err)
			} else {
				a.opt.Log.Info("OIDC provider ready", "issuer", a.opt.OIDC.Issuer)
			}
		}()
	}
}

// Register adds the sign-in routes: /login, /logout, /auth/oidc,
// /auth/callback, /auth/pagerduty, /auth/pagerduty/callback.
func (a *Auth) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /login", a.handleLoginPage)
	mux.HandleFunc("POST /login", a.handleLocalLogin)
	mux.HandleFunc("POST /logout", a.handleLogout)
	mux.HandleFunc("GET /auth/oidc", a.handleOIDCStart)
	mux.HandleFunc("GET /auth/callback", a.handleOIDCCallback)
	mux.HandleFunc("GET /auth/pagerduty", a.handlePDStart)
	mux.HandleFunc("GET /auth/pagerduty/callback", a.handlePDCallback)
	mux.HandleFunc("GET /pd-key", a.handleKeyPage)
	mux.HandleFunc("POST /pd-key", a.handleKeySubmit)
}

// Require lets signed-in users through to next. Others are sent to the login
// page (page loads) or get 401 (background requests from the board's JS).
func (a *Auth) Require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := a.user(r)
		if !ok {
			if isNavigation(r) {
				http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":"Your session has expired. Sign in again."}` + "\n"))
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
	})
}

type userKey struct{}

// UserFrom returns the signed-in user that Require put in the request context.
func UserFrom(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(userKey{}).(User)
	return u, ok
}

// WithUser puts a user into ctx the way Require does (for tests elsewhere).
func WithUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, userKey{}, u)
}

// Credentials is how many live sessions hold a PagerDuty token or key.
func (a *Auth) Credentials() int { return a.tokens.count(a.now()) }

// HasPDToken reports whether any live session still holds this PagerDuty
// token or key, so whatever was built around it can be thrown away when not.
func (a *Auth) HasPDToken(token string) bool { return a.tokens.has(token, a.now()) }

// IsNavigation tells page loads (redirect to login) from fetch() calls (401).
func IsNavigation(r *http.Request) bool { return isNavigation(r) }

func isNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if m := r.Header.Get("Sec-Fetch-Mode"); m != "" {
		return m == "navigate"
	}
	return !strings.Contains(r.Header.Get("Accept"), "application/json")
}

// session reads the session cookie and checks its signature and expiry.
func (a *Auth) session(r *http.Request) (session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return session{}, false
	}
	var s session
	if a.sessions.decode(c.Value, &s) != nil || s.expired(a.now()) {
		return session{}, false
	}
	return s, true
}

// user returns the signed-in user if the session is still valid for a
// sign-in method that is configured.
func (a *Auth) user(r *http.Request) (User, bool) {
	_, u, ok := a.sessionUser(r)
	return u, ok
}

// sessionUser is user that also returns the session it was read from, for
// handlers that need the session ID or expiry, so the cookie is checked once.
func (a *Auth) sessionUser(r *http.Request) (session, User, bool) {
	s, ok := a.session(r)
	if !ok {
		return session{}, User{}, false
	}
	u := User{Name: s.Name, Subject: s.Subject, ID: s.ID, Method: s.Method}
	if s.SID == "" || s.ID == "" {
		return session{}, User{}, false // cookie from an older version: sign in again
	}
	t, hasToken := a.tokens.get(s.SID, a.now())
	switch s.Method {
	case methodLocal:
		if !a.localEnabled() || subtle.ConstantTimeCompare([]byte(s.Key), []byte(a.localKey)) != 1 {
			return session{}, User{}, false
		}
	case methodOIDC:
		if a.oidc == nil {
			return session{}, User{}, false
		}
	case methodPD:
		// The token lives only in memory: after a restart the user signs in again.
		if a.pd == nil || !hasToken || !t.oauth {
			return session{}, User{}, false
		}
	default:
		return session{}, User{}, false
	}
	if hasToken {
		u.PD = PDCredential{Token: t.token, OAuth: t.oauth, Email: t.email}
	}
	return s, u, true
}

// startSession starts a password/OIDC session; its PagerDuty API key is
// added later on /pd-key under the new session ID.
func (a *Auth) startSession(w http.ResponseWriter, r *http.Request, u User) error {
	return a.startSessionUntil(w, r, u, randomString(32), a.now().Add(a.opt.TTL))
}

func (a *Auth) startSessionUntil(w http.ResponseWriter, r *http.Request, u User, sid string, expires time.Time) error {
	s := session{Name: u.Name, Subject: u.Subject, ID: u.ID, Method: u.Method, Expires: expires.Unix(), SID: sid}
	if u.Method == methodLocal {
		s.Key = a.localKey
	}
	v, err := a.sessions.encode(s)
	if err != nil {
		return err
	}
	http.SetCookie(w, a.cookie(r, sessionCookie, v, "/", expires.Sub(a.now())))
	return nil
}

func (a *Auth) cookie(r *http.Request, name, value, path string, ttl time.Duration) *http.Cookie {
	c := &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     path,
		HttpOnly: true,
		Secure:   a.secure(r),
		// Lax, not Strict: the OIDC callback is a cross-site redirect from
		// the provider and must carry the flow cookie.
		SameSite: http.SameSiteLaxMode,
	}
	if ttl > 0 {
		c.MaxAge = int(ttl / time.Second)
	} else {
		c.MaxAge = -1
	}
	return c
}

func (a *Auth) secure(r *http.Request) bool {
	if a.opt.BoardURL != "" {
		return strings.HasPrefix(a.opt.BoardURL, "https://")
	}
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

// --- redirect sign-in (OIDC, PagerDuty OAuth) ---

// redirectFlow is a sign-in that sends the browser to a provider and back to
// a callback. Its oidcFlow travels in its own short-lived cookie, signed with
// its own key, so one provider's flow can't be used on the other's callback.
type redirectFlow struct {
	cookie string
	signer signer
	label  string // names the flow in logs: "OIDC", "PagerDuty"
}

// startFlow keeps flow in the flow cookie for the callback and sends the
// browser to authURL, the provider's sign-in page for that flow.
func (a *Auth) startFlow(w http.ResponseWriter, r *http.Request, rf redirectFlow, flow oidcFlow, authURL string) {
	v, err := rf.signer.encode(flow)
	if err != nil {
		a.opt.Log.Error("encode "+rf.label+" flow", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, a.cookie(r, rf.cookie, v, "/auth/", flowTTL))
	http.Redirect(w, r, authURL, http.StatusFound)
}

// finishFlow checks a provider's callback: the flow cookie must be there and
// not expired, the provider must not report an error, the state must match
// and there must be a code. It returns the flow and the code; otherwise it
// calls fail and returns false. provider names the provider in the message
// the user sees.
func (a *Auth) finishFlow(w http.ResponseWriter, r *http.Request, rf redirectFlow, provider string,
	fail func(status int, msg string, logArgs ...any)) (oidcFlow, string, bool) {
	q := r.URL.Query()
	var flow oidcFlow
	c, err := r.Cookie(rf.cookie)
	http.SetCookie(w, a.cookie(r, rf.cookie, "", "/auth/", -1)) // one use only
	if err != nil || rf.signer.decode(c.Value, &flow) != nil || a.now().Unix() >= flow.Expires {
		fail(http.StatusBadRequest, "The sign-in took too long or was started in another browser. Try again.", "reason", "missing or expired flow cookie")
		return oidcFlow{}, "", false
	}
	if e := q.Get("error"); e != "" {
		fail(http.StatusUnauthorized, fmt.Sprintf("%s refused the sign-in: %s", provider, cmp.Or(q.Get("error_description"), e)), "error", e, "description", q.Get("error_description"))
		return oidcFlow{}, "", false
	}
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(flow.State)) != 1 {
		fail(http.StatusBadRequest, "The sign-in link is invalid. Try again.", "reason", "state mismatch")
		return oidcFlow{}, "", false
	}
	code := q.Get("code")
	if code == "" {
		fail(http.StatusBadRequest, "The sign-in link is invalid. Try again.", "reason", "no code")
		return oidcFlow{}, "", false
	}
	return flow, code, true
}

// --- pages ---

type loginPage struct {
	Local        bool
	OIDC         bool
	PagerDuty    bool
	Single       bool // only one sign-in method: its button is the primary one
	ProviderName string
	Next         string
	Username     string
	Error        string
	Theme        string // "light", "dark" or "" (Auto)
}

func (a *Auth) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if _, ok := a.user(r); ok {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	a.renderLogin(w, r, http.StatusOK, loginPage{Next: next})
}

func (a *Auth) renderLogin(w http.ResponseWriter, r *http.Request, status int, p loginPage) {
	p.Theme = theme.FromRequest(r)
	p.Local = a.localEnabled()
	p.OIDC = a.oidc != nil
	p.PagerDuty = a.pd != nil
	n := 0
	for _, on := range []bool{p.Local, p.OIDC, p.PagerDuty} {
		if on {
			n++
		}
	}
	p.Single = n == 1
	if p.OIDC {
		p.ProviderName = a.opt.OIDC.ProviderName
	}
	if p.Next == "" {
		p.Next = "/"
	}
	a.renderPage(w, status, "login.html", "render login", p)
}

// renderPage sends one of the sign-in templates. It is rendered into a
// buffer first so a template error still becomes a clean 500, and the pages
// may not be framed, so their forms can't be overlaid by another site.
// logMsg is what the log calls a failed render.
func (a *Auth) renderPage(w http.ResponseWriter, status int, name, logMsg string, data any) {
	var buf bytes.Buffer
	if err := a.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		a.opt.Log.Error(logMsg, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	w.WriteHeader(status)
	buf.WriteTo(w)
}

func (a *Auth) handleLogout(w http.ResponseWriter, r *http.Request) {
	if u, ok := a.user(r); ok {
		a.opt.Log.Info("signed out", "user", u.Subject, "method", u.Method)
	}
	if s, ok := a.session(r); ok && s.SID != "" {
		a.tokens.remove(s.SID) // forget the PagerDuty token or key right away
	}
	if a.opt.OnSignOut != nil {
		a.opt.OnSignOut()
	}
	http.SetCookie(w, a.cookie(r, sessionCookie, "", "/", -1))
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// safeNext keeps post-login redirects on the board itself.
func safeNext(v string) string {
	if v == "" || v[0] != '/' || strings.HasPrefix(v, "//") || strings.HasPrefix(v, `/\`) ||
		strings.HasPrefix(v, "/login") || strings.HasPrefix(v, "/logout") || strings.HasPrefix(v, "/auth/") {
		return "/"
	}
	if u, err := url.Parse(v); err != nil || u.Host != "" || u.Scheme != "" {
		return "/"
	}
	return v
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func randomString(n int) string {
	b := make([]byte, n)
	rand.Read(b) // never fails (crypto/rand panics on failure since Go 1.24)
	return base64.RawURLEncoding.EncodeToString(b)
}
