package board

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"pdboard/internal/pagerduty"
)

type fakePeople struct {
	users    []pagerduty.User
	policies []pagerduty.EscalationPolicy
	err      error
	mu       sync.Mutex
	teams    []string // team sets asked for users
	queries  []string
}

func (f *fakePeople) ListUsers(_ context.Context, teamIDs []string) ([]pagerduty.User, error) {
	f.mu.Lock()
	f.teams = append(f.teams, strings.Join(teamIDs, ","))
	f.mu.Unlock()
	return f.users, f.err
}

func (f *fakePeople) SearchUsers(_ context.Context, q string) ([]pagerduty.User, error) {
	f.mu.Lock()
	f.queries = append(f.queries, q)
	f.mu.Unlock()
	return []pagerduty.User{{ID: "U8", Name: "Found " + q, Email: "found@example.com"}}, f.err
}

func (f *fakePeople) ListEscalationPolicies(context.Context, []string) ([]pagerduty.EscalationPolicy, error) {
	return f.policies, f.err
}

// reassignFake reassigns A and B, finds C resolved and is refused D.
type reassignFake struct {
	mu  sync.Mutex
	got []string // "A>U1,U2" or "A>EP1"
}

func (f *reassignFake) Acknowledge(context.Context, string) error { return nil }
func (f *reassignFake) Resolve(context.Context, string) error     { return nil }
func (f *reassignFake) Reassign(_ context.Context, id string, to pagerduty.Reassignment) (pagerduty.Incident, error) {
	f.mu.Lock()
	f.got = append(f.got, id+">"+strings.Join(to.UserIDs, ",")+to.PolicyID)
	f.mu.Unlock()
	switch id {
	case "C":
		return pagerduty.Incident{}, ErrAlreadyResolved
	case "D":
		return pagerduty.Incident{}, &pagerduty.APIError{StatusCode: 403, Message: "Access Denied"}
	}
	var as []pagerduty.Assignment
	for _, u := range to.UserIDs {
		as = append(as, pagerduty.Assignment{Assignee: pagerduty.Reference{ID: u, Summary: "name " + u}})
	}
	return pagerduty.Incident{ID: id, Status: pagerduty.StatusTriggered, Assignments: as}, nil
}

func (f *reassignFake) Snooze(context.Context, string, time.Duration) (pagerduty.Incident, error) {
	return pagerduty.Incident{}, errors.New("not used")
}

func getJSON(t *testing.T, srv http.Handler, path string, out any) int {
	t.Helper()
	rec, body := do(srv, httptest.NewRequest(http.MethodGet, path, nil))
	if err := json.Unmarshal([]byte(body), out); err != nil {
		t.Fatalf("%s: %v: %s", path, err, body)
	}
	return rec.Code
}

