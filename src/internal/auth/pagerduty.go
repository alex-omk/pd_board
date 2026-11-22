package auth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"pdboard/internal/config"
	"pdboard/internal/metrics"
)

// "Sign in with PagerDuty": the user signs in to a PagerDuty Scoped OAuth app
// and the board keeps their access token in memory, tied to the session, to
// acknowledge and resolve as them. Nothing is written to disk; the refresh
// token is discarded, so the session ends no later than the access token
// (1 day) and a restart signs these users out.

const (
	pdFlowCookie = "pdboard_pd"
	pdTimeout    = 15 * time.Second
	acceptPDv2   = "application/vnd.pagerduty+json;version=2"
)

type pdClient struct {
	oauth  oauth2.Config
	apiURL string // PD REST API, for GET /users/me
	http   *http.Client
}

func newPDClient(cfg config.PDOAuth, apiURL string) *pdClient {
	return &pdClient{
		oauth: oauth2.Config{
			ClientID:     cfg.ClientID,
			ClientSecret: cfg.ClientSecret,
			Endpoint: oauth2.Endpoint{
				AuthURL:   cfg.BaseURL + "/oauth/authorize",
				TokenURL:  cfg.BaseURL + "/oauth/token",
				AuthStyle: oauth2.AuthStyleInParams,
			},
			RedirectURL: cfg.RedirectURL,
			Scopes:      cfg.Scopes,
		},
		apiURL: apiURL,
		http:   &http.Client{Timeout: pdTimeout},
	}
}

type pdUser struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// me asks PagerDuty who the token belongs to.
func (c *pdClient) me(ctx context.Context, token string) (pdUser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiURL+"/users/me", nil)
	if err != nil {
		return pdUser{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", acceptPDv2)
	resp, err := c.http.Do(req)
	if err != nil {
		return pdUser{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return pdUser{}, fmt.Errorf("GET /users/me: HTTP %d: %.200s", resp.StatusCode, body)
	}
	var out struct {
		User pdUser `json:"user"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return pdUser{}, fmt.Errorf("GET /users/me: %w", err)
	}
	if out.User.ID == "" {
		return pdUser{}, fmt.Errorf("GET /users/me: no user in response")
	}
	return out.User, nil
}

// tokenStore keeps each session's PagerDuty credential (OAuth token or API
// key) in memory by session ID.
type tokenStore struct {
	mu sync.Mutex
	m  map[string]pdToken
}

type pdToken struct {
	token   string
	oauth   bool // user OAuth token; false = API key typed in on /pd-key
	email   string
	expires time.Time
}

func newTokenStore() *tokenStore { return &tokenStore{m: map[string]pdToken{}} }

func (s *tokenStore) put(sid string, t pdToken, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.m { // drop expired sessions so the map can't grow forever
		if !now.Before(v.expires) {
			delete(s.m, k)
		}
	}
	s.m[sid] = t
}

func (s *tokenStore) get(sid string, now time.Time) (pdToken, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.m[sid]
	if !ok || !now.Before(t.expires) {
		return pdToken{}, false
	}
	return t, true
}

func (s *tokenStore) has(token string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.m {
		if t.token == token && now.Before(t.expires) {
			return true
		}
	}
	return false
}

func (s *tokenStore) count(now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, t := range s.m {
		if now.Before(t.expires) {
			n++
		}
	}
	return n
}

func (s *tokenStore) remove(sid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, sid)
}

// handlePDStart sends the browser to PagerDuty's login and consent page.
func (a *Auth) handlePDStart(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if a.pd == nil {
		a.renderLogin(w, r, http.StatusNotFound, loginPage{Next: next, Error: "Sign-in with PagerDuty is turned off."})
		return
	}
	flow := oidcFlow{
		State:    randomString(32),
		Verifier: oauth2.GenerateVerifier(),
		Next:     next,
		Expires:  a.now().Add(flowTTL).Unix(),
	}
	v, err := a.pdFlows.encode(flow)
	if err != nil {
		a.opt.Log.Error("encode PagerDuty flow", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, a.cookie(r, pdFlowCookie, v, "/auth/", flowTTL))
	http.Redirect(w, r, a.pd.oauth.AuthCodeURL(flow.State, oauth2.S256ChallengeOption(flow.Verifier)), http.StatusFound)
}

// handlePDCallback swaps the code for a user token, asks PagerDuty who the
// user is and starts a session that holds the token in memory.
func (a *Auth) handlePDCallback(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, msg string, logArgs ...any) {
		a.opt.Log.Warn("PagerDuty sign-in failed", logArgs...)
		metrics.Logins.WithLabelValues(methodPD, "failed").Inc()
		a.renderLogin(w, r, status, loginPage{Error: msg})
	}
	if a.pd == nil {
		fail(http.StatusNotFound, "Sign-in with PagerDuty is turned off.")
		return
	}
	q := r.URL.Query()

	var flow oidcFlow
	c, err := r.Cookie(pdFlowCookie)
	http.SetCookie(w, a.cookie(r, pdFlowCookie, "", "/auth/", -1)) // one use only
	if err != nil || a.pdFlows.decode(c.Value, &flow) != nil || a.now().Unix() >= flow.Expires {
		fail(http.StatusBadRequest, "The sign-in took too long or was started in another browser. Try again.", "reason", "missing or expired flow cookie")
		return
	}
	if e := q.Get("error"); e != "" {
		fail(http.StatusUnauthorized, "PagerDuty refused the sign-in: "+firstNonEmpty(q.Get("error_description"), e), "error", e, "description", q.Get("error_description"))
		return
	}
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(flow.State)) != 1 {
		fail(http.StatusBadRequest, "The sign-in link is invalid. Try again.", "reason", "state mismatch")
		return
	}
	code := q.Get("code")
	if code == "" {
		fail(http.StatusBadRequest, "The sign-in link is invalid. Try again.", "reason", "no code")
		return
	}

	ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), oauth2.HTTPClient, a.pd.http), pdTimeout)
	defer cancel()
	tok, err := a.pd.oauth.Exchange(ctx, code, oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		fail(http.StatusBadGateway, "PagerDuty didn't accept the sign-in. Try again.", "step", "token exchange", "err", err)
		return
	}
	user, err := a.pd.me(ctx, tok.AccessToken)
	if err != nil {
		fail(http.StatusBadGateway, "Couldn't read your PagerDuty profile. Check that the app has the users.read scope.", "step", "users/me", "err", err)
		return
	}

	// The session lives as long as the token, at most SESSION_TTL.
	expires := a.now().Add(a.opt.TTL)
	if !tok.Expiry.IsZero() && tok.Expiry.Add(-time.Minute).Before(expires) {
		expires = tok.Expiry.Add(-time.Minute)
	}
	sid := randomString(32)
	a.tokens.put(sid, pdToken{token: tok.AccessToken, oauth: true, email: user.Email, expires: expires}, a.now())
	u := User{Name: firstNonEmpty(user.Name, user.Email, user.ID), Subject: firstNonEmpty(user.Email, user.ID), ID: user.ID, Method: methodPD}
	if err := a.startSessionUntil(w, r, u, sid, expires); err != nil {
		a.tokens.remove(sid)
		fail(http.StatusInternalServerError, "Couldn't sign you in. Try again.", "err", err)
		return
	}
	a.opt.Log.Info("signed in", "user", u.Subject, "method", methodPD, "ip", clientIP(r))
	metrics.Logins.WithLabelValues(methodPD, "ok").Inc()
	http.Redirect(w, r, safeNext(flow.Next), http.StatusSeeOther)
}
