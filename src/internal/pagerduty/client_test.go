package pagerduty

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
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
			if q.Get("limit") != "100" || q.Get("is_overview") == "true" { // all of it: assignments and notifications too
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
	logs, more, err := c.ListIncidentLogEntries(ctx, "Q1")
	if err != nil || len(logs) != 1 || more || logs[0].Type != "trigger_log_entry" {
		t.Fatalf("logs = %+v %v %v", logs, more, err)
	}
}

func TestSetIncidentStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/incidents/Q1" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if _, ok := r.Header["From"]; ok {
			t.Errorf("an API key sends no From, got %q", r.Header.Get("From"))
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

	inc, err := NewClient(srv.URL, "k", srv.Client()).SetIncidentStatus(t.Context(), "Q1", StatusAcknowledged)
	if err != nil || inc.Status != StatusAcknowledged || inc.IncidentNumber != 7 {
		t.Fatalf("inc = %+v, err = %v", inc, err)
	}
}

func TestReassignIncident(t *testing.T) {
	var bodies []string
	var from []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/incidents/Q1" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		from = append(from, r.Header.Get("From"))
		w.Write([]byte(`{"incident":{"id":"Q1","status":"triggered","assignments":[{"assignee":{"id":"U2","summary":"Olena"}}]}}`))
	}))
	defer srv.Close()

	u := NewUserClient(srv.URL, "user-at", "olena@example.com", srv.Client())
	inc, err := u.ReassignIncident(t.Context(), "Q1", Reassignment{UserIDs: []string{"U2", "U3"}})
	if err != nil || inc.Status != StatusTriggered || len(inc.Assignments) != 1 || inc.Assignments[0].Assignee.Summary != "Olena" {
		t.Fatalf("inc = %+v, err = %v", inc, err)
	}
	if _, err := NewClient(srv.URL, "k", srv.Client()).ReassignIncident(t.Context(), "Q1", Reassignment{PolicyID: "EP1"}); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`{"incident":{"assignments":[{"assignee":{"id":"U2","type":"user_reference"}},{"assignee":{"id":"U3","type":"user_reference"}}],"type":"incident_reference"}}`,
		`{"incident":{"escalation_policy":{"id":"EP1","type":"escalation_policy_reference"},"type":"incident_reference"}}`,
	}
	if !slices.Equal(bodies, want) || !slices.Equal(from, []string{"olena@example.com", ""}) {
		t.Errorf("bodies = %q, from = %q", bodies, from)
	}
}

