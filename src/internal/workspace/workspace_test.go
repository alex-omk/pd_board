package workspace

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"pdboard/internal/auth"
	"pdboard/internal/board"
	"pdboard/internal/profiles"
)

// fakePD answers the incident list with one incident whose title names the
// credential it was asked with, so tests can see whose board they got.
type fakePD struct {
	mu   sync.Mutex
	auth []string
}

func (f *fakePD) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a := r.Header.Get("Authorization")
	f.mu.Lock()
	f.auth = append(f.auth, a)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, `{"incidents":[{"id":"Q1","incident_number":1,"title":"seen with `+a+`","urgency":"high","status":"triggered","created_at":"2026-11-20T10:00:00Z"}],"more":false}`)
}

func newManager(t *testing.T, alive func(string) bool) (*Manager, *fakePD) {
	t.Helper()
	f := &fakePD{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	db, err := profiles.Open("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := New(Options{
		APIURL:       srv.URL,
		PollInterval: time.Hour,
		Location:     time.UTC,
		Settings: func(r *http.Request) board.Settings {
			u, _ := auth.UserFrom(r.Context())
			return db.For(u.Key(), u.Name)
		},
		Log:   slog.New(slog.DiscardHandler),
		Alive: alive,
	})
	t.Cleanup(func() {
		m.opt.Alive = func(string) bool { return false }
		m.Sweep()
	})
	return m, f
}

func get(m *Manager, u *auth.User, navigate bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/?tab=high", nil)
	if navigate {
		req.Header.Set("Sec-Fetch-Mode", "navigate")
	} else {
		req.Header.Set("Sec-Fetch-Mode", "cors")
	}
	if u != nil {
		req = req.WithContext(auth.WithUser(req.Context(), *u))
	}
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, req)
	return rec
}

func TestNoCredentialGoesToKeyPage(t *testing.T) {
	m, _ := newManager(t, nil)
	u := &auth.User{Name: "oncall", Method: "local"}
	if rec := get(m, u, true); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/pd-key?next=%2F%3Ftab%3Dhigh" {
		t.Errorf("page load: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := get(m, u, false); rec.Code != http.StatusUnauthorized {
		t.Errorf("fetch: want 401, got %d", rec.Code)
	}
	if m.Len() != 0 {
		t.Error("no board may start without a credential")
	}
}

func TestBoardPerCredential(t *testing.T) {
	m, _ := newManager(t, nil)
	key := &auth.User{Name: "oncall", Method: "local", PD: auth.PDCredential{Token: "api-key-1"}}
	oauth := &auth.User{Name: "Taras", Method: "pagerduty", PD: auth.PDCredential{Token: "oauth-1", OAuth: true, Email: "t@example.com"}}

	rec := get(m, key, true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "seen with Token token=api-key-1") || !strings.Contains(rec.Body.String(), "oncall") {
		t.Fatalf("api key board: %d %s", rec.Code, rec.Body)
	}
	get(m, key, true)
	if m.Len() != 1 {
		t.Errorf("the same credential must reuse its board, have %d", m.Len())
	}

	rec = get(m, oauth, true)
	if !strings.Contains(rec.Body.String(), "seen with Bearer oauth-1") || strings.Contains(rec.Body.String(), "api-key-1") {
		t.Errorf("oauth board must use only the user's token: %s", rec.Body)
	}
	if m.Len() != 2 {
		t.Errorf("want 2 boards, have %d", m.Len())
	}
}

func TestSweep(t *testing.T) {
	alive := map[string]bool{"k1": true, "k2": true}
	var mu sync.Mutex
	m, _ := newManager(t, func(tok string) bool { mu.Lock(); defer mu.Unlock(); return alive[tok] })
	get(m, &auth.User{PD: auth.PDCredential{Token: "k1"}}, true)
	get(m, &auth.User{PD: auth.PDCredential{Token: "k2"}}, true)

	mu.Lock()
	alive["k1"] = false // signed out
	mu.Unlock()
	m.Sweep()
	if m.Len() != 1 {
		t.Fatalf("signed-out credential's board must stop, have %d", m.Len())
	}

	m.now = func() time.Time { return time.Now().Add(DefaultIdleTimeout + time.Second) }
	m.Sweep()
	if m.Len() != 0 {
		t.Errorf("idle board must stop, have %d", m.Len())
	}
}
