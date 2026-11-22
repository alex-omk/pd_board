package pagerduty

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"
)

func noSleep(context.Context, time.Duration) error { return nil }

func TestListIncidentsPaginatesAndSendsFilters(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if got := r.Header.Get("Authorization"); got != "Token token=secret" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Accept"); got != acceptHeader {
			t.Errorf("Accept = %q", got)
		}
		q := r.URL.Query()
		if got := q["statuses[]"]; len(got) != 2 || got[0] != "triggered" || got[1] != "acknowledged" {
			t.Errorf("statuses[] = %v", got)
		}
		if got := q["team_ids[]"]; len(got) != 2 || got[0] != "T1" || got[1] != "T2" {
			t.Errorf("team_ids[] = %v", got)
		}
		if q.Get("date_range") != "all" || q.Get("limit") != "100" || q.Get("sort_by") != "created_at:desc" {
			t.Errorf("unexpected query %s", r.URL.RawQuery)
		}

		offset, _ := strconv.Atoi(q.Get("offset"))
		n := 100
		if offset == 100 {
			n = 7
		}
		resp := listIncidentsResponse{More: offset == 0}
		for i := range n {
			resp.Incidents = append(resp.Incidents, Incident{ID: "P" + strconv.Itoa(offset+i)})
		}
		json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "secret", srv.Client())
	got, err := c.ListIncidents(t.Context(), ListIncidentsOptions{
		Statuses:     []string{StatusTriggered, StatusAcknowledged},
		TeamIDs:      []string{"T1", "T2"},
		SortBy:       "created_at:desc",
		DateRangeAll: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 107 || calls != 2 {
		t.Fatalf("got %d incidents in %d calls, want 107 in 2", len(got), calls)
	}
}

func TestRetriesOnRateLimit(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("ratelimit-reset", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":{"message":"Rate Limit Exceeded","code":2020}}`))
			return
		}
		w.Write([]byte(`{"incidents":[{"id":"P1","urgency":"high"}],"more":false}`))
	}))
	defer srv.Close()

	var waited []time.Duration
	c := NewClient(srv.URL, "k", srv.Client())
	c.sleep = func(_ context.Context, d time.Duration) error { waited = append(waited, d); return nil }

	got, err := c.ListIncidents(t.Context(), ListIncidentsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Urgency != UrgencyHigh {
		t.Fatalf("got %+v", got)
	}
	if len(waited) != 1 || waited[0] != 3*time.Second {
		t.Fatalf("waited %v, want [3s]", waited)
	}
}

func TestAPIErrorIsReturned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":{"message":"Unauthorized","code":2006}}`))
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "bad", srv.Client())
	c.sleep = noSleep
	_, err := c.ListIncidents(t.Context(), ListIncidentsOptions{})
	apiErr, ok := err.(*APIError)
	if !ok || apiErr.StatusCode != 401 || apiErr.Code != 2006 {
		t.Fatalf("err = %v", err)
	}
}

func TestIncidentDetailEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/incidents/Q1":
			w.Write([]byte(`{"incident":{"id":"Q1","title":"t","resolved_at":null,"priority":{"id":"P","summary":"P1","name":"P1"},"alert_counts":{"all":3}}}`))
		case "/incidents/Q1/alerts":
			if q.Get("limit") != "100" || q.Get("sort_by") != "created_at:desc" {
				t.Errorf("alerts query %s", r.URL.RawQuery)
			}
			w.Write([]byte(`{"alerts":[{"id":"A1","severity":"critical","body":{"details":{"k":"v"}}}],"more":true}`))
		case "/incidents/Q1/notes":
			w.Write([]byte(`{"notes":[{"id":"N1","content":"hi","user":{"summary":"u"}}]}`))
		case "/incidents/Q1/log_entries":
			if q.Get("is_overview") != "true" {
				t.Errorf("log query %s", r.URL.RawQuery)
			}
			w.Write([]byte(`{"log_entries":[{"id":"L1","type":"trigger_log_entry","summary":"Triggered"}],"more":false}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "k", srv.Client())
	ctx := t.Context()
	inc, err := c.GetIncident(ctx, "Q1")
	if err != nil || inc.Title != "t" || inc.ResolvedAt != nil || inc.Priority.Name != "P1" || inc.AlertCounts.All != 3 {
		t.Fatalf("GetIncident = %+v, %v", inc, err)
	}
	alerts, more, err := c.ListIncidentAlerts(ctx, "Q1")
	if err != nil || len(alerts) != 1 || !more || string(alerts[0].Body.Details) != `{"k":"v"}` {
		t.Fatalf("alerts = %+v %v %v", alerts, more, err)
	}
	notes, err := c.ListIncidentNotes(ctx, "Q1")
	if err != nil || len(notes) != 1 || notes[0].User.Summary != "u" {
		t.Fatalf("notes = %+v %v", notes, err)
	}
	logs, more, err := c.ListIncidentLogEntries(ctx, "Q1", true)
	if err != nil || len(logs) != 1 || more || logs[0].Type != "trigger_log_entry" {
		t.Fatalf("logs = %+v %v %v", logs, more, err)
	}
}

func TestSetIncidentStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/incidents/Q1" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("From"); got != "bot@example.com" {
			t.Errorf("From = %q", got)
		}
		var body struct {
			Incident struct{ Type, Status string } `json:"incident"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Incident.Type != "incident_reference" || body.Incident.Status != "acknowledged" {
			t.Errorf("body = %+v, %v", body, err)
		}
		w.Write([]byte(`{"incident":{"id":"Q1","status":"acknowledged","incident_number":7}}`))
	}))
	defer srv.Close()

	inc, err := NewClient(srv.URL, "k", srv.Client()).SetIncidentStatus(t.Context(), "Q1", StatusAcknowledged, "bot@example.com")
	if err != nil || inc.Status != StatusAcknowledged || inc.IncidentNumber != 7 {
		t.Fatalf("inc = %+v, err = %v", inc, err)
	}
}

func TestAcknowledgeWithUserTokenSendsNoFrom(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := r.Header["From"]; ok {
			t.Errorf("From header must not be sent when no email is configured, got %q", r.Header.Get("From"))
		}
		w.Write([]byte(`{"incident":{"id":"Q1","status":"acknowledged"}}`))
	}))
	defer srv.Close()

	if _, err := NewClient(srv.URL, "user-token", srv.Client()).SetIncidentStatus(t.Context(), "Q1", StatusAcknowledged, ""); err != nil {
		t.Fatal(err)
	}
}

func TestUserClient(t *testing.T) {
	var auth, from []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		from = append(from, r.Header.Get("From"))
		w.Write([]byte(`{"incident":{"id":"Q1","status":"acknowledged"},"incidents":[]}`))
	}))
	defer srv.Close()

	u := NewUserClient(srv.URL, "user-at", "olena@example.com", srv.Client())
	if _, err := u.SetIncidentStatus(t.Context(), "Q1", StatusAcknowledged, "bot@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := u.CheckAccess(t.Context()); err != nil {
		t.Fatal(err)
	}
	k := NewClient(srv.URL, "api-key", srv.Client())
	if _, err := k.SetIncidentStatus(t.Context(), "Q1", StatusResolved, "bot@example.com"); err != nil {
		t.Fatal(err)
	}
	wantAuth := []string{"Bearer user-at", "Bearer user-at", "Token token=api-key"}
	wantFrom := []string{"olena@example.com", "", "bot@example.com"}
	if !slices.Equal(auth, wantAuth) || !slices.Equal(from, wantFrom) {
		t.Errorf("auth = %q, from = %q", auth, from)
	}
}

func TestCheckAccessRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":{"message":"Unauthorized","code":2006}}`))
	}))
	defer srv.Close()
	err := NewClient(srv.URL, "bad", srv.Client()).CheckAccess(t.Context())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Errorf("want 401 APIError, got %v", err)
	}
}
