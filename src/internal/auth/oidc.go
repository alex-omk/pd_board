package auth

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"pdboard/internal/config"
	"pdboard/internal/metrics"
)

const oidcTimeout = 15 * time.Second

// oidcClient talks to the OIDC provider. The provider's configuration is
// fetched on first use (and retried until it works), so the board starts and
// local sign-in keeps working even while the provider is down.
type oidcClient struct {
	cfg  config.OIDC
	log  *slog.Logger
	http *http.Client

	mu    sync.Mutex
	ready *oidcReady
}

type oidcReady struct {
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
}

func newOIDCClient(cfg config.OIDC, log *slog.Logger) *oidcClient {
	return &oidcClient{cfg: cfg, log: log, http: &http.Client{Timeout: oidcTimeout}}
}

func (c *oidcClient) ctx(ctx context.Context) context.Context {
	ctx = oidc.ClientContext(ctx, c.http)
	return context.WithValue(ctx, oauth2.HTTPClient, c.http)
}

func (c *oidcClient) get(ctx context.Context) (*oidcReady, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ready != nil {
		return c.ready, nil
	}
	ctx, cancel := context.WithTimeout(ctx, oidcTimeout)
	defer cancel()
	p, err := oidc.NewProvider(c.ctx(ctx), c.cfg.Issuer)
	if err != nil {
		return nil, err
	}
	c.ready = &oidcReady{
		oauth: oauth2.Config{
			ClientID:     c.cfg.ClientID,
			ClientSecret: c.cfg.ClientSecret,
			Endpoint:     p.Endpoint(),
			RedirectURL:  c.cfg.RedirectURL,
			Scopes:       c.cfg.Scopes,
		},
		// Keys are fetched with a background context bound to our HTTP client.
		verifier: p.VerifierContext(oidc.ClientContext(context.Background(), c.http), &oidc.Config{ClientID: c.cfg.ClientID}),
	}
	return c.ready, nil
}

// handleOIDCStart sends the browser to the provider's login page.
func (a *Auth) handleOIDCStart(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if a.oidc == nil {
		a.renderLogin(w, r, http.StatusNotFound, loginPage{Next: next, Error: "Single sign-on is turned off."})
		return
	}
	p, err := a.oidc.get(r.Context())
	if err != nil {
		a.opt.Log.Error("OIDC provider unavailable", "issuer", a.opt.OIDC.Issuer, "err", err)
		a.renderLogin(w, r, http.StatusBadGateway, loginPage{Next: next,
			Error: fmt.Sprintf("Couldn't reach %s. Try again in a moment.", a.opt.OIDC.ProviderName)})
		return
	}
	flow := oidcFlow{
		State:    randomString(32),
		Nonce:    randomString(32),
		Verifier: oauth2.GenerateVerifier(),
		Next:     next,
		Expires:  a.now().Add(flowTTL).Unix(),
	}
	v, err := a.flows.encode(flow)
	if err != nil {
		a.opt.Log.Error("encode OIDC flow", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, a.cookie(r, flowCookie, v, "/auth/", flowTTL))
	http.Redirect(w, r, p.oauth.AuthCodeURL(flow.State, oidc.Nonce(flow.Nonce), oauth2.S256ChallengeOption(flow.Verifier)), http.StatusFound)
}

// handleOIDCCallback finishes the login: checks state, swaps the code for
// tokens (with the PKCE verifier), verifies the ID token and its nonce, and
// starts a board session.
func (a *Auth) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, msg string, logArgs ...any) {
		a.opt.Log.Warn("OIDC sign-in failed", logArgs...)
		metrics.Logins.WithLabelValues(methodOIDC, "failed").Inc()
		a.renderLogin(w, r, status, loginPage{Error: msg})
	}
	if a.oidc == nil {
		fail(http.StatusNotFound, "Single sign-on is turned off.")
		return
	}
	name := a.opt.OIDC.ProviderName
	q := r.URL.Query()

	var flow oidcFlow
	c, err := r.Cookie(flowCookie)
	http.SetCookie(w, a.cookie(r, flowCookie, "", "/auth/", -1)) // one use only
	if err != nil || a.flows.decode(c.Value, &flow) != nil || a.now().Unix() >= flow.Expires {
		fail(http.StatusBadRequest, "The sign-in took too long or was started in another browser. Try again.", "reason", "missing or expired flow cookie")
		return
	}
	if e := q.Get("error"); e != "" {
		fail(http.StatusUnauthorized, fmt.Sprintf("%s refused the sign-in: %s", name, firstNonEmpty(q.Get("error_description"), e)), "error", e, "description", q.Get("error_description"))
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

	p, err := a.oidc.get(r.Context())
	if err != nil {
		fail(http.StatusBadGateway, fmt.Sprintf("Couldn't reach %s. Try again in a moment.", name), "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(a.oidc.ctx(r.Context()), oidcTimeout)
	defer cancel()
	tok, err := p.oauth.Exchange(ctx, code, oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		fail(http.StatusBadGateway, fmt.Sprintf("%s didn't accept the sign-in. Try again.", name), "step", "token exchange", "err", err)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		fail(http.StatusBadGateway, fmt.Sprintf("%s didn't return an ID token. Check that the openid scope is allowed.", name), "step", "id_token missing")
		return
	}
	idt, err := p.verifier.Verify(ctx, raw)
	if err != nil {
		fail(http.StatusUnauthorized, "The sign-in couldn't be verified. Try again.", "step", "verify id_token", "err", err)
		return
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(flow.Nonce)) != 1 {
		fail(http.StatusUnauthorized, "The sign-in couldn't be verified. Try again.", "step", "nonce mismatch")
		return
	}
	var claims struct {
		Name              string `json:"name"`
		PreferredUsername string `json:"preferred_username"`
		Email             string `json:"email"`
	}
	if err := idt.Claims(&claims); err != nil {
		fail(http.StatusBadGateway, "The sign-in couldn't be verified. Try again.", "step", "claims", "err", err)
		return
	}
	u := User{
		Name:    firstNonEmpty(claims.Name, claims.PreferredUsername, claims.Email, idt.Subject),
		Subject: firstNonEmpty(claims.PreferredUsername, claims.Email, idt.Subject),
		ID:      idt.Subject, // stable per user at the provider
		Method:  methodOIDC,
	}
	if err := a.startSession(w, r, u); err != nil {
		fail(http.StatusInternalServerError, "Couldn't sign you in. Try again.", "err", err)
		return
	}
	a.opt.Log.Info("signed in", "user", u.Subject, "method", methodOIDC, "ip", clientIP(r))
	metrics.Logins.WithLabelValues(methodOIDC, "ok").Inc()
	http.Redirect(w, r, safeNext(flow.Next), http.StatusSeeOther)
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}
