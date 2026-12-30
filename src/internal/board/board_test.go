package board

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"pdboard/internal/groups"
	"pdboard/internal/pagerduty"
)

type fakeSource struct {
	snap      Snapshot
	refreshes *int
}

func (f fakeSource) Snapshot() Snapshot                     { return f.snap }
func (f fakeSource) Interval() time.Duration                { return 30 * time.Second }
func (f fakeSource) Want(context.Context, string, []string) {}
func (f fakeSource) RefreshNow(context.Context, time.Duration) {
	if f.refreshes != nil {
		*f.refreshes++
	}
}

var now = time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)

func sample() []pagerduty.Incident {
	user := func(name string) []pagerduty.Assignment {
		return []pagerduty.Assignment{{Assignee: pagerduty.Reference{Summary: name, HTMLURL: "https://x.pagerduty.com/users/" + name}}}
	}
	return []pagerduty.Incident{
		{ID: "A", IncidentNumber: 1, Title: "DB down", Status: "triggered", Urgency: "high", CreatedAt: now.Add(-5 * time.Minute), Assignments: user("alice")},
		{ID: "B", IncidentNumber: 2, Title: "Disk 80%", Status: "acknowledged", Urgency: "low", CreatedAt: now.Add(-3 * time.Hour), Assignments: user("Bob")},
		{ID: "C", IncidentNumber: 3, Title: "API 5xx", Status: "acknowledged", Urgency: "high", CreatedAt: now.Add(-50 * time.Hour)},
		{ID: "D", IncidentNumber: 4, Title: "Cert expiry", Status: "triggered", Urgency: "low", CreatedAt: now.Add(-time.Hour), Assignments: user("carol")},
	}
}

func titles(d pageData) string {
	var out []string
	for _, r := range d.Rows {
		out = append(out, r.Title)
	}
	return strings.Join(out, "|")
}

func page(snap Snapshot, query string) pageData {
	q, _ := url.ParseQuery(query)
	return buildPage(snap, nil, q, assigneeFilter{}, 30*time.Second, time.UTC, now)
}

func TestBuildPageTabs(t *testing.T) {
	snap := Snapshot{Incidents: sample(), UpdatedAt: now}
	cases := map[string]string{
		"":                 "DB down|Cert expiry|Disk 80%|API 5xx",
		"tab=all":          "DB down|Cert expiry|Disk 80%|API 5xx",
		"tab=acknowledged": "Disk 80%|API 5xx",
		"tab=high":         "DB down",     // API 5xx is acknowledged: Acknowledged only
		"tab=low":          "Cert expiry", // Disk 80% is acknowledged: Acknowledged only
		"tab=bogus":        "DB down|Cert expiry|Disk 80%|API 5xx",
	}
	for q, want := range cases {
		if got := titles(page(snap, q)); got != want {
			t.Errorf("%q: got %v, want %v", q, got, want)
		}
	}
}

func TestSorting(t *testing.T) {
	snap := Snapshot{Incidents: sample(), UpdatedAt: now}
	cases := map[string]string{
		"sort=urgency&dir=desc":         "DB down|API 5xx|Cert expiry|Disk 80%",
		"sort=urgency&dir=asc":          "Cert expiry|Disk 80%|DB down|API 5xx",
		"sort=created&dir=asc":          "API 5xx|Disk 80%|Cert expiry|DB down",
		"sort=created&dir=desc":         "DB down|Cert expiry|Disk 80%|API 5xx",
		"sort=assignee&dir=asc":         "DB down|Disk 80%|Cert expiry|API 5xx", // case-insensitive, unassigned last
		"sort=assignee&dir=desc":        "Cert expiry|Disk 80%|DB down|API 5xx",
		"sort=urgency":                  "DB down|API 5xx|Cert expiry|Disk 80%", // default dir: high first
		"sort=nope&dir=asc":             "API 5xx|Disk 80%|Cert expiry|DB down", // falls back to created
		"tab=high&sort=created&dir=asc": "DB down",
	}
	for q, want := range cases {
		if got := titles(page(snap, q)); got != want {
			t.Errorf("%q: got %s, want %s", q, got, want)
		}
	}
}

func TestSortLinks(t *testing.T) {
	d := page(Snapshot{UpdatedAt: now}, "tab=high&sort=urgency&dir=desc")
	links := map[string]headerView{}
	for _, h := range d.Headers {
		links[h.Label] = h
	}
	if h := links["Urgency"]; h.URL != "/?dir=asc&sort=urgency&tab=high" || h.Indicator != "▼" || h.AriaSort != "descending" {
		t.Errorf("urgency header %+v", h)
	}
	if h := links["Created"]; h.URL != "/?tab=high" || h.Indicator != "" {
		t.Errorf("created header %+v", h)
	}
	if h := links["Assigned to"]; h.URL != "/?dir=asc&sort=assignee&tab=high" {
		t.Errorf("assignee header %+v", h)
	}
	if links["Title"].URL != "" {
		t.Error("title must not be sortable")
	}
	for _, tv := range d.Tabs {
		if tv.Key == "all" && tv.URL != "/?dir=desc&sort=urgency" {
			t.Errorf("all tab must keep sort: %s", tv.URL)
		}
	}
	if d.Self != "/?dir=desc&sort=urgency&tab=high" {
		t.Errorf("self = %s", d.Self)
	}
}

func TestHumanAge(t *testing.T) {
	for d, want := range map[time.Duration]string{
		10 * time.Second:            "just now",
		5 * time.Minute:             "5m ago",
		3*time.Hour + 7*time.Minute: "3h 7m ago",
		50 * time.Hour:              "2d 2h ago",
	} {
		if got := humanAge(d); got != want {
			t.Errorf("humanAge(%v) = %q, want %q", d, got, want)
		}
	}
}

// memGroups keeps one user's groups in memory, in creation order.
type memGroups struct{ items []groups.Group }

func (m *memGroups) All() ([]groups.Group, error) { return slices.Clone(m.items), nil }

func (m *memGroups) Add(name, pattern string) (groups.Group, error) {
	name, pattern, err := groups.Validate(name, pattern)
	if err != nil {
		return groups.Group{}, err
	}
	g, err := groups.Restore(groups.NewID(), name, pattern, time.Now().UTC())
	if err == nil {
		m.items = append(m.items, g)
	}
	return g, err
}

func (m *memGroups) Update(id, name, pattern string) (groups.Group, error) {
	name, pattern, err := groups.Validate(name, pattern)
	if err != nil {
		return groups.Group{}, err
	}
	i := slices.IndexFunc(m.items, func(g groups.Group) bool { return g.ID == id })
	if i < 0 {
		return groups.Group{}, groups.ErrNotFound
	}
	g, err := groups.Restore(id, name, pattern, m.items[i].CreatedAt)
	if err == nil {
		m.items[i] = g
	}
	return g, err
}

