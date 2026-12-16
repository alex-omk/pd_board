package board

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"pdboard/internal/pagerduty"
)

type fakeOnCall struct {
	services  []pagerduty.Service
	policies  []pagerduty.EscalationPolicy
	schedules []pagerduty.Schedule
	oncalls   []pagerduty.OnCall
	err       error
	mu        sync.Mutex
	calls     int
}

func (f *fakeOnCall) count() {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
}

func (f *fakeOnCall) ListSchedules(context.Context, []string) ([]pagerduty.Schedule, error) {
	f.count()
	return f.schedules, f.err
}

func (f *fakeOnCall) ListEscalationPolicies(context.Context, []string) ([]pagerduty.EscalationPolicy, error) {
	f.count()
	return f.policies, f.err
}

func (f *fakeOnCall) ListServices(context.Context, []string) ([]pagerduty.Service, error) {
	f.count()
	return f.services, f.err
}

func (f *fakeOnCall) ListOnCalls(_ context.Context, ids, pids []string, since, until time.Time) ([]pagerduty.OnCall, error) {
	f.count()
	var out []pagerduty.OnCall
	for _, o := range f.oncalls {
		bySchedule := len(ids) > 0 && o.Schedule != nil && o.Schedule.ID == ids[0]
		byPolicy := len(pids) > 0 && o.EscalationPolicy.ID == pids[0]
		if (bySchedule || byPolicy) && covers(o, since, until) {
			out = append(out, o)
		}
	}
	return out, f.err
}

func ts(s string) *time.Time { t, _ := time.Parse(time.RFC3339, s); return &t }

func shift(user, name, sched string, level int, start, end string) pagerduty.OnCall {
	return pagerduty.OnCall{User: pagerduty.Reference{ID: user, Summary: name}, Schedule: &pagerduty.Reference{ID: sched},
		EscalationLevel: level, Start: ts(start), End: ts(end)}
}

func buildSide(t *testing.T, srv *Server, st Settings, q url.Values, at time.Time, teamIDs []string) *onCallView {
	t.Helper()
	v, _ := srv.buildOnCall(t.Context(), st, q, "/", time.UTC, at, teamIDs, false)
	return v
}

