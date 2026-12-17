package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"pdboard/internal/config"
)

var testSecret = []byte("0123456789abcdef0123456789abcdef")

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// newTestApp wires Auth in front of a handler that echoes the signed-in user.
func newTestApp(t *testing.T, opt Options) (*Auth, http.Handler) {
	t.Helper()
	if opt.Secret == nil {
		opt.Secret = testSecret
	}
	if opt.TTL == 0 {
		opt.TTL = time.Hour
	}
	opt.Log = quietLog()
	a, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	a.Register(mux)
	mux.Handle("/", a.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := UserFrom(r.Context())
		if !ok {
			t.Errorf("%s reached the app without a user", r.URL.Path)
		}
		io.WriteString(w, "user="+u.Name)
	})))
	return a, http.NewCrossOriginProtection().Handler(mux)
}

func do(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func sessionFrom(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie && c.MaxAge > 0 {
			return c
		}
	}
	t.Fatalf("no session cookie in response (status %d)", rec.Code)
	return nil
}

func loginForm(user, pass, next string) *http.Request {
	form := url.Values{"username": {user}, "password": {pass}, "next": {next}}
	req := httptest.NewRequest("POST", "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "192.0.2.10:5555"
	return req
}

func TestRequireRedirectsOr401(t *testing.T) {
	_, h := newTestApp(t, Options{LocalUser: "oncall", LocalPassword: "pw"})

	req := httptest.NewRequest("GET", "/?tab=high", nil)
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	rec := do(h, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login?next=%2F%3Ftab%3Dhigh" {
		t.Errorf("page load: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	req = httptest.NewRequest("GET", "/incidents/P1", nil)
	req.Header.Set("Sec-Fetch-Mode", "cors")
	if rec := do(h, req); rec.Code != http.StatusUnauthorized {
		t.Errorf("fetch: want 401, got %d", rec.Code)
	}
	if rec := do(h, httptest.NewRequest("POST", "/refresh", nil)); rec.Code != http.StatusUnauthorized {
		t.Errorf("post: want 401, got %d", rec.Code)
	}
}

func TestLocalLogin(t *testing.T) {
	_, h := newTestApp(t, Options{LocalUser: "oncall", LocalPassword: "s3cret pw"})

	rec := do(h, loginForm("oncall", "wrong", "/"))
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Wrong username or password") {
		t.Fatalf("wrong password: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `value="oncall"`) {
		t.Error("username should be kept after a failed attempt")
	}

	rec = do(h, loginForm("oncall", "s3cret pw", "/?tab=low"))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?tab=low" {
		t.Fatalf("login: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	c := sessionFrom(t, rec)
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Errorf("cookie flags: %+v", c)
	}

	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(c)
	if rec := do(h, req); rec.Code != http.StatusOK || rec.Body.String() != "user=oncall" {
		t.Errorf("signed in: %d %q", rec.Code, rec.Body)
	}

	// Already signed in: /login goes straight to the board.
	req = httptest.NewRequest("GET", "/login?next=/%3Ftab%3Dhigh", nil)
	req.AddCookie(c)
	if rec := do(h, req); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?tab=high" {
		t.Errorf("login while signed in: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// A changed password signs everyone out.
	_, h2 := newTestApp(t, Options{LocalUser: "oncall", LocalPassword: "new"})
	req = httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.AddCookie(c)
	if rec := do(h2, req); rec.Code != http.StatusUnauthorized {
		t.Errorf("old session after password change: want 401, got %d", rec.Code)
	}

	// Logout clears the cookie.
	req = httptest.NewRequest("POST", "/logout", nil)
	req.AddCookie(c)
	rec = do(h, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Errorf("logout: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	cleared := false
	for _, ck := range rec.Result().Cookies() {
		cleared = cleared || (ck.Name == sessionCookie && ck.MaxAge < 0)
	}
	if !cleared {
		t.Error("logout must clear the session cookie")
	}
}

func TestSessionChecks(t *testing.T) {
	a, h := newTestApp(t, Options{LocalUser: "oncall", LocalPassword: "pw"})
	c := sessionFrom(t, do(h, loginForm("oncall", "pw", "/")))

	try := func(c *http.Cookie) int {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.AddCookie(c)
		return do(h, req).Code
	}
	tampered := *c
	tampered.Value = strings.Replace(c.Value, c.Value[:4], "AAAA", 1)
	if try(&tampered) != http.StatusUnauthorized {
		t.Error("tampered cookie accepted")
	}

	// Forged with another key.
	other := newSigner([]byte("another-secret-another-secret-xx"), "session")
	v, _ := other.encode(session{Name: "x", Subject: "x", Method: methodLocal, Expires: time.Now().Add(time.Hour).Unix(), Key: a.localKey, SID: "s1"})
	if try(&http.Cookie{Name: sessionCookie, Value: v}) != http.StatusUnauthorized {
		t.Error("cookie signed with another key accepted")
	}

	// Expired.
	a.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if try(c) != http.StatusUnauthorized {
		t.Error("expired session accepted")
	}
	a.now = time.Now

	// An OIDC session is useless once OIDC is turned off.
	v, _ = a.sessions.encode(session{Name: "x", Subject: "x", Method: methodOIDC, Expires: time.Now().Add(time.Hour).Unix(), SID: "s1"})
	if try(&http.Cookie{Name: sessionCookie, Value: v}) != http.StatusUnauthorized {
		t.Error("OIDC session accepted without OIDC configured")
	}
}

func TestLoginRateLimit(t *testing.T) {
	_, h := newTestApp(t, Options{LocalUser: "oncall", LocalPassword: "pw"})
	for range loginAttempts {
		do(h, loginForm("oncall", "nope", "/"))
	}
	rec := do(h, loginForm("oncall", "pw", "/"))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("want 429 after %d failures, got %d", loginAttempts, rec.Code)
	}
	other := loginForm("oncall", "pw", "/")
	other.RemoteAddr = "198.51.100.7:1"
	if rec := do(h, other); rec.Code != http.StatusSeeOther {
		t.Errorf("another IP must not be blocked, got %d", rec.Code)
	}
}

func TestLoginPageVariants(t *testing.T) {
	oidcCfg := &config.OIDC{Issuer: "http://127.0.0.1:1", ClientID: "c", ClientSecret: "s", ProviderName: "Authentik", RedirectURL: "http://board/auth/callback"}
	cases := []struct {
		name       string
		opt        Options
		form, oidc bool
	}{
		{"local", Options{LocalUser: "u", LocalPassword: "p"}, true, false},
		{"oidc", Options{OIDC: oidcCfg}, false, true},
		{"both", Options{LocalUser: "u", LocalPassword: "p", OIDC: oidcCfg}, true, true},
	}
	for _, tc := range cases {
		_, h := newTestApp(t, tc.opt)
		body := do(h, httptest.NewRequest("GET", "/login?next=/%3Ftab%3Dhigh", nil)).Body.String()
		if got := strings.Contains(body, `action="/login"`); got != tc.form {
			t.Errorf("%s: password form shown=%v", tc.name, got)
		}
		if got := strings.Contains(body, "Sign in with Authentik"); got != tc.oidc {
			t.Errorf("%s: OIDC button shown=%v", tc.name, got)
		}
		if tc.oidc && !strings.Contains(body, `href="/auth/oidc?next=%2f%3ftab%3dhigh"`) {
			t.Errorf("%s: OIDC link must carry next: %s", tc.name, body)
		}
		if tc.form && !strings.Contains(body, `name="next" value="/?tab=high"`) {
			t.Errorf("%s: form must carry next", tc.name)
		}
	}
	// Local login posted while only OIDC is configured.
	_, h := newTestApp(t, Options{OIDC: oidcCfg})
	if rec := do(h, loginForm("u", "p", "/")); rec.Code != http.StatusNotFound {
		t.Errorf("local login with OIDC only: want 404, got %d", rec.Code)
	}
}

func TestSafeNext(t *testing.T) {
	cases := map[string]string{
		"":                     "/",
		"/":                    "/",
		"/?tab=high&sort=age":  "/?tab=high&sort=age",
		"//evil.example":       "/",
		`/\evil.example`:       "/",
		"https://evil.example": "/",
		"/login?next=/":        "/",
		"/auth/callback":       "/",
		"relative":             "/",
	}
	for in, want := range cases {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

// --- OIDC ---

// fakeIDP is a minimal OIDC provider: discovery, JWKS and a token endpoint
// that checks the PKCE verifier and returns an RS256-signed ID token.
type fakeIDP struct {
	t   *testing.T
	srv *httptest.Server
	key *rsa.PrivateKey

	mu        sync.Mutex
	challenge string // code_challenge from the authorize URL
	nonce     string // nonce to put in the ID token
	name      string
}

func newFakeIDP(t *testing.T) *fakeIDP {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIDP{t: t, key: key, name: "Olena Kovalenko"}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                f.srv.URL,
			"authorization_endpoint":                f.srv.URL + "/authorize",
			"token_endpoint":                        f.srv.URL + "/token",
			"jwks_uri":                              f.srv.URL + "/jwks",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		b64 := base64.RawURLEncoding.EncodeToString
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if r.PostForm.Get("code") != "good-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at", "token_type": "Bearer", "expires_in": 300,
			"id_token": f.idToken(map[string]any{
				"iss": f.srv.URL, "aud": "board", "sub": "u-123", "nonce": f.nonce,
				"iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix(),
				"name": f.name, "preferred_username": "olena", "email": "olena@example.com",
			}),
		})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIDP) idToken(claims map[string]any) string {
	b64 := base64.RawURLEncoding.EncodeToString
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	c, _ := json.Marshal(claims)
	signing := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, sum[:])
	if err != nil {
		f.t.Fatal(err)
	}
	return signing + "." + b64(sig)
}

func (f *fakeIDP) config() *config.OIDC {
	return &config.OIDC{Issuer: f.srv.URL, ClientID: "board", ClientSecret: "s", ProviderName: "Authentik",
		Scopes: []string{"openid", "profile", "email"}, RedirectURL: "http://board.test/auth/callback"}
}

// startOIDC hits /auth/oidc and returns the authorize URL and flow cookie.
func startOIDC(t *testing.T, h http.Handler, next string) (*url.URL, *http.Cookie) {
	t.Helper()
	rec := do(h, httptest.NewRequest("GET", "/auth/oidc?next="+url.QueryEscape(next), nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	var flow *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == flowCookie {
			flow = c
		}
	}
	if flow == nil || flow.Path != "/auth/" || !flow.HttpOnly {
		t.Fatalf("flow cookie: %+v", flow)
	}
	return loc, flow
}

func callback(h http.Handler, flow *http.Cookie, q url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/auth/callback?"+q.Encode(), nil)
	if flow != nil {
		req.AddCookie(flow)
	}
	return do(h, req)
}

func TestOIDCLogin(t *testing.T) {
	idp := newFakeIDP(t)
	a, h := newTestApp(t, Options{OIDC: idp.config()})

	loc, flow := startOIDC(t, h, "/?tab=high")
	q := loc.Query()
	if loc.Path != "/authorize" || q.Get("client_id") != "board" || q.Get("response_type") != "code" ||
		q.Get("redirect_uri") != "http://board.test/auth/callback" || q.Get("code_challenge_method") != "S256" ||
		q.Get("state") == "" || q.Get("nonce") == "" || !strings.Contains(q.Get("scope"), "openid") {
		t.Fatalf("authorize URL: %s", loc)
	}
	idp.mu.Lock()
	idp.challenge, idp.nonce = q.Get("code_challenge"), q.Get("nonce")
	idp.mu.Unlock()

	rec := callback(h, flow, url.Values{"code": {"good-code"}, "state": {q.Get("state")}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?tab=high" {
		t.Fatalf("callback: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(sessionFrom(t, rec))
	if body := do(h, req).Body.String(); body != "user=Olena Kovalenko" {
		t.Errorf("signed-in user: %q", body)
	}
	// The profile key is the provider's stable "sub", not the name or email.
	if u, _ := userOf(t, a, sessionFrom(t, rec)); u.Key() != "oidc:u-123" {
		t.Errorf("OIDC profile key = %q", u.Key())
	}
}

func TestOIDCCallbackRejects(t *testing.T) {
	idp := newFakeIDP(t)
	_, h := newTestApp(t, Options{OIDC: idp.config()})

	t.Run("no flow cookie", func(t *testing.T) {
		loc, _ := startOIDC(t, h, "/")
		if rec := callback(h, nil, url.Values{"code": {"good-code"}, "state": {loc.Query().Get("state")}}); rec.Code != http.StatusBadRequest {
			t.Errorf("want 400, got %d", rec.Code)
		}
	})
	t.Run("state mismatch", func(t *testing.T) {
		_, flow := startOIDC(t, h, "/")
		if rec := callback(h, flow, url.Values{"code": {"good-code"}, "state": {"forged"}}); rec.Code != http.StatusBadRequest {
			t.Errorf("want 400, got %d", rec.Code)
		}
	})
	t.Run("provider error", func(t *testing.T) {
		_, flow := startOIDC(t, h, "/")
		rec := callback(h, flow, url.Values{"error": {"access_denied"}, "error_description": {"Policy denied access"}})
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Policy denied access") {
			t.Errorf("want 401 with the reason, got %d %s", rec.Code, rec.Body)
		}
	})
	t.Run("wrong PKCE verifier", func(t *testing.T) {
		loc, flow := startOIDC(t, h, "/")
		idp.mu.Lock()
		idp.challenge, idp.nonce = "something-else", loc.Query().Get("nonce")
		idp.mu.Unlock()
		if rec := callback(h, flow, url.Values{"code": {"good-code"}, "state": {loc.Query().Get("state")}}); rec.Code != http.StatusBadGateway {
			t.Errorf("want 502, got %d", rec.Code)
		}
	})
	t.Run("nonce mismatch", func(t *testing.T) {
		loc, flow := startOIDC(t, h, "/")
		idp.mu.Lock()
		idp.challenge, idp.nonce = loc.Query().Get("code_challenge"), "other-nonce"
		idp.mu.Unlock()
		if rec := callback(h, flow, url.Values{"code": {"good-code"}, "state": {loc.Query().Get("state")}}); rec.Code != http.StatusUnauthorized {
			t.Errorf("want 401, got %d", rec.Code)
		}
	})
}

func TestOIDCProviderDown(t *testing.T) {
	cfg := &config.OIDC{Issuer: "http://127.0.0.1:1", ClientID: "c", ClientSecret: "s", ProviderName: "Authentik"}
	_, h := newTestApp(t, Options{LocalUser: "u", LocalPassword: "p", OIDC: cfg})
	rec := do(h, httptest.NewRequest("GET", "/auth/oidc", nil))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "Couldn&#39;t reach Authentik") {
		t.Errorf("want 502 with a message, got %d %s", rec.Code, rec.Body)
	}
	// Local sign-in still works.
	if rec := do(h, loginForm("u", "p", "/")); rec.Code != http.StatusSeeOther {
		t.Errorf("local login while provider is down: %d", rec.Code)
	}
}

// --- Sign in with PagerDuty ---

// fakePD plays both the PagerDuty identity server (authorize/token) and the
// REST API (GET /users/me).
type fakePD struct {
	srv       *httptest.Server
	mu        sync.Mutex
	challenge string
	expiresIn int
}

func newFakePD(t *testing.T) *fakePD {
	f := &fakePD{expiresIn: 86400}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if r.PostForm.Get("code") != "pd-code" || r.PostForm.Get("client_id") != "cid" || r.PostForm.Get("client_secret") != "csecret" ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"access_token": "pd-user-token", "token_type": "bearer", "expires_in": f.expiresIn, "refresh_token": "rt"})
	})
	mux.HandleFunc("GET /users/me", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pd-user-token" || r.Header.Get("Accept") != acceptPDv2 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"user":{"id":"PU1","name":"Taras Shevchuk","email":"taras@example.com"}}`)
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakePD) options() Options {
	return Options{
		PDOAuth: &config.PDOAuth{ClientID: "cid", ClientSecret: "csecret", BaseURL: f.srv.URL,
			Scopes: config.PDOAuthScopes, RedirectURL: "http://127.0.0.1:8080/auth/pagerduty/callback"},
		PDAPIURL: f.srv.URL,
	}
}

// pdLogin runs the whole PagerDuty sign-in and returns the session cookie.
func pdLogin(t *testing.T, f *fakePD, h http.Handler, next string) *httptest.ResponseRecorder {
	t.Helper()
	rec := do(h, httptest.NewRequest("GET", "/auth/pagerduty?next="+url.QueryEscape(next), nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	q := loc.Query()
	if loc.Path != "/oauth/authorize" || q.Get("client_id") != "cid" || q.Get("code_challenge_method") != "S256" ||
		q.Get("scope") != "incidents.read incidents.write users.read oncalls.read schedules.read escalation_policies.read teams.read" || q.Get("redirect_uri") != "http://127.0.0.1:8080/auth/pagerduty/callback" {
		t.Fatalf("authorize URL: %s", loc)
	}
	f.mu.Lock()
	f.challenge = q.Get("code_challenge")
	f.mu.Unlock()
	var flow *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == pdFlowCookie {
			flow = c
		}
	}
	req := httptest.NewRequest("GET", "/auth/pagerduty/callback?code=pd-code&state="+url.QueryEscape(q.Get("state")), nil)
	req.AddCookie(flow)
	return do(h, req)
}

func TestPagerDutyLogin(t *testing.T) {
	f := newFakePD(t)
	a, h := newTestApp(t, f.options())

	rec := pdLogin(t, f, h, "/?tab=high")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?tab=high" {
		t.Fatalf("callback: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	c := sessionFrom(t, rec)
	if strings.Contains(c.Value, "pd-user-token") {
		t.Fatal("the PagerDuty token must not be in the cookie")
	}

	var got User
	probe := a.Require(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got, _ = UserFrom(r.Context()) }))
	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(c)
	do(probe, req)
	if got.Name != "Taras Shevchuk" || got.Method != methodPD || got.PD != (PDCredential{Token: "pd-user-token", OAuth: true, Email: "taras@example.com"}) || got.Key() != "pagerduty:PU1" {
		t.Errorf("user = %+v", got)
	}

	// Sign out forgets the token: the old cookie no longer works.
	req = httptest.NewRequest("POST", "/logout", nil)
	req.AddCookie(c)
	do(h, req)
	req = httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.AddCookie(c)
	if rec := do(h, req); rec.Code != http.StatusUnauthorized {
		t.Errorf("after sign out: want 401, got %d", rec.Code)
	}
}

func TestPagerDutyTokenOnlyInMemory(t *testing.T) {
	f := newFakePD(t)
	_, h := newTestApp(t, f.options())
	c := sessionFrom(t, pdLogin(t, f, h, "/"))

	// A "restarted" board (same secret, empty memory) doesn't accept the session.
	_, restarted := newTestApp(t, f.options())
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.AddCookie(c)
	if rec := do(restarted, req); rec.Code != http.StatusUnauthorized {
		t.Errorf("after restart: want 401, got %d", rec.Code)
	}
}

func TestPagerDutySessionEndsWithToken(t *testing.T) {
	f := newFakePD(t)
	f.expiresIn = 600 // token valid 10 minutes, SESSION_TTL is 1 hour
	a, h := newTestApp(t, f.options())
	c := sessionFrom(t, pdLogin(t, f, h, "/"))
	if c.MaxAge > 600 {
		t.Errorf("session cookie outlives the token: MaxAge %d", c.MaxAge)
	}
	a.now = func() time.Time { return time.Now().Add(11 * time.Minute) }
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.AddCookie(c)
	if rec := do(h, req); rec.Code != http.StatusUnauthorized {
		t.Errorf("after the token expired: want 401, got %d", rec.Code)
	}
}

func TestPagerDutyLoginPage(t *testing.T) {
	f := newFakePD(t)
	opt := f.options()
	opt.LocalUser, opt.LocalPassword = "u", "p"
	_, h := newTestApp(t, opt)
	body := do(h, httptest.NewRequest("GET", "/login", nil)).Body.String()
	if !strings.Contains(body, "Sign in with PagerDuty") || !strings.Contains(body, `action="/login"`) || strings.Contains(body, "Authentik") {
		t.Errorf("login page with PagerDuty + local: %s", body)
	}

	// PagerDuty refuses (user clicked Deny on the consent screen).
	rec := do(h, httptest.NewRequest("GET", "/auth/pagerduty", nil))
	var flow *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == pdFlowCookie {
			flow = c
		}
	}
	req := httptest.NewRequest("GET", "/auth/pagerduty/callback?error=access_denied&error_description=User+denied", nil)
	req.AddCookie(flow)
	if rec := do(h, req); rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "User denied") {
		t.Errorf("denied: %d %s", rec.Code, rec.Body)
	}
}

// --- PagerDuty API key for password/OIDC sessions ---

func userOf(t *testing.T, a *Auth, c *http.Cookie) (User, bool) {
	t.Helper()
	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(c)
	return a.user(req)
}

func keyForm(c *http.Cookie, key, next string) *http.Request {
	form := url.Values{"key": {key}, "next": {next}}
	req := httptest.NewRequest("POST", "/pd-key", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "192.0.2.10:5555"
	req.AddCookie(c)
	return req
}

func TestAPIKeyForPasswordSession(t *testing.T) {
	signedOut := 0
	var checked []string
	opt := Options{
		LocalUser: "oncall", LocalPassword: "pw",
		CheckPDKey: func(_ context.Context, key string) error {
			checked = append(checked, key)
			if key != "u+good-key" {
				return errors.New("PagerDuty rejected this key.")
			}
			return nil
		},
		OnSignOut: func() { signedOut++ },
	}
	a, h := newTestApp(t, opt)
	c := sessionFrom(t, do(h, loginForm("oncall", "pw", "/?tab=high")))
	if u, ok := userOf(t, a, c); !ok || u.PD.Token != "" || u.Key() != "local:oncall" {
		t.Fatalf("fresh password session must have no PagerDuty key: %+v %v", u, ok)
	}

	// The key page greets the user and carries next.
	req := httptest.NewRequest("GET", "/pd-key?next=/%3Ftab%3Dhigh", nil)
	req.AddCookie(c)
	body := do(h, req).Body.String()
	if !strings.Contains(body, "Signed in as oncall") || !strings.Contains(body, `name="next" value="/?tab=high"`) || !strings.Contains(body, `type="password"`) {
		t.Errorf("key page: %s", body)
	}

	rec := do(h, keyForm(c, "wrong", "/?tab=high"))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "PagerDuty rejected this key.") {
		t.Errorf("bad key: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, keyForm(c, "  ", "/")); rec.Code != http.StatusBadRequest {
		t.Errorf("empty key: %d", rec.Code)
	}

	rec = do(h, keyForm(c, " u+good-key ", "/?tab=high"))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?tab=high" {
		t.Fatalf("good key: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	for _, ck := range rec.Result().Cookies() {
		if strings.Contains(ck.Value, "good-key") {
			t.Fatal("the key must not be sent to the browser")
		}
	}
	u, _ := userOf(t, a, c)
	if u.PD != (PDCredential{Token: "u+good-key"}) || !a.HasPDToken("u+good-key") {
		t.Errorf("key not kept for the session: %+v", u.PD)
	}
	if strings.Join(checked, ",") != "wrong,u+good-key" {
		t.Errorf("checked = %v", checked)
	}

	// A restart forgets the key; the session itself stays, so the user is
	// asked for the key again rather than for the password.
	a2, _ := newTestApp(t, opt)
	if u, ok := userOf(t, a2, c); !ok || u.PD.Token != "" {
		t.Errorf("after restart: %+v %v", u, ok)
	}

	// Sign out forgets the key and tells the board.
	req = httptest.NewRequest("POST", "/logout", nil)
	req.AddCookie(c)
	do(h, req)
	if a.HasPDToken("u+good-key") || signedOut != 1 {
		t.Errorf("after sign out: has key %v, OnSignOut calls %d", a.HasPDToken("u+good-key"), signedOut)
	}
}

func TestKeyPageAccess(t *testing.T) {
	_, h := newTestApp(t, Options{LocalUser: "u", LocalPassword: "p"})
	rec := do(h, httptest.NewRequest("GET", "/pd-key?next=/", nil))
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login?next=") {
		t.Errorf("signed out: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := do(h, keyForm(&http.Cookie{Name: "x", Value: "y"}, "k", "/")); rec.Code != http.StatusSeeOther {
		t.Errorf("post signed out: %d", rec.Code)
	}
	// After sign-in the key page goes on to the whole page, every query
	// parameter included.
	rec = do(h, httptest.NewRequest("GET", "/pd-key?next="+url.QueryEscape("/?tab=high&page=2"), nil))
	login, _ := url.Parse(rec.Header().Get("Location"))
	keyPage, _ := url.Parse(login.Query().Get("next"))
	if keyPage.Path != "/pd-key" || keyPage.Query().Get("next") != "/?tab=high&page=2" {
		t.Errorf("signed out, page with a query: %q", rec.Header().Get("Location"))
	}

	// PagerDuty users have their own token and never see the page.
	f := newFakePD(t)
	_, hp := newTestApp(t, f.options())
	c := sessionFrom(t, pdLogin(t, f, hp, "/"))
	req := httptest.NewRequest("GET", "/pd-key?next=/%3Ftab%3Dlow", nil)
	req.AddCookie(c)
	if rec := do(hp, req); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?tab=low" {
		t.Errorf("PagerDuty user on key page: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestOldCookieWithoutSessionID(t *testing.T) {
	a, h := newTestApp(t, Options{LocalUser: "u", LocalPassword: "p"})
	v, _ := a.sessions.encode(session{Name: "u", Subject: "u", Method: methodLocal, Expires: time.Now().Add(time.Hour).Unix(), Key: a.localKey})
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: v})
	if rec := do(h, req); rec.Code != http.StatusUnauthorized {
		t.Errorf("want 401, got %d", rec.Code)
	}
}

func TestLoginPageTheme(t *testing.T) {
	_, h := newTestApp(t, Options{LocalUser: "u", LocalPassword: "p"})
	req := httptest.NewRequest("GET", "/login", nil)
	req.Header.Set("Cookie", "pdboard_theme=dark")
	body := do(h, req).Body.String()
	if !strings.Contains(body, `<html lang="en" data-theme="dark">`) || !strings.Contains(body, `data-theme-set="dark"`) {
		t.Errorf("login page must follow the theme cookie: %.300s", body)
	}
}