func (m *memGroups) Remove(id string) error {
	m.items = slices.DeleteFunc(m.items, func(g groups.Group) bool { return g.ID == id })
	return nil
}

// testSettings is one user's settings kept in memory.
type testSettings struct {
	*memGroups
	mode  string
	tz    string
	size  int
	sched string
	teams string

	assignees string
	tabOrder  []string
}

func newTestSettings() *testSettings { return &testSettings{memGroups: &memGroups{}, mode: modeTabs} }

func (s *testSettings) GroupMode() (string, error) { return s.mode, nil }
func (s *testSettings) TimeZone() (string, error)  { return s.tz, nil }
func (s *testSettings) SetTimeZone(tz string) error {
	if _, ok := loadZone(tz); tz != "" && !ok {
		return errors.New("unknown time zone")
	}
	s.tz = tz
	return nil
}
func (s *testSettings) SetGroupMode(m string) error { s.mode = m; return nil }
func (s *testSettings) PageSize() (int, error) {
	if s.size == 0 {
		return defaultPageSize, nil
	}
	return s.size, nil
}
func (s *testSettings) SetPageSize(n int) error           { s.size = n; return nil }
func (s *testSettings) OnCallSchedule() (string, error)   { return s.sched, nil }
func (s *testSettings) SetOnCallSchedule(id string) error { s.sched = id; return nil }
func (s *testSettings) Teams() (string, error)            { return s.teams, nil }
func (s *testSettings) SetTeams(v string) error           { s.teams = v; return nil }
func (s *testSettings) Assignees() (string, error)        { return s.assignees, nil }
func (s *testSettings) SetAssignees(v string) error       { s.assignees = v; return nil }
func (s *testSettings) TabOrder() ([]string, error)       { return s.tabOrder, nil }
func (s *testSettings) SetTabOrder(keys []string) error   { s.tabOrder = keys; return nil }
func (s *testSettings) list() []groups.Group              { gl, _ := s.All(); return gl }
func settingsOf(srv *Server) *testSettings                { return srv.Settings(nil).(*testSettings) }