func TestOnCallSidebar(t *testing.T) {
	f := &fakeOnCall{
		schedules: []pagerduty.Schedule{{ID: "S1", Name: "Primary"}, {ID: "S2", Name: "Secondary"}},
		oncalls: []pagerduty.OnCall{
			shift("U1", "Taras Shevchuk", "S1", 1, "2026-11-16T09:00:00Z", "2026-11-23T09:00:00Z"),
			shift("U2", "Olena Kovalenko", "S1", 1, "2026-11-23T09:00:00Z", "2026-11-30T09:00:00Z"),
			shift("U3", "Iryna Bondar", "S1", 2, "2026-11-16T09:00:00Z", "2026-11-30T09:00:00Z"),
			shift("U9", "Other Person", "S2", 1, "2026-11-01T00:00:00Z", "2026-12-01T00:00:00Z"),
		},
	}
	srv, gs := newBoard(t, Snapshot{UpdatedAt: now}, &fakeFetcher{})
	srv.OnCall = NewOnCallCache(f, nil)
	at := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC) // a Sunday

	v := buildSide(t, srv, gs, url.Values{}, at, nil)
	if v.Error != "" || v.Schedule != "Primary" || len(v.Schedules) != 2 || !v.Schedules[0].Selected {
		t.Fatalf("view = %+v", v)
	}
	if len(v.Now) != 2 || v.Now[0].Name != "Taras Shevchuk" || v.Now[0].Level != 1 || v.Now[1].Level != 2 ||
		v.Now[0].Until != "Mon 09:00" || v.Now[0].In != "in 21h 0m" {
		t.Errorf("now = %+v", v.Now)
	}
	if v.Next == nil || v.Next.Name != "Olena Kovalenko" || v.Next.From != "Mon 09:00" {
		t.Errorf("next = %+v", v.Next)
	}
	if v.Month != "November 2026" || v.PrevURL != "/?cal=2026-10" || v.NextURL != "/?cal=2026-12" {
		t.Errorf("month nav = %q %q %q", v.Month, v.PrevURL, v.NextURL)
	}
	// Nov 1 2026 is a Sunday: the grid starts on Mon Oct 26.
	if v.Weeks[0][0].Day != 26 || !v.Weeks[0][0].Out || v.Weeks[0][6].Day != 1 {
		t.Errorf("first week = %+v", v.Weeks[0])
	}
	var nov22, nov23 calDay
	for _, w := range v.Weeks {
		for _, d := range w {
			if !d.Out && d.Day == 22 {
				nov22 = d
			}
			if !d.Out && d.Day == 23 {
				nov23 = d
			}
		}
	}
	if !nov22.Today || len(nov22.Chips) != 1 || nov22.Chips[0].Initials != "TS" {
		t.Errorf("Nov 22 = %+v (level 2 must not show)", nov22)
	}
	if len(nov23.Chips) != 2 || !strings.Contains(nov23.Title, "Taras Shevchuk 00:00–09:00") || !strings.Contains(nov23.Title, "Olena Kovalenko 09:00–24:00") {
		t.Errorf("Nov 23 = %+v", nov23)
	}
	if len(v.Legend) != 2 {
		t.Errorf("legend = %+v", v.Legend)
	}

	// The picked schedule wins; cached answers are reused.
	gs.sched = "S2"
	calls := f.calls
	v = buildSide(t, srv, gs, url.Values{"cal": {"2026-11"}}, at, nil)
	if v.Schedule != "Secondary" || len(v.Now) != 1 || v.Now[0].Name != "Other Person" {
		t.Errorf("S2 = %+v", v)
	}
	buildSide(t, srv, gs, url.Values{"cal": {"2026-11"}}, at, nil)
	if f.calls != calls+2 { // S2's two ranges once; schedules were cached
		t.Errorf("PagerDuty calls: %d, want %d", f.calls, calls+2)
	}
}

func TestOnCallSidebarErrors(t *testing.T) {
	srv, gs := newBoard(t, Snapshot{UpdatedAt: now}, &fakeFetcher{})
	srv.Log = slog.New(slog.DiscardHandler)
	srv.OnCall = NewOnCallCache(&fakeOnCall{err: &pagerduty.APIError{StatusCode: 403}}, nil)
	if v := buildSide(t, srv, gs, url.Values{}, now, nil); !strings.Contains(v.Error, "oncalls.read") {
		t.Errorf("403: %q", v.Error)
	}
	srv.OnCall = NewOnCallCache(&fakeOnCall{}, nil)
	if v := buildSide(t, srv, gs, url.Values{}, now, nil); v.Error != "No on-call schedules or escalation policies found for the selected teams." {
		t.Errorf("no schedules: %q", v.Error)
	}
	srv.OnCall = nil
	if v := buildSide(t, srv, gs, url.Values{}, now, nil); v != nil {
		t.Error("no cache: no sidebar")
	}
}

// Schedules that don't name the team are found through the team's
// escalation policies (PagerDuty's team filter on /schedules returns none).
func TestTeamSchedulesFromEscalationPolicies(t *testing.T) {
	f := &fakeOnCall{
		policies: []pagerduty.EscalationPolicy{{ID: "EP1", EscalationRules: []pagerduty.EscalationRule{
			{Targets: []pagerduty.Reference{{ID: "S1", Type: "schedule_reference", Summary: "Primary", HTMLURL: "https://x/schedules/S1"}}},
			{Targets: []pagerduty.Reference{{ID: "U1", Type: "user_reference", Summary: "Taras"}, {ID: "S2", Type: "schedule_reference", Summary: "Backup"}}},
		}}},
		schedules: []pagerduty.Schedule{{ID: "S2", Name: "Backup"}, {ID: "S3", Name: "Tagged"}},
	}
	got, err := NewOnCallCache(f, nil).Sources(t.Context(), []string{"T1"}, false)
	var ids []string
	for _, s := range got {
		ids = append(ids, s.ID+":"+s.Name)
	}
	if err != nil || strings.Join(ids, ",") != "S1:Primary,S2:Backup,S3:Tagged" || got[0].HTMLURL == "" {
		t.Errorf("schedules = %v, %v", ids, err)
	}

	// Without a team filter: every schedule, policies aren't read.
	f2 := &fakeOnCall{schedules: []pagerduty.Schedule{{ID: "S9", Name: "All"}}}
	if got, _ := NewOnCallCache(f2, nil).Sources(t.Context(), nil, false); len(got) != 1 || got[0].Policy {
		t.Errorf("no team filter: %+v (%d calls)", got, f2.calls)
	}
}

