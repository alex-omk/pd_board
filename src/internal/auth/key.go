package auth

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"pdboard/internal/metrics"
	"pdboard/internal/theme"
)

// Users who sign in with a password or OIDC have no PagerDuty identity, so
// right after signing in they are asked for a PagerDuty REST API key. It is
// stored like the OAuth tokens: in memory, under the session ID, until the
// session ends, the user signs out or the board restarts.

const (
	keyCheckTimeout = 15 * time.Second
	maxKeyLen       = 200
)

type keyPage struct {
	Name  string
	Next  string
	Error string
	Theme string // "light", "dark" or "" (Auto)
}

func (a *Auth) handleKeyPage(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	u, ok := a.user(r)
	if !ok {
		http.Redirect(w, r, "/login?next="+url.QueryEscape("/pd-key?next="+next), http.StatusSeeOther)
		return
	}
	if u.Method == methodPD {
		http.Redirect(w, r, next, http.StatusSeeOther) // has its own token
		return
	}
	a.renderKey(w, r, http.StatusOK, keyPage{Name: u.Name, Next: next})
}

func (a *Auth) handleKeySubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	next := safeNext(r.FormValue("next"))
	s, ok := a.session(r)
	u, okUser := a.user(r)
	if !ok || !okUser {
		http.Redirect(w, r, "/login?next="+url.QueryEscape("/pd-key?next="+next), http.StatusSeeOther)
		return
	}
	if u.Method == methodPD {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	page := keyPage{Name: u.Name, Next: next}

	key := strings.TrimSpace(r.FormValue("key"))
	if key == "" || len(key) > maxKeyLen || strings.ContainsAny(key, " \t\r\n") {
		page.Error = "Enter a PagerDuty REST API key."
		a.renderKey(w, r, http.StatusBadRequest, page)
		return
	}
	ip := clientIP(r)
	if !a.limiter.allow("key:"+ip, a.now()) {
		page.Error = "Too many failed attempts. Try again in a few minutes."
		metrics.Logins.WithLabelValues("api_key", "blocked").Inc()
		a.renderKey(w, r, http.StatusTooManyRequests, page)
		return
	}
	if a.opt.CheckPDKey != nil {
		ctx, cancel := context.WithTimeout(r.Context(), keyCheckTimeout)
		defer cancel()
		if err := a.opt.CheckPDKey(ctx, key); err != nil {
			a.limiter.fail("key:"+ip, a.now())
			a.opt.Log.Warn("PagerDuty API key rejected", "user", u.Subject, "ip", ip, "err", err)
			metrics.Logins.WithLabelValues("api_key", "failed").Inc()
			page.Error = err.Error()
			a.renderKey(w, r, http.StatusBadRequest, page)
			return
		}
	}
	a.limiter.reset("key:" + ip)
	a.tokens.put(s.SID, pdToken{token: key, expires: time.Unix(s.Expires, 0)}, a.now())
	a.opt.Log.Info("PagerDuty API key set for session", "user", u.Subject, "method", u.Method)
	metrics.Logins.WithLabelValues("api_key", "ok").Inc()
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (a *Auth) renderKey(w http.ResponseWriter, r *http.Request, status int, p keyPage) {
	p.Theme = theme.FromRequest(r)
	var buf bytes.Buffer
	if err := a.tmpl.ExecuteTemplate(&buf, "key.html", p); err != nil {
		a.opt.Log.Error("render key page", "err", err)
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