func newBoard(t *testing.T, snap Snapshot, f DetailsFetcher) (*Server, *testSettings) {
	t.Helper()
	gstore := newTestSettings()
	kyiv, _ := time.LoadLocation("Europe/Kyiv")
	srv, err := NewServer(Deps{
		Snapshots: fakeSource{snap: snap},
		Details:   NewDetailsCache(f, time.Minute),
		Settings:  func(*http.Request) Settings { return gstore },
		Location:  kyiv,
		Log:       slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.now = func() time.Time { return now }
	return srv, gstore
}

func do(h http.Handler, r *http.Request) (*httptest.ResponseRecorder, string) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	b, _ := io.ReadAll(rec.Body)
	return rec, string(b)
}

func TestIndexRenders(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})

	rec, html := do(srv, httptest.NewRequest(http.MethodGet, "/?tab=acknowledged", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	for _, want := range []string{
		"Disk 80%", "urgency-low", "Bob", "2026-11-19 11:00", "3h 0m ago", `class="tab tab-acknowledged active"`,
		`data-incident="B"`, `aria-sort="descending"`, `data-tab="acknowledged"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("body missing %q", want)
		}
	}
	if strings.Contains(html, "DB down") {
		t.Error("acknowledged tab must not show triggered incidents")
	}
	if !strings.Contains(html, `class="act act-group group-btn"`) || strings.Contains(html, "excludes") {
		t.Error("acknowledged tab must have Group buttons and no Exclude")
	}
	// No Acker configured: no Acknowledge button, but already-acked incidents show Acked.
	if strings.Contains(html, "/acknowledge") || !strings.Contains(html, `class="acked"`) {
		t.Error("without actions only the Acked state may be shown")
	}

}

func postForm(path string, form url.Values) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

type fakeActions struct {
	ids []string // "ack:A", "resolve:B"
	err error
}

func (f *fakeActions) Acknowledge(_ context.Context, id string) error {
	f.ids = append(f.ids, "ack:"+id)
	return f.err
}

func (f *fakeActions) Resolve(_ context.Context, id string) error {
	f.ids = append(f.ids, "resolve:"+id)
	return f.err
}

func (f *fakeActions) Reassign(_ context.Context, id string, _ pagerduty.Reassignment) (pagerduty.Incident, error) {
	f.ids = append(f.ids, "reassign:"+id)
	return pagerduty.Incident{ID: id}, f.err
}

func (f *fakeActions) Snooze(_ context.Context, id string, _ time.Duration) (pagerduty.Incident, error) {
	f.ids = append(f.ids, "snooze:"+id)
	return pagerduty.Incident{ID: id}, f.err
}

func TestAcknowledge(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	acker := &fakeActions{}
	srv.Actions = acker

	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(html, `action="/incidents/A/acknowledge"`) || strings.Contains(html, `action="/incidents/B/acknowledge"`) {
		t.Error("Acknowledge must be shown for triggered (A) and not for acknowledged (B) incidents")
	}

	r := postForm("/incidents/A/acknowledge", nil)
	r.Header.Set("Accept", "application/json")
	rec, body := do(srv, r)
	if rec.Code != http.StatusOK || !strings.Contains(body, `"acknowledged"`) || len(acker.ids) != 1 || acker.ids[0] != "ack:A" {
		t.Fatalf("json ack: %d %s %v", rec.Code, body, acker.ids)
	}

	rec, _ = do(srv, postForm("/incidents/D/acknowledge", url.Values{"back": {"/?tab=high"}}))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?tab=high" {
		t.Fatalf("form ack: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	acker.err = ErrAlreadyResolved
	r = postForm("/incidents/C/acknowledge", nil)
	r.Header.Set("Accept", "application/json")
	if rec, body := do(srv, r); rec.Code != http.StatusConflict || !strings.Contains(body, "already resolved") {
		t.Fatalf("resolved ack: %d %s", rec.Code, body)
	}

	acker.err = &pagerduty.APIError{StatusCode: 400, Message: "Incident Already Resolved"}
	r = postForm("/incidents/C/acknowledge", nil)
	r.Header.Set("Accept", "application/json")
	rec, body = do(srv, r)
	if rec.Code != http.StatusBadRequest || !strings.Contains(body, "Incident Already Resolved") {
		t.Fatalf("error ack: %d %s", rec.Code, body)
	}

	srv.Actions = nil
	if rec, _ := do(srv, postForm("/incidents/A/acknowledge", nil)); rec.Code != http.StatusNotImplemented {
		t.Errorf("disabled ack: %d", rec.Code)
	}
}

func TestResolveEndpoint(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	actions := &fakeActions{}
	srv.Actions = actions

	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, id := range []string{"A", "B", "C", "D"} { // triggered and acknowledged alike
		if !strings.Contains(html, `action="/incidents/`+id+`/resolve"`) {
			t.Errorf("Resolve button missing for %s", id)
		}
	}

	r := postForm("/incidents/B/resolve", nil)
	r.Header.Set("Accept", "application/json")
	rec, body := do(srv, r)
	if rec.Code != http.StatusOK || !strings.Contains(body, `"resolved"`) || actions.ids[0] != "resolve:B" {
		t.Fatalf("json resolve: %d %s %v", rec.Code, body, actions.ids)
	}

	actions.err = &pagerduty.APIError{StatusCode: 403, Message: "Access Denied"}
	r = postForm("/incidents/B/resolve", nil)
	r.Header.Set("Accept", "application/json")
	if rec, body := do(srv, r); rec.Code != http.StatusForbidden || !strings.Contains(body, "Couldn't resolve: ") {
		t.Errorf("error resolve: %d %s", rec.Code, body)
	}

	srv.Actions = nil
	_, html = do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(html, "/resolve") {
		t.Error("no Resolve button without actions")
	}
}

func TestRefreshEndpoint(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	var n int
	srv.Snapshots = fakeSource{snap: Snapshot{UpdatedAt: now}, refreshes: &n}

	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/?tab=low", nil))
	if !strings.Contains(html, `action="/refresh"`) {
		t.Error("page must have a Refresh button")
	}

	rec, _ := do(srv, postForm("/refresh", url.Values{"back": {"/?tab=low"}}))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?tab=low" || n != 1 {
		t.Fatalf("form refresh: %d %s calls=%d", rec.Code, rec.Header().Get("Location"), n)
	}

	r := postForm("/refresh", nil)
	r.Header.Set("Accept", "application/json")
	rec, body := do(srv, r)
	if rec.Code != http.StatusOK || !strings.Contains(body, "updated_at") || n != 2 {
		t.Fatalf("json refresh: %d %s calls=%d", rec.Code, body, n)
	}

	r = postForm("/refresh", nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if rec, _ := do(srv, r); rec.Code != http.StatusForbidden || n != 2 {
		t.Errorf("cross-site refresh: %d calls=%d", rec.Code, n)
	}
}

func tabCounts(d pageData) map[string]int {
	m := map[string]int{}
	for _, tv := range d.Tabs {
		m[tv.Key] = tv.Count
	}
	return m
}

func TestGroupTabs(t *testing.T) {
	gs := newTestSettings()
	disk, _ := gs.Add("Disk", "disk *")
	cloud, _ := gs.Add("Cloud", "*5xx*|*cert*")
	broad, _ := gs.Add("Anything D", "d*") // later group: "DB down" lands here, "Disk 80%" stays in Disk
	empty, _ := gs.Add("Empty", "nothing matches this *")
	gl := gs.list()
	snap := Snapshot{Incidents: sample(), UpdatedAt: now}

	q := func(tab string) url.Values { return url.Values{"tab": {tab}} }
	d := buildPage(snap, gl, q("all"), assigneeFilter{}, 30*time.Second, time.UTC, now)
	if got := titles(d); got != "" {
		t.Errorf("all: %q", got)
	}
	var keys []string
	for _, tv := range d.Tabs {
		keys = append(keys, tv.Key)
	}
	// "Empty" has no incidents, so no tab.
	wantKeys := "all|acknowledged|high|low|g-" + disk.ID + "|g-" + cloud.ID + "|g-" + broad.ID
	if strings.Join(keys, "|") != wantKeys {
		t.Errorf("tab order %v", keys)
	}
	// While it is the open tab it stays, so it can be edited or deleted.
	d = buildPage(snap, gl, q("g-"+empty.ID), assigneeFilter{}, 30*time.Second, time.UTC, now)
	if c := tabCounts(d); d.ActiveTab != "g-"+empty.ID || len(d.Tabs) != 8 || c["g-"+empty.ID] != 0 || titles(d) != "" {
		t.Errorf("open empty group tab: active %s, %d tabs, counts %v", d.ActiveTab, len(d.Tabs), c)
	}
	// An incident that lands in it brings the tab back.
	more := Snapshot{Incidents: append(sample(), pagerduty.Incident{ID: "PNEW", Title: "nothing matches this one", Status: pagerduty.StatusTriggered, Urgency: pagerduty.UrgencyLow, CreatedAt: now}), UpdatedAt: now}
	if c := tabCounts(buildPage(more, gl, q("all"), assigneeFilter{}, 30*time.Second, time.UTC, now)); c["g-"+empty.ID] != 1 {
		t.Errorf("a group with an incident again must have its tab: %v", c)
	}
	d = buildPage(snap, gl, q("all"), assigneeFilter{}, 30*time.Second, time.UTC, now)
	c := tabCounts(d)
	if c["all"] != 0 || c["acknowledged"] != 2 || c["high"] != 1 || c["low"] != 1 || c["g-"+disk.ID] != 1 || c["g-"+cloud.ID] != 2 || c["g-"+broad.ID] != 1 {
		t.Errorf("counts %v", c)
	}
	// Red group counters for any high incident: "DB down" (open) in Anything D,
	// "API 5xx" (acknowledged) in Cloud; Disk has none.
	for _, tv := range d.Tabs {
		if want := map[string]int{"g-" + broad.ID: 1, "g-" + cloud.ID: 1}[tv.Key]; tv.HighN != want {
			t.Errorf("%s: HighN %d, want %d", tv.Key, tv.HighN, want)
		}
	}

	// High also lists grouped open high incidents, without the Group button.
	d = buildPage(snap, gl, q("high"), assigneeFilter{}, 30*time.Second, time.UTC, now)
	if got := titles(d); got != "DB down" || d.Rows[0].Group != "g-"+broad.ID || d.Rows[0].GroupPattern != "" {
		t.Errorf("high tab: %s group=%q pattern=%q", got, d.Rows[0].Group, d.Rows[0].GroupPattern)
	}

	// Its group is shown instead, linking to the group's tab.
	if r := d.Rows[0]; r.InGroup != "Anything D" || r.InGroupURL != "/?tab=g-"+broad.ID {
		t.Errorf("high tab: in group %q, url %q", r.InGroup, r.InGroupURL)
	}

	// Low lists every open low incident, grouped ones too ("Cert expiry" in
	// Cloud); acknowledged "Disk 80%" is not among them.
	lows := Snapshot{Incidents: append(sample(), pagerduty.Incident{ID: "E", Title: "Queue lag", Status: pagerduty.StatusTriggered, Urgency: pagerduty.UrgencyLow, CreatedAt: now}), UpdatedAt: now}
	d = buildPage(lows, gl, q("low"), assigneeFilter{}, 30*time.Second, time.UTC, now)
	if c := tabCounts(d); c["low"] != 2 || titles(d) != "Queue lag|Cert expiry" || d.Total != 2 {
		t.Errorf("low tab: count %d, rows %q (total %d)", c["low"], titles(d), d.Total)
	}
	for _, r := range d.Rows { // Group is offered only for the one without a group
		if ungrouped := r.Title == "Queue lag"; (r.GroupPattern != "") != ungrouped || (r.InGroup == "") != ungrouped {
			t.Errorf("low tab: %s has group pattern %q, in group %q", r.Title, r.GroupPattern, r.InGroup)
		}
	}

	// Acknowledged lists grouped incidents too.
	d = buildPage(snap, gl, q("acknowledged"), assigneeFilter{}, 30*time.Second, time.UTC, now)
	if got := titles(d); got != "Disk 80%|API 5xx" || d.Rows[0].Group != "g-"+disk.ID || d.Rows[1].Group != "g-"+cloud.ID {
		t.Errorf("acknowledged tab: %s", got)
	}

	d = buildPage(snap, gl, q("g-"+cloud.ID), assigneeFilter{}, 30*time.Second, time.UTC, now)
	if got := titles(d); got != "Cert expiry|API 5xx" || d.ShowGroup || d.Rows[0].Group != "g-"+cloud.ID || d.Rows[0].InGroup != "" {
		t.Errorf("cloud tab: %s showGroup=%v group=%s in group %q", got, d.ShowGroup, d.Rows[0].Group, d.Rows[0].InGroup)
	}

	// Without groups the regular tab offers the Group button with a suggestion.
	d = buildPage(snap, nil, q("all"), assigneeFilter{}, 30*time.Second, time.UTC, now)
	if !d.ShowGroup || d.Rows[3].GroupPattern != "API *" {
		t.Errorf("regular tab must offer Group with a suggestion: %+v", d.Rows[3])
	}
}

// Every tab's counter is the number of incidents the tab lists.
func TestTabCountIsItsList(t *testing.T) {
	gs := newTestSettings()
	gs.Add("Disk", "disk *")
	gs.Add("Cloud", "*5xx*|*cert*")
	snap := Snapshot{Incidents: append(sample(), pagerduty.Incident{ID: "E", Title: "Queue lag", Status: pagerduty.StatusTriggered, Urgency: pagerduty.UrgencyLow, CreatedAt: now}), UpdatedAt: now}
	for _, mode := range []string{modeTabs, modeRows} {
		page := func(tab string) pageData {
			return buildPage(snap, gs.list(), url.Values{"tab": {tab}, "groups": {mode}}, assigneeFilter{}, 30*time.Second, time.UTC, now)
		}
		for _, tv := range page("all").Tabs {
			if n := len(page(tv.Key).Rows); n != tv.Count {
				t.Errorf("%s mode, %s: counter %d, %d rows", mode, tv.Label, tv.Count, n)
			}
		}
	}
}

// The first tab is "All" while it lists every incident, "Ungrouped" while
// groups have tabs of their own.
func TestFirstTabLabel(t *testing.T) {
	gs := newTestSettings()
	gs.Add("Disk", "disk *")
	snap := Snapshot{Incidents: sample(), UpdatedAt: now}
	for _, c := range []struct {
		name, mode, want string
		gl               []groups.Group
	}{
		{"no groups", modeTabs, "All", nil},
		{"Tabs mode", modeTabs, "Ungrouped", gs.list()},
		{"Rows mode", modeRows, "All", gs.list()},
	} {
		d := buildPage(snap, c.gl, url.Values{"groups": {c.mode}}, assigneeFilter{}, 30*time.Second, time.UTC, now)
		if d.Tabs[0].Key != "all" || d.Tabs[0].Label != c.want || d.ActiveLabel != c.want {
			t.Errorf("%s: tab %q, title %q, want %q", c.name, d.Tabs[0].Label, d.ActiveLabel, c.want)
		}
	}
}

// The header shows how many incidents are open in all tabs together only
// while no tab lists them all; it follows the "Assigned to" filter like the
// tab counters.
func TestOpenTotal(t *testing.T) {
	gs := newTestSettings()
	gs.Add("Disk", "disk *")
	snap := Snapshot{Incidents: sample(), UpdatedAt: now}
	unassigned := assigneeFilter{picks: []assigneePick{{ID: pickNone}}} // "API 5xx" only
	for _, c := range []struct {
		name, mode string
		snap       Snapshot
		gl         []groups.Group
		af         assigneeFilter
		show       bool
		want       int
	}{
		{"no groups", modeTabs, snap, nil, assigneeFilter{}, false, len(snap.Incidents)},
		{"Tabs mode", modeTabs, snap, gs.list(), assigneeFilter{}, true, len(snap.Incidents)},
		{"Rows mode", modeRows, snap, gs.list(), assigneeFilter{}, false, len(snap.Incidents)},
		{"filter", modeTabs, snap, gs.list(), unassigned, true, 1},
		{"loading", modeTabs, Snapshot{}, gs.list(), assigneeFilter{}, false, 0},
	} {
		for _, tab := range []string{"all", "high"} { // the same on every tab
			d := buildPage(c.snap, c.gl, url.Values{"groups": {c.mode}, "tab": {tab}}, c.af, 30*time.Second, time.UTC, now)
			if d.ShowInAll != c.show || d.InAll != c.want {
				t.Errorf("%s, %s: shown %v, %d open; want %v, %d", c.name, tab, d.ShowInAll, d.InAll, c.show, c.want)
			}
		}
	}
}

func TestGroupEndpoints(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})

	_, body := do(srv, httptest.NewRequest(http.MethodGet, "/groups/preview?pattern="+url.QueryEscape("d*"), nil))
	if !strings.Contains(body, `"count":2`) {
		t.Errorf("preview d*: %s", body)
	}
	_, body = do(srv, httptest.NewRequest(http.MethodGet, "/groups/preview?pattern="+url.QueryEscape("*db*|*api*"), nil))
	if !strings.Contains(body, `"count":2`) {
		t.Errorf("preview *db*|*api*: %s", body)
	}
	_, body = do(srv, httptest.NewRequest(http.MethodGet, "/groups/preview?pattern=*", nil))
	if !strings.Contains(body, "too broad") {
		t.Errorf("preview *: %s", body)
	}

	r := postForm("/groups", url.Values{"name": {"Disk"}, "pattern": {"Disk *"}, "back": {"/?sort=urgency&dir=asc"}})
	r.Header.Set("Accept", "application/json")
	rec, body := do(srv, r)
	gl := settingsOf(srv).list()
	var created struct{ URL string }
	json.Unmarshal([]byte(body), &created)
	if rec.Code != http.StatusOK || len(gl) != 1 || created.URL != "/?dir=asc&sort=urgency&tab=g-"+gl[0].ID {
		t.Fatalf("create: %d %s %+v", rec.Code, body, gl)
	}
	id := gl[0].ID

	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, want := range []string{`href="/?tab=g-` + id + `"`, `action="/groups/` + id + `/delete"`, `class="act act-group group-btn"`, `id="group-pop-tpl"`, "| = or"} {
		if !strings.Contains(html, want) {
			t.Errorf("index missing %q", want)
		}
	}
	if strings.Contains(html, "Disk 80%") {
		t.Error("grouped incident must leave the first (Ungrouped) tab")
	}
	// Acknowledged lists it with its group's name in place of the Group button.
	_, html = do(srv, httptest.NewRequest(http.MethodGet, "/?tab=acknowledged", nil))
	if want := `<a class="act act-ingroup" href="/?tab=g-` + id + `" title="Open group Disk">`; !strings.Contains(html, "Disk 80%") || !strings.Contains(html, want) {
		t.Errorf("acknowledged tab must list the grouped incident with its group: missing %q", want)
	}

	r = postForm("/groups", url.Values{"name": {"x"}, "pattern": {"*"}})
	r.Header.Set("Accept", "application/json")
	if rec, body := do(srv, r); rec.Code != http.StatusBadRequest || !strings.Contains(body, "too broad") {
		t.Errorf("bad create: %d %s", rec.Code, body)
	}

	rec, _ = do(srv, postForm("/groups/"+id+"/delete", url.Values{"back": {"/?tab=g-" + id + "&sort=urgency&dir=asc"}}))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/?dir=asc&sort=urgency" || len(settingsOf(srv).list()) != 0 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if rec, _ := do(srv, postForm("/groups/nope/delete", nil)); rec.Code != http.StatusBadRequest {
		t.Errorf("bad id delete: %d", rec.Code)
	}

	// Cross-site posts are rejected.
	r = postForm("/groups", url.Values{"name": {"x"}, "pattern": {"x*"}})
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if rec, _ := do(srv, r); rec.Code != http.StatusForbidden || len(settingsOf(srv).list()) != 0 {
		t.Errorf("cross-site create: %d", rec.Code)
	}
}

func TestGroupEdit(t *testing.T) {
	srv, gs := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	disk, _ := gs.Add("Disk", "Disk *")

	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(html, `class="tab-x group-edit" aria-haspopup="dialog" aria-expanded="false" data-id="`+disk.ID+`" data-name="Disk" data-pattern="Disk *"`) {
		t.Error("group tab must have an edit button with its name and pattern")
	}

	// Editing the only group: "*db*|*disk*" would collect DB down and Disk 80%.
	_, body := do(srv, httptest.NewRequest(http.MethodGet, "/groups/preview?group="+disk.ID+"&pattern="+url.QueryEscape("*db*|*disk*"), nil))
	if !strings.Contains(body, `"count":2`) {
		t.Errorf("edit preview: %s", body)
	}

	r := postForm("/groups/"+disk.ID, url.Values{"name": {"Storage"}, "pattern": {"*db*|*disk*"}, "back": {"/?sort=urgency&dir=asc"}})
	r.Header.Set("Accept", "application/json")
	rec, body := do(srv, r)
	var res struct{ URL string }
	json.Unmarshal([]byte(body), &res)
	if rec.Code != http.StatusOK || res.URL != "/?dir=asc&sort=urgency&tab=g-"+disk.ID {
		t.Fatalf("update: %d %s", rec.Code, body)
	}
	if g := gs.list()[0]; g.Name != "Storage" || g.Pattern != "*db*|*disk*" {
		t.Fatalf("not updated: %+v", g)
	}
	_, html = do(srv, httptest.NewRequest(http.MethodGet, "/?tab=g-"+disk.ID, nil))
	if !strings.Contains(html, "DB down") || !strings.Contains(html, "Disk 80%") || !strings.Contains(html, `Storage <span class="count has-high" data-high="1">2`) {
		t.Error("edited group tab must show its new name and incidents")
	}

	r = postForm("/groups/deadbeef", url.Values{"name": {"x"}, "pattern": {"x*"}})
	r.Header.Set("Accept", "application/json")
	if rec, _ := do(srv, r); rec.Code != http.StatusNotFound {
		t.Errorf("unknown group: %d", rec.Code)
	}
	r = postForm("/groups/"+disk.ID, url.Values{"name": {""}, "pattern": {"x*"}})
	r.Header.Set("Accept", "application/json")
	if rec, body := do(srv, r); rec.Code != http.StatusBadRequest || !strings.Contains(body, "name is empty") {
		t.Errorf("empty name: %d %s", rec.Code, body)
	}
}

type bulkFakeActions struct {
	mu    sync.Mutex
	calls []string
}

func (f *bulkFakeActions) Acknowledge(_ context.Context, id string) error {
	f.mu.Lock()
	f.calls = append(f.calls, "ack:"+id)
	f.mu.Unlock()
	switch id {
	case "C":
		return ErrAlreadyResolved
	case "D":
		return &pagerduty.APIError{StatusCode: 403, Message: "Access Denied"}
	}
	return nil
}

func (f *bulkFakeActions) Resolve(_ context.Context, id string) error {
	f.mu.Lock()
	f.calls = append(f.calls, "resolve:"+id)
	f.mu.Unlock()
	return nil
}

func (f *bulkFakeActions) Reassign(context.Context, string, pagerduty.Reassignment) (pagerduty.Incident, error) {
	return pagerduty.Incident{}, errors.New("not used")
}

func (f *bulkFakeActions) Snooze(context.Context, string, time.Duration) (pagerduty.Incident, error) {
	return pagerduty.Incident{}, errors.New("not used")
}

func TestBulk(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	actions := &bulkFakeActions{}
	srv.Actions = actions

	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, want := range []string{`class="bulk-bar" hidden`, `class="select-all" autocomplete="off"`, `class="row-select" autocomplete="off" aria-label="Select #1 DB down"`, `data-action="acknowledge"`, `data-action="resolve"`} {
		if !strings.Contains(html, want) {
			t.Errorf("index missing %q", want)
		}
	}

	post := func(form url.Values) (int, []bulkResult, string) {
		r := postForm("/incidents/bulk", form)
		r.Header.Set("Accept", "application/json")
		rec, body := do(srv, r)
		var res struct{ Results []bulkResult }
		json.Unmarshal([]byte(body), &res)
		return rec.Code, res.Results, body
	}

	code, res, body := post(url.Values{"action": {"acknowledge"}, "id": {"A", "C", "D"}})
	if code != http.StatusOK || len(res) != 3 {
		t.Fatalf("bulk ack: %d %s", code, body)
	}
	if res[0] != (bulkResult{ID: "A", Status: "acknowledged"}) ||
		res[1] != (bulkResult{ID: "C", Status: "resolved", Note: "already resolved"}) ||
		res[2].ID != "D" || res[2].Status != "" || !strings.Contains(res[2].Error, "Access Denied") {
		t.Errorf("bulk ack results: %+v", res)
	}

	code, res, _ = post(url.Values{"action": {"resolve"}, "id": {"A", "B"}})
	if code != http.StatusOK || res[0].Status != "resolved" || res[1].Status != "resolved" {
		t.Errorf("bulk resolve: %d %+v", code, res)
	}

	for name, form := range map[string]url.Values{
		"no ids":     {"action": {"resolve"}},
		"bad action": {"action": {"delete"}, "id": {"A"}},
		"bad id":     {"action": {"resolve"}, "id": {"A/../x"}},
	} {
		if code, _, body := post(form); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	many := url.Values{"action": {"resolve"}}
	for i := range maxBulk + 1 {
		many.Add("id", fmt.Sprintf("Q%d", i))
	}
	if code, _, body := post(many); code != http.StatusBadRequest || !strings.Contains(body, "at most") {
		t.Errorf("too many: %d %s", code, body)
	}

	r := postForm("/incidents/bulk", url.Values{"action": {"resolve"}, "id": {"A"}})
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if rec, _ := do(srv, r); rec.Code != http.StatusForbidden {
		t.Errorf("cross-site bulk: %d", rec.Code)
	}
}

func TestRowsMode(t *testing.T) {
	gs := newTestSettings()
	dbs, _ := gs.Add("Databases", "db *|*5xx*") // DB down (high, triggered) + API 5xx (high, acked)
	gl := gs.list()
	snap := Snapshot{Incidents: sample(), UpdatedAt: now}
	q := func(s string) url.Values { v, _ := url.ParseQuery(s); return v }

	d := buildPage(snap, gl, q("groups=rows"), assigneeFilter{}, 30*time.Second, time.UTC, now)
	if d.GroupMode != "rows" {
		t.Fatalf("mode %q", d.GroupMode)
	}
	var keys []string
	for _, tv := range d.Tabs {
		keys = append(keys, tv.Key)
	}
	if strings.Join(keys, "|") != "all|acknowledged|high|low" {
		t.Errorf("Rows mode must not have group tabs: %v", keys)
	}
	if c := tabCounts(d); c["all"] != 4 || c["high"] != 1 || c["low"] != 1 || c["acknowledged"] != 2 {
		t.Errorf("group members must stay in regular counters: %v", c)
	}

	// Newest first: DB down (group's newest member) puts the group row first.
	if len(d.Items) != 3 || d.Items[0].Group == nil || d.Items[1].Row.Title != "Cert expiry" || d.Items[2].Row.Title != "Disk 80%" {
		t.Fatalf("items: %+v", d.Items)
	}
	g := d.Items[0].Group
	if g.ID != dbs.ID || g.Name != "Databases" || len(g.Members) != 2 || g.Urgency != "high" || g.AckN != 1 || !g.HasHigh ||
		g.Latest != "latest 5m ago" || g.Assigned != "alice" || g.Members[0].Parent != dbs.ID || g.Members[0].GroupPattern != "" || g.Members[0].InGroup != "" {
		t.Errorf("group row: %+v", g)
	}
	if d.Items[1].Row.GroupPattern == "" {
		t.Error("single rows keep the Group button")
	}
	if titles(d) != "DB down|API 5xx|Cert expiry|Disk 80%" {
		t.Errorf("flat rows: %s", titles(d))
	}

	// Acknowledged tab: only "API 5xx" (high, acknowledged) is left; still red.
	d = buildPage(snap, gl, q("groups=rows&tab=acknowledged"), assigneeFilter{}, 30*time.Second, time.UTC, now)
	var acked *groupRowView
	for _, it := range d.Items {
		if it.Group != nil {
			acked = it.Group
		}
	}
	if acked == nil || len(acked.Members) != 1 || !acked.HasHigh {
		t.Errorf("a group with an acknowledged high incident must be red: %+v", acked)
	}

	// Low tab: no group members match, so no group row.
	d = buildPage(snap, gl, q("groups=rows&tab=low"), assigneeFilter{}, 30*time.Second, time.UTC, now)
	for _, it := range d.Items {
		if it.Group != nil {
			t.Error("Low tab must not show the Databases group")
		}
	}

	// Mode links: Tabs is explicit (a bare URL would fall back to the cookie).
	d = buildPage(snap, gl, q("tab=high"), assigneeFilter{}, 30*time.Second, time.UTC, now)
	if d.ModeTabsURL != "/?tab=high&groups=tabs" || d.ModeRowsURL != "/?groups=rows&tab=high" {
		t.Errorf("mode urls: %s %s", d.ModeTabsURL, d.ModeRowsURL)
	}
	d = buildPage(snap, gl, q("tab=g-"+dbs.ID), assigneeFilter{}, 30*time.Second, time.UTC, now)
	if d.ModeRowsURL != "/?groups=rows" {
		t.Errorf("from a group tab, Rows goes to All: %s", d.ModeRowsURL)
	}
}

func TestRowsModeRendering(t *testing.T) {
	srv, gs := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	srv.Actions = &fakeActions{}
	g, _ := gs.Add("Databases", "db *|*5xx*")

	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/?groups=rows", nil))
	if gs.mode != modeRows {
		t.Errorf("the Rows choice must be saved in the user's settings, got %q", gs.mode)
	}
	for _, want := range []string{
		`data-group-row="` + g.ID + `"`, `class="group-select"`, `class="group-count has-high">2 incidents`, `class="group-pattern">db *|*5xx*`,
		`data-parent="` + g.ID + `" hidden`, `class="act act-ack group-act" data-action="acknowledge">`,
		`action="/groups/` + g.ID + `/delete" class="ungroup-form"`, `class="seg-opt on" aria-current="true">`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("rows mode missing %q", want)
		}
	}
	if strings.Contains(html, `href="/?tab=g-`) {
		t.Error("rows mode must not render group tabs")
	}

	// The saved choice brings Rows back on a bare URL; groups=tabs switches back.
	if _, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil)); !strings.Contains(html, `data-group-row="`) {
		t.Error("saved Rows mode must apply to a bare URL")
	}
	if _, html := do(srv, httptest.NewRequest(http.MethodGet, "/?groups=tabs", nil)); strings.Contains(html, `data-group-row="`) || !strings.Contains(html, `href="/?tab=g-`+g.ID) || gs.mode != modeTabs {
		t.Error("groups=tabs must switch back and be saved")
	} else if !strings.Contains(html, `<span class="count has-high" data-high="2">2</span>`) {
		t.Error("a group tab with an open high incident must have a red counter")
	}

	// Editing a group in Rows mode returns to the same page.
	pr := postForm("/groups/"+g.ID, url.Values{"name": {"DB"}, "pattern": {"db *"}, "back": {"/?groups=rows&tab=high"}})
	pr.Header.Set("Accept", "application/json")
	if _, body := do(srv, pr); !strings.Contains(body, `"url":"/?groups=rows\u0026tab=high"`) {
		t.Errorf("rows-mode edit target: %s", body)
	}
}