// No schedules anywhere (policies page people directly): the sidebar shows
// the team's escalation policies; unlabeled policies are found via services.
func TestOnCallFromEscalationPolicies(t *testing.T) {
	direct := func(user, name string, level int, start, end string) pagerduty.OnCall {
		o := shift(user, name, "", level, start, end)
		o.Schedule = nil
		o.EscalationPolicy = pagerduty.Reference{ID: "EP1"}
		return o
	}
	f := &fakeOnCall{
		services: []pagerduty.Service{{ID: "SV1", EscalationPolicy: pagerduty.Reference{ID: "EP1", Summary: "Ops policy"}}},
		oncalls: []pagerduty.OnCall{
			direct("U1", "Taras Shevchuk", 1, "2026-11-16T09:00:00Z", "2026-11-23T09:00:00Z"),
			direct("U2", "Olena Kovalenko", 1, "2026-11-23T09:00:00Z", "2026-11-30T09:00:00Z"),
		},
	}
	srv, gs := newBoard(t, Snapshot{UpdatedAt: now}, &fakeFetcher{})
	srv.OnCall = NewOnCallCache(f, nil)
	at := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	v := buildSide(t, srv, gs, url.Values{}, at, []string{"T1"})
	if v.Error != "" || v.Schedule != "Ops policy" || len(v.Now) != 1 || v.Now[0].Name != "Taras Shevchuk" ||
		v.Next == nil || v.Next.Name != "Olena Kovalenko" || len(v.Weeks) == 0 || len(v.Legend) != 2 {
		t.Fatalf("view = %+v", v)
	}
}

// A fetch cut short (the browser went away, a timeout) is not cached.
func TestOnCallInterruptedNotCached(t *testing.T) {
	f := &fakeOnCall{err: context.Canceled}
	c := NewOnCallCache(f, nil)
	if _, err := c.Sources(t.Context(), nil, false); err == nil {
		t.Fatal("want the error")
	}
	f.err = nil
	f.schedules = []pagerduty.Schedule{{ID: "S1", Name: "Primary"}}
	if got, err := c.Sources(t.Context(), nil, false); err != nil || len(got) != 1 {
		t.Errorf("after an interrupted fetch the next call must ask again: %+v %v", got, err)
	}
}

