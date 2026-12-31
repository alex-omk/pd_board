package board

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pdboard/internal/pagerduty"
)

type fakeFetcher struct {
	calls    atomic.Int32
	incErr   error
	notesErr error
	status   string // incident status; default "acknowledged"
}

func (f *fakeFetcher) GetIncident(_ context.Context, id string) (pagerduty.Incident, error) {
	f.calls.Add(1)
	if f.incErr != nil {
		return pagerduty.Incident{}, f.incErr
	}
	resolved := now.Add(-time.Minute)
	return pagerduty.Incident{
		ID: id, IncidentNumber: 42, Title: "DB <down>", Status: f.statusOr("acknowledged"), Urgency: "high",
		HTMLURL: "https://x.pagerduty.com/incidents/" + id, CreatedAt: now.Add(-2 * time.Hour),
		Service:          pagerduty.Reference{Summary: "billing-api", HTMLURL: "https://x.pagerduty.com/services/S1"},
		EscalationPolicy: &pagerduty.Reference{Summary: "Primary EP"},
		Priority:         &pagerduty.Priority{Name: "P1"},
		Assignments:      []pagerduty.Assignment{{At: now.Add(-time.Hour), Assignee: pagerduty.Reference{Summary: "alice"}}},
		Acknowledgements: []pagerduty.Acknowledgement{{At: now.Add(-30 * time.Minute), Acknowledger: pagerduty.Reference{Summary: "bob"}}},
		AlertCounts:      pagerduty.AlertCounts{All: 2, Triggered: 1, Resolved: 1},
		ResolvedAt:       &resolved,
	}, nil
}

func (f *fakeFetcher) ListIncidentAlerts(context.Context, string) ([]pagerduty.Alert, bool, error) {
	return []pagerduty.Alert{{
		Summary: "CPU 99% on db-1", Status: "triggered", Severity: "critical", CreatedAt: now,
		Body: &pagerduty.AlertBody{
			Details:  json.RawMessage(`{"host":"db-1","metrics":{"cpu":99},"log":"line1\nline2"}`),
			Contexts: []pagerduty.Context{{Type: "link", Href: "https://grafana.example.com/d/1", Text: "Dashboard"}},
		},
	}}, true, nil
}

func (f *fakeFetcher) ListIncidentNotes(context.Context, string) ([]pagerduty.Note, error) {
	if f.notesErr != nil {
		return nil, f.notesErr
	}
	return []pagerduty.Note{{User: pagerduty.Reference{Summary: "carol"}, Content: "Restarted replica", CreatedAt: now}}, nil
}

func (f *fakeFetcher) ListIncidentLogEntries(context.Context, string) ([]pagerduty.LogEntry, bool, error) {
	return []pagerduty.LogEntry{
		{Type: "notify_log_entry", Summary: "Notified bob", CreatedAt: now.Add(-2 * time.Hour)},
		{Type: "assign_log_entry", Summary: "Assigned to bob", CreatedAt: now.Add(-2 * time.Hour)},
		{Type: "trigger_log_entry", Summary: "Triggered through the API", CreatedAt: now.Add(-2 * time.Hour)},
		{Type: "acknowledge_log_entry", Summary: "Acknowledged by bob", CreatedAt: now.Add(-30 * time.Minute)},
	}, false, nil
}

func newTestServer(t *testing.T, f DetailsFetcher) *Server {
	srv, _ := newBoard(t, Snapshot{}, f)
	srv.Location = time.UTC
	return srv
}

func get(srv http.Handler, path string) (int, string) {
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

func TestIncidentFragment(t *testing.T) {
	srv := newTestServer(t, &fakeFetcher{})
	code, html := get(srv, "/incidents/Q1ABC")
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, html)
	}
	for _, want := range []string{
		"DB &lt;down&gt;", "#42", "P1", "billing-api", "Primary EP", "alice", "bob",
		"CPU 99% on db-1", "sev-critical", "Dashboard", "db-1", `&#34;cpu&#34;: 99`, "line1\nline2",
		"Restarted replica", "carol", "Acknowledged by bob", "tl-trigger", "tl-assign", "Assigned to bob", "tl-notify", "Notified bob", "Showing the latest 1 alerts",
		"Open in PagerDuty",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("fragment missing %q", want)
		}
	}
	// Timeline is newest first.
	if strings.Index(html, "Acknowledged by bob") > strings.Index(html, "Triggered through the API") {
		t.Error("timeline must be newest first")
	}
}