func TestHeaderUser(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	if _, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil)); strings.Contains(html, `action="/logout"`) {
		t.Error("no sign-in configured: Sign out must be hidden")
	}
	srv.UserName = func(*http.Request) string { return "Olena <K>" }
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(html, "Olena &lt;K&gt;") || !strings.Contains(html, `action="/logout"`) {
		t.Error("header must show the user (escaped) and Sign out")
	}
}

// A 401 from PagerDuty (bad or revoked token) must not reach the browser as
// 401: the page treats that as an expired board session and goes to /login.
func TestPagerDuty401IsNotSessionExpiry(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	srv.Actions = &fakeActions{err: &pagerduty.APIError{StatusCode: http.StatusUnauthorized, Message: "Unauthorized"}}
	r := postForm("/incidents/A/acknowledge", nil)
	r.Header.Set("Accept", "application/json")
	if rec, _ := do(srv, r); rec.Code != http.StatusBadGateway {
		t.Errorf("want 502, got %d", rec.Code)
	}
}

func TestThemeFromCookie(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(html, `<html lang="en">`) || !strings.Contains(html, `class="seg-opt on" data-theme-set="auto"`) {
		t.Error("no cookie: Auto, no data-theme")
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Cookie", "pdboard_theme=light")
	_, html = do(srv, r)
	if !strings.Contains(html, `<html lang="en" data-theme="light">`) || !strings.Contains(html, `class="seg-opt on" data-theme-set="light"`) ||
		!strings.Contains(html, `/static/theme.js`) {
		t.Error("light cookie: data-theme=light and Light selected")
	}
}

// Each user sees and changes only their own groups.
func TestGroupsPerUser(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	users := map[string]*testSettings{"olena": newTestSettings(), "taras": newTestSettings()}
	srv.Settings = func(r *http.Request) Settings { return users[r.Header.Get("X-Test-User")] }
	as := func(user string, r *http.Request) *http.Request { r.Header.Set("X-Test-User", user); return r }

	r := as("olena", postForm("/groups", url.Values{"name": {"Disk"}, "pattern": {"Disk *"}, "back": {"/"}}))
	if rec, _ := do(srv, r); rec.Code != http.StatusSeeOther {
		t.Fatalf("create: %d", rec.Code)
	}
	g := users["olena"].list()[0]
	if _, html := do(srv, as("olena", httptest.NewRequest(http.MethodGet, "/", nil))); !strings.Contains(html, "g-"+g.ID) {
		t.Error("Olena must see her group")
	}
	if _, html := do(srv, as("taras", httptest.NewRequest(http.MethodGet, "/", nil))); strings.Contains(html, "g-"+g.ID) {
		t.Error("Taras must not see Olena's group")
	}
	do(srv, as("taras", postForm("/groups/"+g.ID+"/delete", url.Values{"back": {"/"}})))
	if len(users["olena"].list()) != 1 {
		t.Error("Taras must not delete Olena's group")
	}
}

// Times follow the user's zone, else the browser's (cookie), else the fallback.
func TestTimeZonePerUser(t *testing.T) {
	srv, gs := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	srv.Location = time.UTC
	page := func(cookie string) string {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if cookie != "" {
			r.Header.Set("Cookie", "pdboard_tz="+cookie)
		}
		_, html := do(srv, r)
		return html
	}
	// sample(): "Disk 80%" was created 2026-11-19 09:00 UTC.
	if html := page(""); !strings.Contains(html, "2026-11-19 09:00") || !strings.Contains(html, `data-tz="UTC" data-tz-auto="true"`) {
		t.Error("no zone anywhere: fallback UTC, Auto")
	}
	if html := page("Europe/Kyiv"); !strings.Contains(html, "2026-11-19 11:00") || !strings.Contains(html, `data-tz="Europe/Kyiv" data-tz-auto="true"`) {
		t.Error("Auto: the browser's zone from the cookie")
	}
	if html := page("Europe/Kiev"); !strings.Contains(html, `data-tz="Europe/Kyiv"`) {
		t.Error("the old Europe/Kiev name must show as Europe/Kyiv")
	}
	if html := page("Mars/Base"); !strings.Contains(html, `data-tz="UTC"`) {
		t.Error("a bogus cookie falls back to UTC")
	}

	r := postForm("/settings/timezone", url.Values{"tz": {"America/New_York"}})
	r.Header.Set("Accept", "application/json")
	if rec, body := do(srv, r); rec.Code != http.StatusOK || gs.tz != "America/New_York" {
		t.Fatalf("save: %d %s", rec.Code, body)
	}
	if html := page("Europe/Kyiv"); !strings.Contains(html, "2026-11-19 04:00") || !strings.Contains(html, `data-tz="America/New_York" data-tz-auto="false"`) {
		t.Error("a picked zone wins over the browser's")
	}
	r = postForm("/settings/timezone", url.Values{"tz": {"Mars/Base"}})
	if rec, _ := do(srv, r); rec.Code != http.StatusBadRequest || gs.tz != "America/New_York" {
		t.Error("an unknown zone must be refused")
	}
	if rec, _ := do(srv, postForm("/settings/timezone", url.Values{"tz": {""}})); rec.Code != http.StatusOK || gs.tz != "" {
		t.Error("empty = back to Auto")
	}
}

// High and Low hold only incidents nobody has acknowledged; an acknowledged
// one is counted and listed under Acknowledged (and All) only.
func TestHighLowOnlyUnacknowledged(t *testing.T) {
	d := page(Snapshot{Incidents: sample(), UpdatedAt: now}, "")
	if c := tabCounts(d); c["all"] != 4 || c["acknowledged"] != 2 || c["high"] != 1 || c["low"] != 1 {
		t.Errorf("counts = %v", c)
	}
}

func TestRoutePattern(t *testing.T) {
	for req, want := range map[[2]string]string{
		{"GET", "/"}:                             "GET /{$}",
		{"GET", "/incidents/Q1ABC"}:              "GET /incidents/{id}",
		{"POST", "/incidents/Q1ABC/acknowledge"}: "POST /incidents/{id}/acknowledge",
		{"POST", "/groups/0a1b2c3d/delete"}:      "POST /groups/{id}/delete",
		{"POST", "/settings/timezone"}:           "POST /settings/timezone",
		{"GET", "/nope"}:                         "",
	} {
		if got := RoutePattern(httptest.NewRequest(req[0], req[1], nil)); got != want {
			t.Errorf("%s %s: got %q, want %q", req[0], req[1], got, want)
		}
	}
}

func TestPagination(t *testing.T) {
	var incs []pagerduty.Incident
	for i := range 25 {
		incs = append(incs, pagerduty.Incident{ID: "P" + strconv.Itoa(100+i), Title: "Incident " + strconv.Itoa(i), Status: "triggered",
			Urgency: "high", CreatedAt: now.Add(-time.Duration(i) * time.Minute)})
	}
	snap := Snapshot{Incidents: incs, UpdatedAt: now}
	d := page(snap, "size=10&page=2")
	if d.Page != 2 || d.Pages != 3 || d.Total != 25 || d.From != 11 || d.To != 20 || len(d.Rows) != 10 || d.Rows[0].Title != "Incident 10" {
		t.Fatalf("page 2: %+v", d)
	}
	if d.PrevURL != "/" || d.NextURL != "/?page=3" || d.Self != "/?page=2" {
		t.Errorf("links: prev %q next %q self %q", d.PrevURL, d.NextURL, d.Self)
	}
	if len(d.SizeOptions) != 3 || !d.SizeOptions[0].Selected || d.SizeOptions[2].URL != "/?size=50" {
		t.Errorf("size options: %+v", d.SizeOptions)
	}
	if d := page(snap, "size=10&page=99"); d.Page != 3 || len(d.Rows) != 5 {
		t.Errorf("past the end clamps to the last page: %d %d", d.Page, len(d.Rows))
	}
	if d := page(snap, "tab=high&sort=urgency&size=20"); d.Pages != 2 || !strings.Contains(d.NextURL, "tab=high") || !strings.Contains(d.NextURL, "page=2") {
		t.Errorf("tab and sort kept: %q", d.NextURL)
	}
	if d := page(snap, "size=7"); d.PageSize != 20 {
		t.Errorf("unknown size falls back to 20: %d", d.PageSize)
	}
	// Many pages: 1 … 4 5 6 … 13
	var many []pagerduty.Incident
	for i := range 130 {
		many = append(many, pagerduty.Incident{ID: "M" + strconv.Itoa(1000+i), Status: "triggered", CreatedAt: now})
	}
	var labels []string
	for _, l := range page(Snapshot{Incidents: many, UpdatedAt: now}, "size=10&page=5").PageLinks {
		labels = append(labels, l.Label)
	}
	if strings.Join(labels, " ") != "1 … 4 5 6 … 13" {
		t.Errorf("page links = %v", labels)
	}
}

func TestPageSizeSaved(t *testing.T) {
	srv, gs := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	do(srv, httptest.NewRequest(http.MethodGet, "/?size=50", nil))
	if gs.size != 50 {
		t.Errorf("size not saved: %d", gs.size)
	}
	if _, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil)); !strings.Contains(html, `<option value="/?size=50" selected>50</option>`) {
		t.Error("saved size must be selected")
	}
}

