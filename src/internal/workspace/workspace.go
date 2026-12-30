// Package workspace runs one board per PagerDuty credential. There is no
// shared API key: each signed-in session brings its own credential (an OAuth
// token or an API key typed in after signing in, both kept in memory by the
// auth package), and the board for it — poller, incident details cache and
// Acknowledge/Resolve — exists only in memory while sessions use it.
package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"pdboard/internal/auth"
	"pdboard/internal/board"
	"pdboard/internal/pagerduty"
)

const (
	// DefaultIdleTimeout stops a board nobody has loaded for this long. An open
	// board tab reloads itself every poll interval, which keeps it alive.
	DefaultIdleTimeout = 10 * time.Minute
	// firstLoadWait is how long the first request waits for the first poll,
	// so the page opens with incidents instead of "Loading…".
	firstLoadWait = 20 * time.Second
	detailsTTL    = 15 * time.Second
	sweepEvery    = time.Minute
)

type Options struct {
	APIURL       string
	PollInterval time.Duration
	Location     *time.Location
	Settings     func(*http.Request) board.Settings // the requesting user's own settings
	Log          *slog.Logger
	IdleTimeout  time.Duration
	// Alive reports whether some session still holds the token; boards whose
	// token no session holds any more are stopped.
	Alive      func(token string) bool
	HTTPClient *http.Client // nil = default
	// Redirects feeds every board's "Redirect alerts" card; nil hides it.
	Redirects *board.Redirects
	Version   string // shown at the bottom of every board
}

type Manager struct {
	opt    Options
	mu     sync.Mutex
	boards map[string]*entry // by fingerprint of the token
	now    func() time.Time
}

type entry struct {
	token    string
	handler  http.Handler
	poller   *board.Poller
	cancel   context.CancelFunc
	lastUsed time.Time
}

func New(opt Options) *Manager {
	if opt.IdleTimeout == 0 {
		opt.IdleTimeout = DefaultIdleTimeout
	}
	return &Manager{opt: opt, boards: map[string]*entry{}, now: time.Now}
}

// ServeHTTP sends a signed-in user to the board for their PagerDuty
// credential, or to /pd-key if they haven't entered one yet.
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok || u.PD.Token == "" {
		if auth.IsNavigation(r) {
			http.Redirect(w, r, "/pd-key?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"Enter a PagerDuty API key first."}` + "\n"))
		return
	}
	e, err := m.get(u.PD)
	if err != nil {
		m.opt.Log.Error("start board", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	select { // first load: give the first poll a moment
	case <-e.poller.Ready():
	case <-r.Context().Done():
		return
	case <-time.After(firstLoadWait):
	}
	e.handler.ServeHTTP(w, r)
}

func fingerprint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:4])
}

// get returns the board for the credential, starting it if needed.
func (m *Manager) get(cred auth.PDCredential) (*entry, error) {
	fp := fingerprint(cred.Token)
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.boards[fp]; ok && e.token == cred.Token {
		e.lastUsed = m.now()
		return e, nil
	}

	kind := "api key"
	client := pagerduty.NewClient(m.opt.APIURL, cred.Token, m.opt.HTTPClient)
	if cred.OAuth {
		kind = "oauth"
		client = pagerduty.NewUserClient(m.opt.APIURL, cred.Token, cred.Email, m.opt.HTTPClient)
	}
	log := m.opt.Log.With("pd", fp)
	poller := board.NewTeamPoller(client, m.opt.PollInterval, log)
	details := board.NewDetailsCache(client, detailsTTL)
	oncall := board.NewOnCallCache(client, log)
	teams := board.NewTeamsCache(client)
	resolved := board.NewResolvedCache(client, log)
	deps := board.Deps{
		Snapshots: poller,
		Details:   details,
		Resolved:  resolved,
		Settings:  m.opt.Settings,
		OnCall:    oncall,
		Teams:     teams,
		People:    board.NewPeopleCache(client),
		Redirects: m.opt.Redirects,
		Version:   m.opt.Version,
		Location:  m.opt.Location,
		Log:       log,
		UserName: func(r *http.Request) string {
			u, _ := auth.UserFrom(r.Context())
			return u.Name
		},
		UserKey: func(r *http.Request) string {
			u, _ := auth.UserFrom(r.Context())
			return u.Key()
		},
	}
	deps.Actions = board.NewIncidentActions(client, poller, details, resolved, log)
	srv, err := board.NewServer(deps)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	go poller.Run(ctx)
	e := &entry{token: cred.Token, handler: srv, poller: poller, cancel: cancel, lastUsed: m.now()}
	if old, ok := m.boards[fp]; ok { // fingerprint clash: replace
		old.cancel()
	}
	m.boards[fp] = e
	log.Info("board started", "credential", kind, "boards", len(m.boards))
	return e, nil
}

// Sweep stops boards that nobody used for IdleTimeout or whose credential no
// session holds any more (signed out, expired), dropping the token with them.
func (m *Manager) Sweep() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for fp, e := range m.boards {
		idle := m.now().Sub(e.lastUsed) >= m.opt.IdleTimeout
		orphan := m.opt.Alive != nil && !m.opt.Alive(e.token)
		if idle || orphan {
			e.cancel()
			delete(m.boards, fp)
			m.opt.Log.Info("board stopped", "pd", fp, "idle", idle, "signed_out", orphan, "boards", len(m.boards))
		}
	}
}

// Run sweeps every minute until ctx is done, then stops every board.
func (m *Manager) Run(ctx context.Context) {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			m.mu.Lock()
			for fp, e := range m.boards {
				e.cancel()
				delete(m.boards, fp)
			}
			m.mu.Unlock()
			return
		case <-t.C:
			m.Sweep()
		}
	}
}

// Len is the number of running boards.
func (m *Manager) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.boards)
}