func TestIncidentFragmentErrors(t *testing.T) {
	srv := newTestServer(t, &fakeFetcher{})
	if code, _ := get(srv, "/incidents/bad%2Fid"); code != http.StatusBadRequest {
		t.Errorf("invalid id: status %d", code)
	}

	srv = newTestServer(t, &fakeFetcher{incErr: &pagerduty.APIError{StatusCode: 404, Message: "Not Found"}})
	if code, html := get(srv, "/incidents/QNOPE"); code != http.StatusNotFound || !strings.Contains(html, "Incident not found") {
		t.Errorf("not found: status %d body %s", code, html)
	}

	// A failing secondary section still renders the rest.
	srv = newTestServer(t, &fakeFetcher{notesErr: errors.New("boom")})
	code, html := get(srv, "/incidents/Q1ABC")
	if code != http.StatusOK || !strings.Contains(html, "Could not load notes: boom") || !strings.Contains(html, "CPU 99% on db-1") {
		t.Errorf("partial failure: status %d body %s", code, html)
	}
}

func TestDetailsCache(t *testing.T) {
	f := &fakeFetcher{}
	c := NewDetailsCache(f, time.Minute)
	clock := now
	c.now = func() time.Time { return clock }

	for range 3 {
		if _, err := c.Get(t.Context(), "Q1"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("GetIncident called %d times within TTL, want 1", n)
	}
	clock = clock.Add(2 * time.Minute)
	c.Get(t.Context(), "Q1")
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("GetIncident called %d times after TTL, want 2", n)
	}

	// Partial failures are not cached.
	f2 := &fakeFetcher{notesErr: errors.New("boom")}
	c2 := NewDetailsCache(f2, time.Minute)
	c2.Get(t.Context(), "Q1")
	c2.Get(t.Context(), "Q1")
	if n := f2.calls.Load(); n != 2 {
		t.Fatalf("partial result was cached: %d calls", n)
	}
}

func TestRenderDetails(t *testing.T) {
	rows, raw := renderDetails(json.RawMessage(`"plain text details"`))
	if rows != nil || raw != "plain text details" {
		t.Errorf("string details: %v %q", rows, raw)
	}
	if rows, raw := renderDetails(json.RawMessage(`null`)); rows != nil || raw != "" {
		t.Errorf("null details: %v %q", rows, raw)
	}
	rows, _ = renderDetails(json.RawMessage(`{"b":"x","a":[1,2]}`))
	if len(rows) != 2 || rows[0].Key != "a" || !rows[0].Pre || rows[1].Value != "x" || rows[1].Pre {
		t.Errorf("object details: %+v", rows)
	}
}

func (f *fakeFetcher) statusOr(def string) string {
	if f.status != "" {
		return f.status
	}
	return def
}

// The modal shows Acknowledge/Resolve next to "Open in PagerDuty" for open
// incidents, "Acked" once acknowledged, nothing for resolved ones or without
// actions.
func TestIncidentModalActions(t *testing.T) {
	for _, tc := range []struct {
		status, want, notWant string
		actions               bool
	}{
		{"triggered", `data-action="acknowledge" data-id="Q1"`, `class="acked"`, true},
		{"acknowledged", `class="acked"`, `data-action="acknowledge"`, true},
		{"resolved", "Open in PagerDuty", "modal-act", true},
		{"triggered", "Open in PagerDuty", "modal-act", false},
	} {
		srv := newTestServer(t, &fakeFetcher{status: tc.status})
		if tc.actions {
			srv.Actions = &fakeActions{}
		}
		_, html := get(srv, "/incidents/Q1")
		if !strings.Contains(html, tc.want) || strings.Contains(html, tc.notWant) {
			t.Errorf("%s (actions %v): want %q, not %q", tc.status, tc.actions, tc.want, tc.notWant)
		}
		resolveShown := strings.Contains(html, `data-action="resolve" data-id="Q1"`)
		if resolveShown != (tc.actions && tc.status != "resolved") {
			t.Errorf("%s (actions %v): Resolve shown = %v", tc.status, tc.actions, resolveShown)
		}
	}
}