type fakeTeams struct {
	all, mine   []pagerduty.Team
	meID, email string
	mineErr     error
}

func (f fakeTeams) ListTeams(context.Context) ([]pagerduty.Team, error) { return f.all, nil }
func (f fakeTeams) Me(context.Context) (pagerduty.Me, error) {
	if f.mineErr != nil {
		return pagerduty.Me{}, f.mineErr
	}
	return pagerduty.Me{ID: f.meID, Email: f.email, Teams: f.mine}, nil
}

func TestTeamFilter(t *testing.T) {
	incs := sample() // A, B, C, D
	team := func(id string) []pagerduty.Reference { return []pagerduty.Reference{{ID: id}} }
	incs[0].Teams, incs[1].Teams = team("T1"), team("T1")
	incs[2].Teams = team("T2")
	incs[3].Teams = append(team("T2"), pagerduty.Reference{ID: "T3"})
	srv, gs := newBoard(t, Snapshot{Incidents: incs, UpdatedAt: now}, &fakeFetcher{})
	all := []pagerduty.Team{{ID: "T1", Name: "SRE"}, {ID: "T2", Name: "Payments"}, {ID: "T3", Name: "Data"}}
	srv.Teams = NewTeamsCache(fakeTeams{all: all, mine: []pagerduty.Team{{ID: "T1", Name: "SRE"}}})

	shown := func() string {
		_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
		var ids []string
		for _, id := range []string{"A", "B", "C", "D"} {
			if strings.Contains(html, `data-incident="`+id+`"`) {
				ids = append(ids, id)
			}
		}
		return strings.Join(ids, "")
	}
	// Default: the user's own teams.
	if got := shown(); got != "AB" {
		t.Errorf("default (my teams) = %s", got)
	}
	gs.teams = "all"
	if got := shown(); got != "ABCD" {
		t.Errorf("all = %s", got)
	}
	gs.teams = "T3"
	if got := shown(); got != "D" {
		t.Errorf("T3 = %s", got)
	}
	r := postForm("/settings/teams", url.Values{"teams": {"T2,T3"}})
	if rec, _ := do(srv, r); rec.Code != http.StatusOK || gs.teams != "T2,T3" {
		t.Errorf("save: %d %q", rec.Code, gs.teams)
	}
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(html, `<span class="team-label">Payments, Data</span>`) || !strings.Contains(html, `value="T2" checked`) {
		t.Error("label and ticks must follow the choice")
	}

	// Account-level key: no "my teams", default is all.
	srv.Teams = NewTeamsCache(fakeTeams{all: all, mineErr: &pagerduty.APIError{StatusCode: 400}})
	gs.teams = ""
	if got := shown(); got != "ABCD" {
		t.Errorf("no own teams: default all, got %s", got)
	}
}

func TestStaticHandler(t *testing.T) {
	h, err := StaticHandler()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/static/style.css", "/static/app.js", "/static/theme.js"} {
		if rec, _ := do(h, httptest.NewRequest(http.MethodGet, path, nil)); rec.Code != http.StatusOK {
			t.Errorf("%s: status %d", path, rec.Code)
		}
	}
}

// The copyright year, the board's name (a link to its repo) and the version
// (set at build time) are at the bottom of the board.
func TestVersionFooter(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	if _, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil)); strings.Contains(html, `class="page-foot"`) {
		t.Error("no version, no footer")
	}
	srv.Version = "v1.2.3-4-gabc1234"
	if _, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil)); !strings.Contains(html, `<footer class="page-foot">© 2026 <a href="https://github.com/alex-omk/pd_board" target="_blank" rel="noopener">PD Board</a> · v1.2.3-4-gabc1234</footer>`) {
		t.Error("the page must show the year, the board's name linked to its repo and the version at the bottom")
	}
}