// On call now and the calendar render folded as the browser's cookie says,
// both in GET /oncall and in the page that carries the sidebar inline.
func TestSidePanelsFold(t *testing.T) {
	f := &fakeOnCall{
		schedules: []pagerduty.Schedule{{ID: "S1", Name: "Primary"}},
		oncalls:   []pagerduty.OnCall{shift("U1", "Taras Shevchuk", "S1", 1, "2026-11-16T09:00:00Z", "2026-11-30T09:00:00Z")},
	}
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	srv.OnCall = NewOnCallCache(f, nil)
	const (
		nowOpen  = `<section class="side-card" data-panel="oncall">`
		nowShut  = `<section class="side-card closed" data-panel="oncall">`
		calOpen  = `<section class="side-card" data-panel="calendar">`
		calShut  = `<section class="side-card closed" data-panel="calendar">`
		nowAria  = `aria-expanded="true" aria-label="On call now"`
		nowAriaX = `aria-expanded="false" aria-label="On call now"`
	)
	get := func(path, cookie string) string {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if cookie != "" {
			r.Header.Set("Cookie", sideCookie+"="+cookie)
		}
		_, body := do(srv, r)
		return body
	}
	for _, tc := range []struct {
		cookie string
		want   []string
	}{
		{"", []string{nowOpen, calOpen, nowAria}},
		{"calendar", []string{nowOpen, calShut, nowAria}},
		{"oncall.calendar", []string{nowShut, calShut, nowAriaX}},
		{"oncall.junk", []string{nowShut, calOpen, nowAriaX}},
		{"junk", []string{nowOpen, calOpen, nowAria}},
	} {
		frag := get("/oncall?base=%2F&cal=2026-11", tc.cookie)
		page := get("/?cal=2026-11", tc.cookie) // cached by now: inline
		for _, w := range tc.want {
			if !strings.Contains(frag, w) {
				t.Errorf("cookie %q: /oncall lacks %s", tc.cookie, w)
			}
			if !strings.Contains(page, w) {
				t.Errorf("cookie %q: page lacks %s", tc.cookie, w)
			}
		}
	}
}

// The page only links the sidebar; GET /oncall renders it.
func TestOnCallLoadedSeparately(t *testing.T) {
	f := &fakeOnCall{
		schedules: []pagerduty.Schedule{{ID: "S1", Name: "Primary"}},
		oncalls:   []pagerduty.OnCall{shift("U1", "Taras Shevchuk", "S1", 1, "2026-11-16T09:00:00Z", "2026-11-30T09:00:00Z")},
	}
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	srv.OnCall = NewOnCallCache(f, nil)
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/?tab=high&cal=2026-11", nil))
	if !strings.Contains(html, `data-side-url="/oncall?base=`) || !strings.Contains(html, `cal=2026-11`) || f.calls != 0 {
		i := strings.Index(html, "data-side-url")
		t.Errorf("page must link the sidebar without asking PagerDuty (%d calls): %.120s", f.calls, html[max(i, 0):])
	}
	_, frag := do(srv, httptest.NewRequest(http.MethodGet, "/oncall?base=%2F%3Ftab%3Dhigh&cal=2026-11", nil))
	if !strings.Contains(frag, `<div class="side-oncall">`) || !strings.Contains(frag, "Taras Shevchuk") || !strings.Contains(frag, `href="/?tab=high&amp;cal=2026-10"`) {
		t.Errorf("fragment = %.400s", frag)
	}

	// Once cached, the page (auto-refresh, another tab) carries the sidebar
	// itself, so it doesn't blink, and PagerDuty isn't asked again.
	calls := f.calls
	_, html = do(srv, httptest.NewRequest(http.MethodGet, "/?tab=low&cal=2026-11", nil))
	if strings.Contains(html, "data-side-url") || !strings.Contains(html, "Taras Shevchuk") ||
		!strings.Contains(html, `href="/?tab=low&amp;cal=2026-10"`) || f.calls != calls {
		t.Errorf("cached sidebar must be inline (%d new calls)", f.calls-calls)
	}
}

// A shift without a start must not hide the earliest next one.
func TestOnCallNowNextSkipsMissingStart(t *testing.T) {
	at := *ts("2026-11-20T10:00:00Z")
	noStart := shift("U9", "No Start", "S1", 1, "", "2026-11-20T18:00:00Z")
	noStart.Start = nil
	upcoming := []pagerduty.OnCall{
		shift("U1", "Now", "S1", 1, "2026-11-20T09:00:00Z", "2026-11-20T11:00:00Z"),
		shift("U2", "Later", "S1", 1, "2026-11-20T12:00:00Z", "2026-11-20T13:00:00Z"),
		noStart,
		shift("U3", "Sooner", "S1", 1, "2026-11-20T11:00:00Z", "2026-11-20T12:00:00Z"),
	}
	_, next := onCallNow(upcoming, at)
	if next == nil || next.User.ID != "U3" {
		t.Errorf("next = %+v, want U3 (starts 11:00)", next)
	}
}
