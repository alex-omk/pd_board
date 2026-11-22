package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"pdboard/internal/metrics"
	"sync"
	"time"
)

const (
	// After loginAttempts wrong passwords from one IP within loginWindow,
	// further attempts from that IP are refused until the window passes.
	loginAttempts = 10
	loginWindow   = 5 * time.Minute
	maxFormBytes  = 16 << 10
)

func (a *Auth) handleLocalLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	next := safeNext(r.FormValue("next"))
	username := r.FormValue("username")
	page := loginPage{Next: next, Username: username}

	if !a.localEnabled() {
		page.Error = "Sign-in with a username and password is turned off."
		a.renderLogin(w, r, http.StatusNotFound, page)
		return
	}
	ip := clientIP(r)
	if !a.limiter.allow(ip, a.now()) {
		a.opt.Log.Warn("login blocked: too many attempts", "ip", ip)
		metrics.Logins.WithLabelValues(methodLocal, "blocked").Inc()
		page.Error = "Too many failed attempts. Try again in a few minutes."
		a.renderLogin(w, r, http.StatusTooManyRequests, page)
		return
	}
	if !a.checkLocal(username, r.FormValue("password")) {
		a.limiter.fail(ip, a.now())
		a.opt.Log.Warn("login failed", "user", username, "ip", ip)
		metrics.Logins.WithLabelValues(methodLocal, "failed").Inc()
		page.Error = "Wrong username or password."
		a.renderLogin(w, r, http.StatusUnauthorized, page)
		return
	}
	a.limiter.reset(ip)
	u := User{Name: a.opt.LocalUser, Subject: a.opt.LocalUser, ID: a.opt.LocalUser, Method: methodLocal}
	if err := a.startSession(w, r, u); err != nil {
		a.opt.Log.Error("start session", "err", err)
		page.Error = "Couldn't sign you in. Try again."
		a.renderLogin(w, r, http.StatusInternalServerError, page)
		return
	}
	a.opt.Log.Info("signed in", "user", u.Subject, "method", methodLocal, "ip", ip)
	metrics.Logins.WithLabelValues(methodLocal, "ok").Inc()
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// checkLocal compares in constant time; hashing first hides the lengths.
func (a *Auth) checkLocal(username, password string) bool {
	eq := func(x, y string) int {
		hx, hy := sha256.Sum256([]byte(x)), sha256.Sum256([]byte(y))
		return subtle.ConstantTimeCompare(hx[:], hy[:])
	}
	return eq(username, a.opt.LocalUser)&eq(password, a.opt.LocalPassword) == 1
}

// limiter counts failed logins per IP in a fixed window.
type limiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	byIP   map[string]*attempts
}

type attempts struct {
	n     int
	start time.Time
}

func newLimiter(max int, window time.Duration) *limiter {
	return &limiter{max: max, window: window, byIP: map[string]*attempts{}}
}

func (l *limiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.byIP[ip]
	return a == nil || now.Sub(a.start) >= l.window || a.n < l.max
}

func (l *limiter) fail(ip string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, a := range l.byIP { // drop stale entries so the map can't grow forever
		if now.Sub(a.start) >= l.window {
			delete(l.byIP, k)
		}
	}
	a := l.byIP[ip]
	if a == nil {
		a = &attempts{start: now}
		l.byIP[ip] = a
	}
	a.n++
}

func (l *limiter) reset(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.byIP, ip)
}