func TestSnoozeIncident(t *testing.T) {
	var bodies, from []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/incidents/Q1/snooze" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		from = append(from, r.Header.Get("From"))
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"incident":{"id":"Q1","status":"acknowledged","pending_actions":[
			{"type":"escalate","at":"2026-11-26T12:00:00Z"},
			{"type":"unacknowledge","at":"2026-11-26T14:00:00Z"},
			{"type":"unacknowledge","at":"2026-11-26T13:30:00Z"}]}}`))
	}))
	defer srv.Close()

	u := NewUserClient(srv.URL, "user-at", "olena@example.com", srv.Client())
	inc, err := u.SnoozeIncident(t.Context(), "Q1", 4*time.Hour)
	if err != nil || inc.TriggersAgainAt() != time.Date(2026, 11, 26, 13, 30, 0, 0, time.UTC) {
		t.Fatalf("inc = %+v (again at %v), err = %v", inc, inc.TriggersAgainAt(), err)
	}
	if _, err := NewClient(srv.URL, "k", srv.Client()).SnoozeIncident(t.Context(), "Q1", MaxSnooze); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(bodies, []string{`{"duration":14400}`, `{"duration":604800}`}) || !slices.Equal(from, []string{"olena@example.com", ""}) {
		t.Errorf("bodies = %q, from = %q", bodies, from)
	}
	// Only an acknowledged incident goes back to triggered by itself.
	inc.Status = StatusTriggered
	if !inc.TriggersAgainAt().IsZero() {
		t.Error("triggered: no time")
	}
}

func TestUsers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.URL.Path != "/users":
			t.Errorf("unexpected %s", r.URL.Path)
		case q.Get("query") != "":
			if q.Get("query") != "ol" || q.Get("limit") != "25" || q.Has("team_ids[]") {
				t.Errorf("search query = %v", q)
			}
			w.Write([]byte(`{"users":[{"id":"U2","name":"Olena"}]}`))
		case q.Get("offset") == "0":
			if q["team_ids[]"][0] != "T1" || q["team_ids[]"][1] != "T2" {
				t.Errorf("team filter = %v", q["team_ids[]"])
			}
			w.Write([]byte(`{"users":[{"id":"U1","name":"Taras"}],"more":true}`))
		default:
			w.Write([]byte(`{"users":[{"id":"U2","name":"Olena"}],"more":false}`))
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "k", srv.Client())
	if users, err := c.ListUsers(t.Context(), []string{"T1", "T2"}); err != nil || len(users) != 2 || users[1].Name != "Olena" {
		t.Fatalf("users = %+v, %v", users, err)
	}
	if users, err := c.SearchUsers(t.Context(), "ol"); err != nil || len(users) != 1 || users[0].ID != "U2" {
		t.Fatalf("search = %+v, %v", users, err)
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
	if _, err := u.SetIncidentStatus(t.Context(), "Q1", StatusAcknowledged); err != nil {
		t.Fatal(err)
	}
	if err := u.CheckAccess(t.Context()); err != nil {
		t.Fatal(err)
	}
	k := NewClient(srv.URL, "api-key", srv.Client())
	if _, err := k.SetIncidentStatus(t.Context(), "Q1", StatusResolved); err != nil {
		t.Fatal(err)
	}
	wantAuth := []string{"Bearer user-at", "Bearer user-at", "Token token=api-key"}
	wantFrom := []string{"olena@example.com", "", ""}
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
	if StatusCode(err) != http.StatusUnauthorized {
		t.Errorf("want 401 APIError, got %v", err)
	}
	// Wrapped answers keep their status; other errors have none.
	if got := StatusCode(fmt.Errorf("load: %w", err)); got != http.StatusUnauthorized {
		t.Errorf("wrapped: %d", got)
	}
	if got := StatusCode(errors.New("dial tcp: refused")); got != 0 {
		t.Errorf("not PagerDuty: %d", got)
	}
}

func TestSchedulesAndOnCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/schedules":
			if q.Get("team_ids[]") != "T1" {
				t.Errorf("team filter = %q", q.Get("team_ids[]"))
			}
			w.Write([]byte(`{"schedules":[{"id":"S1","name":"Primary"},{"id":"S2","name":"Secondary"}],"more":false}`))
		case "/oncalls":
			if q.Get("schedule_ids[]") != "S1" || q.Get("since") != "2026-11-01T00:00:00Z" || q.Get("until") != "2026-12-01T00:00:00Z" {
				t.Errorf("oncalls query = %v", q)
			}
			w.Write([]byte(`{"oncalls":[{"user":{"id":"U1","summary":"Taras"},"schedule":{"id":"S1"},"escalation_level":1,
				"start":"2026-11-16T09:00:00Z","end":"2026-11-23T09:00:00Z"}],"more":false}`))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "k", srv.Client())

	s, err := c.ListSchedules(t.Context(), []string{"T1"})
	if err != nil || len(s) != 2 || s[0].Name != "Primary" {
		t.Fatalf("schedules = %+v, %v", s, err)
	}
	since := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	oc, err := c.ListOnCalls(t.Context(), []string{"S1"}, nil, since, since.AddDate(0, 1, 0))
	if err != nil || len(oc) != 1 || oc[0].User.Summary != "Taras" || oc[0].EscalationLevel != 1 || oc[0].End == nil {
		t.Fatalf("oncalls = %+v, %v", oc, err)
	}
}

func TestListEscalationPolicies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/escalation_policies" || r.URL.Query().Get("team_ids[]") != "T1" {
			t.Errorf("unexpected %s %v", r.URL.Path, r.URL.Query())
		}
		w.Write([]byte(`{"escalation_policies":[{"id":"EP1","name":"Ops","escalation_rules":[
			{"targets":[{"id":"S1","type":"schedule_reference","summary":"Primary","html_url":"https://x/schedules/S1"}]},
			{"targets":[{"id":"U1","type":"user_reference","summary":"Taras"}]}]}],"more":false}`))
	}))
	defer srv.Close()
	eps, err := NewClient(srv.URL, "k", srv.Client()).ListEscalationPolicies(t.Context(), []string{"T1"})
	if err != nil || len(eps) != 1 || len(eps[0].EscalationRules) != 2 || eps[0].EscalationRules[0].Targets[0].Type != "schedule_reference" {
		t.Fatalf("eps = %+v, %v", eps, err)
	}
}

func TestTeams(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/teams":
			w.Write([]byte(`{"teams":[{"id":"T1","name":"SRE"},{"id":"T2","name":"Payments"}],"more":false}`))
		case "/users/me":
			if r.URL.Query().Get("include[]") != "teams" {
				t.Errorf("include = %q", r.URL.Query().Get("include[]"))
			}
			w.Write([]byte(`{"user":{"id":"U1","email":"u1@example.com","teams":[{"id":"T1","summary":"SRE","name":"SRE"}]}}`))
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "k", srv.Client())
	if teams, err := c.ListTeams(t.Context()); err != nil || len(teams) != 2 || teams[1].Name != "Payments" {
		t.Fatalf("teams = %+v, %v", teams, err)
	}
	if me, err := c.Me(t.Context()); err != nil || me.ID != "U1" || me.Email != "u1@example.com" || len(me.Teams) != 1 || me.Teams[0].ID != "T1" {
		t.Fatalf("me = %+v, %v", me, err)
	}
}

func TestListIncidentsParallelPages(t *testing.T) {
	const total = 250
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		offset, _ := strconv.Atoi(q.Get("offset"))
		var incs []string
		for i := offset; i < min(offset+100, total); i++ {
			incs = append(incs, fmt.Sprintf(`{"id":"Q%03d"}`, i))
		}
		tot := "null"
		if q.Get("total") == "true" {
			tot = strconv.Itoa(total)
		}
		fmt.Fprintf(w, `{"incidents":[%s],"more":%v,"total":%s}`, strings.Join(incs, ","), offset+100 < total, tot)
	}))
	defer srv.Close()
	got, err := NewClient(srv.URL, "k", srv.Client()).ListIncidents(t.Context(), ListIncidentsOptions{})
	if err != nil || len(got) != total || got[0].ID != "Q000" || got[total-1].ID != "Q249" || calls.Load() != 3 {
		t.Fatalf("got %d incidents (%v), %d calls, err %v", len(got), got[:min(2, len(got))], calls.Load(), err)
	}
}

// ListResolvedIncidents reads from the last resolved incident back to since,
// a few pages at a time, and no further.
func TestListResolvedIncidents(t *testing.T) {
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	// One created every minute for two weeks and resolved ten minutes later,
	// except that every 100th stayed open for five days.
	all := make([]Incident, 0, 20000)
	for i := 10; i < cap(all)+10; i++ {
		inc := Incident{ID: "P" + strconv.Itoa(i), Status: StatusResolved, CreatedAt: base.Add(-time.Duration(i) * time.Minute)}
		at := inc.CreatedAt.Add(10 * time.Minute)
		if i%100 == 0 {
			at = inc.CreatedAt.Add(5 * 24 * time.Hour)
		}
		if at.After(base) {
			continue
		}
		inc.LastStatusChangeAt = at // the fallback for a missing resolved_at
		if i%3 != 0 {
			inc.ResolvedAt = &at
		}
		all = append(all, inc)
	}
	var calls, now, most atomic.Int32
	var fail atomic.Value
	fail.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		most.Store(max(most.Load(), now.Add(1)))
		defer now.Add(-1)
		q := r.URL.Query()
		since, err1 := time.Parse(time.RFC3339, q.Get("since"))
		until, err2 := time.Parse(time.RFC3339, q.Get("until"))
		// All of the history at once makes PagerDuty time out.
		if !slices.Equal(q["statuses[]"], []string{"resolved"}) || !slices.Equal(q["team_ids[]"], []string{"T1"}) || q.Get("limit") != "100" ||
			q.Has("date_range") || err1 != nil || err2 != nil || until.Sub(since) > 30*24*time.Hour {
			t.Errorf("unexpected query %s", r.URL.RawQuery)
		}
		if q.Get("since") == fail.Load() {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		offset, _ := strconv.Atoi(q.Get("offset"))
		if offset+100 > 10000 {
			t.Errorf("offset %d is past PagerDuty's limit", offset)
		}
		var in []Incident // the last created first
		for _, inc := range all {
			if !inc.CreatedAt.Before(since) && inc.CreatedAt.Before(until) {
				in = append(in, inc)
			}
		}
		if q.Get("sort_by") == "resolved_at:desc" {
			slices.SortStableFunc(in, func(a, b Incident) int { return b.ResolvedTime().Compare(a.ResolvedTime()) })
		} else if q.Get("sort_by") != "created_at:desc" {
			t.Errorf("sort_by %s", q.Get("sort_by"))
		}
		in = in[min(offset, len(in)):]
		json.NewEncoder(w).Encode(listIncidentsResponse{More: len(in) > 100, Incidents: in[:min(100, len(in))]})
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "secret", srv.Client())
	day := 24 * time.Hour
	ranges := func(back ...time.Duration) (out []TimeRange) { // "from … ago to … ago"
		for i := 0; i+1 < len(back); i++ {
			out = append(out, TimeRange{base.Add(-back[i+1]), base.Add(-back[i])})
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		since   time.Duration
		created []TimeRange
		more    bool
		most    int32 // calls
	}{
		{"created in the period", day, ranges(0, day), false, 1 + 3*parallelPages},
		{"created before it", day, ranges(day, 8*day, 15*day), false, 2},
		{"a few pages", 4 * time.Hour, ranges(0, 4*time.Hour), false, 3},
		{"both", 2 * day, ranges(0, 2*day, 9*day), false, 1 + 5*parallelPages + 1},
		{"over the limit", 14 * day, ranges(0, 14*day), true, 100},
	} {
		calls.Store(0)
		since := base.Add(-tc.since)
		got, more, err := c.ListResolvedIncidents(t.Context(), []string{"T1"}, since, tc.created)
		want := map[string]bool{}
		for _, inc := range all {
			for _, r := range tc.created {
				if !inc.CreatedAt.Before(r.Since) && inc.CreatedAt.Before(r.Until) && !inc.ResolvedTime().Before(since) {
					want[inc.ID] = true
				}
			}
		}
		n := len(want)
		if tc.more {
			n = 10000
		}
		if err != nil || more != tc.more || len(got) != n || n == 0 {
			t.Errorf("%s: %d incidents, more %v, err %v; want %d, %v", tc.name, len(got), more, err, n, tc.more)
		}
		for _, inc := range got {
			if !want[inc.ID] {
				t.Fatalf("%s: %s doesn't belong here, or is here twice", tc.name, inc.ID)
			}
			delete(want, inc.ID)
		}
		if calls.Load() > tc.most {
			t.Errorf("%s: %d calls, want at most %d", tc.name, calls.Load(), tc.most)
		}
	}
	if most.Load() > parallelPages {
		t.Errorf("%d requests at once", most.Load())
	}

	// One range fails: the others' incidents are there with the error.
	created := ranges(0, day, 2*day)
	fail.Store(created[1].Since.Format(time.RFC3339))
	if got, _, err := c.ListResolvedIncidents(t.Context(), []string{"T1"}, base.Add(-2*day), created); err == nil || len(got) == 0 {
		t.Errorf("half of it failed: %d incidents, err %v", len(got), err)
	}
}