func names(list []reassignOption) string {
	var out []string
	for _, o := range list {
		s := o.Name
		if o.Tag != "" {
			s += "(" + o.Tag + ")"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func TestReassignButtons(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	srv.Actions = &reassignFake{}
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(html, "reassign-btn") || strings.Contains(html, "reassign-pop-tpl") {
		t.Error("no Reassign without the people list")
	}
	srv.People = NewPeopleCache(&fakePeople{})
	_, html = do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, want := range []string{`class="act act-reassign reassign-btn"`, `bulk-reassign`, `id="reassign-pop-tpl"`} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	_, html = do(srv, httptest.NewRequest(http.MethodGet, "/?groups=rows", nil))
	if !strings.Contains(html, `data-assignees=""`) {
		t.Error("rows must carry their assignees' IDs")
	}
}

func TestReassignOptions(t *testing.T) {
	f := &fakeOnCall{
		schedules: []pagerduty.Schedule{{ID: "S1", Name: "Primary"}},
		oncalls: []pagerduty.OnCall{
			shift("U1", "Taras Shevchuk", "S1", 1, "2026-11-16T09:00:00Z", "2026-11-23T09:00:00Z"),
			shift("U3", "Iryna Bondar", "S1", 2, "2026-11-16T09:00:00Z", "2026-11-30T09:00:00Z"),
			shift("U1", "Taras Shevchuk", "S1", 2, "2026-11-16T09:00:00Z", "2026-11-23T09:00:00Z"),
			shift("U2", "Olena Kovalenko", "S1", 1, "2026-11-23T09:00:00Z", "2026-11-30T09:00:00Z"),
		},
	}
	people := &fakePeople{
		users:    []pagerduty.User{{ID: "U1", Name: "Taras Shevchuk"}, {ID: "U4", Name: "zed"}, {ID: "U5", Name: "Anna"}},
		policies: []pagerduty.EscalationPolicy{{ID: "EP2", Name: "Zeta"}, {ID: "EP1", Name: "Alpha"}},
	}
	srv, gs := newBoard(t, Snapshot{UpdatedAt: now}, &fakeFetcher{})
	srv.Actions = &reassignFake{}
	srv.OnCall = NewOnCallCache(f, nil)
	srv.People = NewPeopleCache(people)
	srv.Teams = NewTeamsCache(fakeTeams{mine: []pagerduty.Team{{ID: "T1", Name: "SRE"}}})
	srv.now = func() time.Time { return time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC) }

	var opts reassignOptions
	if code := getJSON(t, srv, "/reassign/options", &opts); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	// On call now once per person, lowest level first, then who is next;
	// the team list leaves out who is on call.
	if got := names(opts.OnCall); got != "Taras Shevchuk(L1) Iryna Bondar(L2) Olena Kovalenko(next)" {
		t.Errorf("on call = %s", got)
	}
	if got := names(opts.People); got != "Anna zed" || opts.PeopleLabel != "My teams" || people.teams[0] != "T1" {
		t.Errorf("people = %s, label %q, teams %q", got, opts.PeopleLabel, people.teams)
	}
	if got := names(opts.Policies); got != "Alpha Zeta" || opts.PeopleError != "" {
		t.Errorf("policies = %s, %q", got, opts.PeopleError)
	}

	// All teams; a sign-in without users.read.
	gs.teams = "all"
	srv.People = NewPeopleCache(&fakePeople{err: &pagerduty.APIError{StatusCode: 403}})
	opts = reassignOptions{}
	getJSON(t, srv, "/reassign/options", &opts)
	if opts.PeopleLabel != "People" || !strings.Contains(opts.PeopleError, "users.read") || len(opts.People) != 0 || opts.People == nil {
		t.Errorf("all teams, refused: %+v", opts)
	}

	// Search: every user, 2 characters at least.
	srv.People = NewPeopleCache(people)
	var found struct{ People []reassignOption }
	if code := getJSON(t, srv, "/reassign/search?query=+ol+", &found); code != http.StatusOK || names(found.People) != "Found ol" || people.queries[0] != "ol" {
		t.Errorf("search: %d %+v %q", code, found, people.queries)
	}
	var bad map[string]string
	if code := getJSON(t, srv, "/reassign/search?query=o", &bad); code != http.StatusBadRequest {
		t.Errorf("1 character: %d", code)
	}
}

func TestReassignEndpoint(t *testing.T) {
	srv, gs := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	fake := &reassignFake{}
	srv.Actions = fake
	srv.People = NewPeopleCache(&fakePeople{})

	post := func(form url.Values) (int, []reassignResult, string) {
		rec, body := do(srv, postForm("/incidents/reassign", form))
		var res struct{ Results []reassignResult }
		json.Unmarshal([]byte(body), &res)
		return rec.Code, res.Results, body
	}

	code, res, body := post(url.Values{"id": {"A", "C", "D"}, "user": {"U1", "U2", "U1"}})
	if code != http.StatusOK || len(res) != 3 {
		t.Fatalf("reassign: %d %s", code, body)
	}
	if res[0].Status != "triggered" || names(res[0].Assignees) != "name U1 name U2" || res[0].Hidden {
		t.Errorf("A = %+v", res[0])
	}
	if res[1].Status != "resolved" || res[1].Note != "already resolved" || res[2].Error == "" || !strings.Contains(res[2].Error, "Access Denied") {
		t.Errorf("C, D = %+v %+v", res[1], res[2])
	}
	slices.Sort(fake.got)
	if strings.Join(fake.got, " ") != "A>U1,U2 C>U1,U2 D>U1,U2" {
		t.Errorf("calls = %v (people once each)", fake.got)
	}

	// The "Assigned to" filter: an incident given to someone outside it leaves the view.
	gs.assignees = `[{"id":"U9","name":"Zed"}]`
	if _, res, _ = post(url.Values{"id": {"A"}, "user": {"U1"}}); !res[0].Hidden {
		t.Error("given to someone outside the filter: must be hidden")
	}
	gs.assignees = `[{"id":"U1","name":"name U1"}]`
	if _, res, _ = post(url.Values{"id": {"A"}, "user": {"U1"}}); res[0].Hidden {
		t.Error("given to someone in the filter: must stay")
	}

	// An escalation policy.
	fake.got = nil
	if code, _, body := post(url.Values{"id": {"B"}, "policy": {"EP1"}}); code != http.StatusOK || fake.got[0] != "B>EP1" {
		t.Errorf("policy: %d %s %v", code, body, fake.got)
	}

	tooMany := url.Values{"id": {"A"}}
	for i := range maxReassignUsers + 1 {
		tooMany.Add("user", "U"+strconv.Itoa(i))
	}
	for name, form := range map[string]url.Values{
		"nobody":       {"id": {"A"}},
		"both":         {"id": {"A"}, "user": {"U1"}, "policy": {"EP1"}},
		"no incidents": {"user": {"U1"}},
		"bad user":     {"id": {"A"}, "user": {"U1;drop"}},
		"bad policy":   {"id": {"A"}, "policy": {"../x"}},
		"bad incident": {"id": {"A B"}, "user": {"U1"}},
		"many people":  tooMany,
	} {
		if code, _, body := post(form); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
}
