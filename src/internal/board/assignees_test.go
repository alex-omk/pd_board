package board

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"pdboard/internal/pagerduty"
)

func assigned(people ...string) []pagerduty.Assignment {
	var out []pagerduty.Assignment
	for _, p := range people {
		id, name, _ := strings.Cut(p, ":")
		out = append(out, pagerduty.Assignment{Assignee: pagerduty.Reference{ID: id, Summary: name}})
	}
	return out
}

func assigneeSample() []pagerduty.Incident {
	at := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	return []pagerduty.Incident{
		{ID: "A", Title: "A", Status: "triggered", Urgency: "high", CreatedAt: at(1), Assignments: assigned("U1:alice")},
		{ID: "B", Title: "B", Status: "acknowledged", Urgency: "low", CreatedAt: at(2), Assignments: assigned("U2:Bob")},
		{ID: "C", Title: "C", Status: "acknowledged", Urgency: "high", CreatedAt: at(3)},
		{ID: "D", Title: "D", Status: "triggered", Urgency: "low", CreatedAt: at(4), Assignments: assigned("U3:carol")},
		{ID: "E", Title: "E", Status: "triggered", Urgency: "high", CreatedAt: at(5), Assignments: assigned("U1:alice", "U2:Bob")},
	}
}

func filtered(t *testing.T, query string, af assigneeFilter) pageData {
	t.Helper()
	q, _ := url.ParseQuery(query)
	return buildPage(Snapshot{Incidents: assigneeSample(), UpdatedAt: now}, nil, q, af, 30*time.Second, time.UTC, now)
}

func afTabCounts(d pageData) string {
	var out []string
	for _, tv := range d.Tabs {
		out = append(out, tv.Key+"="+strconv.Itoa(tv.Count))
	}
	return strings.Join(out, " ")
}

func people(v *assigneeFilterView) string {
	var out []string
	for _, o := range v.People {
		s := o.Name + "=" + strconv.Itoa(o.Count)
		if o.Selected {
			s += "*"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func TestAssigneeFilter(t *testing.T) {
	// Nothing ticked: everything, the list counts the open tab.
	d := filtered(t, "tab=high", assigneeFilter{})
	if titles(d) != "A|E" || d.Assignee.Active != 0 || d.Assignee.HasMe {
		t.Fatalf("no filter: %s %+v", titles(d), d.Assignee)
	}
	if got := people(d.Assignee); got != "alice=2 Bob=1 carol=0" || d.Assignee.None.Count != 0 {
		t.Errorf("high tab list: %s, unassigned %d", got, d.Assignee.None.Count)
	}

	// One person: rows, tab counters and pages follow the filter.
	d = filtered(t, "", assigneeFilter{picks: []assigneePick{{ID: "U1", Name: "alice"}}})
	if titles(d) != "A|E" || d.Total != 2 || d.Assignee.Active != 1 {
		t.Errorf("alice: %s total %d", titles(d), d.Total)
	}
	if got := afTabCounts(d); got != "all=2 acknowledged=0 high=2 low=0" {
		t.Errorf("alice counters: %s", got)
	}
	if got := people(d.Assignee); got != "alice=2* Bob=2 carol=1" || d.Assignee.None.Count != 1 {
		t.Errorf("all tab list: %s, unassigned %d", got, d.Assignee.None.Count)
	}

	// Unassigned, and several entries at once.
	if d = filtered(t, "", assigneeFilter{picks: []assigneePick{{ID: pickNone}}}); titles(d) != "C" || !d.Assignee.None.Selected {
		t.Errorf("unassigned: %s", titles(d))
	}
	if d = filtered(t, "", assigneeFilter{picks: []assigneePick{{ID: pickNone}, {ID: "U3"}}}); titles(d) != "C|D" {
		t.Errorf("unassigned + carol: %s", titles(d))
	}

	// "Me" is the credential's user, who isn't listed again among people.
	d = filtered(t, "", assigneeFilter{picks: []assigneePick{{ID: pickMe}}, me: "U3"})
	if titles(d) != "D" || !d.Assignee.HasMe || !d.Assignee.Me.Selected || d.Assignee.Me.Count != 1 || people(d.Assignee) != "alice=2 Bob=2" {
		t.Errorf("me: %s %+v %s", titles(d), d.Assignee.Me, people(d.Assignee))
	}
	// Without a user (account-level key) "me" is ignored.
	if d = filtered(t, "", assigneeFilter{picks: []assigneePick{{ID: pickMe}}}); titles(d) != "A|B|C|D|E" || d.Assignee.Active != 0 {
		t.Errorf("me unknown: %s active %d", titles(d), d.Assignee.Active)
	}

	// A ticked person with no incidents now stays in the list (to untick).
	d = filtered(t, "", assigneeFilter{picks: []assigneePick{{ID: "U9", Name: "Zed"}}})
	if titles(d) != "" || people(d.Assignee) != "alice=2 Bob=2 carol=1 Zed=0*" {
		t.Errorf("absent: %q %s", titles(d), people(d.Assignee))
	}
}

func TestAssigneeFilterPage(t *testing.T) {
	incs := assigneeSample()
	srv, gs := newBoard(t, Snapshot{Incidents: incs, UpdatedAt: now}, &fakeFetcher{})
	srv.Teams = NewTeamsCache(fakeTeams{meID: "U3"})
	gs.teams = "all"

	r := postForm("/settings/assignees", url.Values{"id": {"U1", "me", "U1"}, "name": {" alice ", "", "x"}})
	if rec, _ := do(srv, r); rec.Code != http.StatusOK || gs.assignees != `[{"id":"U1","name":"alice"},{"id":"me"}]` {
		t.Fatalf("save: %d %s", rec.Code, gs.assignees)
	}
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, want := range []string{`class="af-btn on"`, `<span class="af-n">2</span>`, `value="me" checked`, `value="U1" data-name="alice" checked`} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	for id, shown := range map[string]bool{"A": true, "B": false, "C": false, "D": true, "E": true} {
		if strings.Contains(html, `data-incident="`+id+`"`) != shown {
			t.Errorf("incident %s shown = %v", id, !shown)
		}
	}

	// Nothing left in the tab: the table (and its funnel) stays.
	gs.assignees = `[{"id":"U9","name":"Zed"}]`
	_, html = do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(html, `class="af-empty"`) || !strings.Contains(html, `class="af-btn on"`) || !strings.Contains(html, `data-name="Zed" checked`) {
		t.Error("an empty filtered tab must keep the funnel")
	}

	// Clearing.
	if rec, _ := do(srv, postForm("/settings/assignees", url.Values{})); rec.Code != http.StatusOK || gs.assignees != "" {
		t.Errorf("clear: %d %q", rec.Code, gs.assignees)
	}
	if rec, _ := do(srv, postForm("/settings/assignees", url.Values{"id": {"U1;drop"}})); rec.Code != http.StatusBadRequest {
		t.Errorf("bad id: %d", rec.Code)
	}
}
