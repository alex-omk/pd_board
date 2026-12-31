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

	"pdboard/internal/pagerduty"
)

type whoKey struct{}

// whoLog keeps the lines logged for a user's request, as the auth.LogHandler
// sees them: with the request's context.
type whoLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *whoLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *whoLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *whoLog) WithGroup(string) slog.Handler            { return l }
func (l *whoLog) Handle(ctx context.Context, rec slog.Record) error {
	who, _ := ctx.Value(whoKey{}).(string)
	if who == "" {
		return nil
	}
	line := rec.Level.String() + " " + rec.Message
	rec.Attrs(func(a slog.Attr) bool { line += " " + a.String(); return true })
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line+" user="+who)
	return nil
}

func (l *whoLog) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := strings.Join(l.lines, "\n")
	l.lines = nil
	return out
}

// Everything a user can do on the board is in the log with their name. A new
// POST route without a case here fails the test.
func TestEveryActionSaysWho(t *testing.T) {
	log := &whoLog{}
	srv := redirectBoard(t, sampleRedirects())
	srv.Log = slog.New(log)
	srv.People = NewPeopleCache(&fakePeople{})
	srv.Resolved = NewResolvedCache(&fakeResolved{}, srv.Log)
	pd := &fakeStatusClient{}
	actions, _ := newTestActions(pd)
	actions.log = srv.Log
	srv.Actions = actions
	g, err := settingsOf(srv).Add("Disk", "disk*")
	if err != nil {
		t.Fatal(err)
	}

	type action struct {
		path   string
		form   url.Values
		status string // the incident's in PagerDuty
		want   string // a logged line, up to the user
	}
	cases := map[string][]action{
		"POST /refresh": {
			{"/refresh", nil, "", "INFO refresh clicked view=open"},
			{"/refresh", url.Values{"back": {"/?view=resolved&days=7"}}, "", "INFO refresh clicked view=resolved days=7"},
		},
		"POST /incidents/{id}/acknowledge": {{"/incidents/A/acknowledge", nil, pagerduty.StatusTriggered, "INFO incident acknowledged id=A number=0"}},
		"POST /incidents/{id}/resolve":     {{"/incidents/A/resolve", nil, pagerduty.StatusTriggered, "INFO incident resolved id=A number=0"}},
		"POST /incidents/bulk": {
			{"/incidents/bulk", url.Values{"action": {"acknowledge"}, "id": {"B"}}, pagerduty.StatusTriggered, "INFO incident acknowledged id=B number=0"},
			{"/incidents/bulk", url.Values{"action": {"resolve"}, "id": {"B"}}, pagerduty.StatusTriggered, "INFO bulk resolve count=1 failed=0"},
		},
		"POST /incidents/reassign": {{"/incidents/reassign", url.Values{"id": {"C"}, "user": {"U1"}}, pagerduty.StatusTriggered, "INFO incident reassigned id=C number=0 users=[U1] policy="}},
		"POST /incidents/snooze":   {{"/incidents/snooze", url.Values{"id": {"C"}, "duration": {"3600"}}, pagerduty.StatusAcknowledged, "INFO incident snoozed id=C number=0 for=1h0m0s until=2026-11-26 15:30:00 +0000 UTC"}},
		"POST /groups": {
			{"/groups", url.Values{"name": {"CPU"}, "pattern": {"cpu*"}}, "", "INFO group created id=* name=CPU pattern=cpu*"},
			{"/groups", url.Values{"name": {"CPU"}}, "", "WARN create group err=*"},
		},
		"POST /groups/{id}": {
			{"/groups/" + g.ID, url.Values{"name": {"Disks"}, "pattern": {"disk*"}}, "", "INFO group updated id=" + g.ID + " name=Disks pattern=disk*"},
		},
		"POST /groups/{id}/delete": {{"/groups/" + g.ID + "/delete", nil, "", "INFO group deleted id=" + g.ID + " name=Disks pattern=disk*"}},
		"POST /settings/timezone": {
			{"/settings/timezone", url.Values{"tz": {"Europe/London"}}, "", "INFO time zone changed tz=Europe/London"},
			{"/settings/timezone", url.Values{"tz": {""}}, "", "INFO time zone changed tz=auto"},
			{"/settings/timezone", url.Values{"tz": {"Nowhere"}}, "", "WARN change time zone err=*"},
		},
		"POST /settings/teams": {
			{"/settings/teams", url.Values{"teams": {"T1,T2"}}, "", "INFO teams changed teams=T1,T2"},
			{"/settings/teams", url.Values{"teams": {""}}, "", "INFO teams changed teams=mine"},
		},
		"POST /settings/assignees": {
			{"/settings/assignees", url.Values{"id": {"me", "U1"}, "name": {"", "Bob"}}, "", "INFO assignee filter changed assignees=me, Bob"},
			{"/settings/assignees", nil, "", "INFO assignee filter changed assignees=everyone"},
		},
		"POST /settings/tabs":      {{"/settings/tabs", url.Values{"order": {"low,high"}}, "", "INFO tab order changed order=*low,high*"}},
		"POST /redirects":          {{"/redirects", url.Values{"project": {"api"}, "email": {"ivan@example.com"}, "duration": {"2h"}}, "", "INFO redirect created id=* project=api to=ivan@example.com until=* by=me@example.com"}},
		"POST /redirects/{id}":     {{"/redirects/rd_64af9ddf35", url.Values{"email": {"olena@example.com"}}, "", "INFO redirect changed id=rd_64af9ddf35 project=knop to=olena@example.com until=* by=me@example.com"}},
		"POST /redirects/{id}/end": {{"/redirects/rd_64af9ddf35/end", nil, "", "INFO redirect ended id=rd_64af9ddf35 by=me@example.com"}},
	}
	run := func(r *http.Request, want string) {
		t.Helper()
		log.take()
		do(srv, r.WithContext(context.WithValue(r.Context(), whoKey{}, "alice")))
		out := log.take()
		for line := range strings.SplitSeq(out, "\n") {
			if matchLine(line, want+" user=alice") {
				return
			}
		}
		t.Errorf("%s %s: want %q, logged:\n%s", r.Method, r.URL, want, out)
	}
	for _, rt := range srv.routes() {
		if !strings.HasPrefix(rt.pattern, "POST ") {
			continue
		}
		if len(cases[rt.pattern]) == 0 {
			t.Errorf("%s: no case, is it logged?", rt.pattern)
		}
		for _, c := range cases[rt.pattern] {
			pd.status = c.status
			run(postForm(c.path, c.form), c.want)
		}
	}

	// The page's own switches are links: logged once, when they change.
	for path, want := range map[string]string{
		"/?groups=rows": "INFO group mode changed groups=rows",
		"/?size=50":     "INFO page size changed rows=50",
		"/?sched=S1":    "INFO on-call schedule changed schedule=S1",
	} {
		run(httptest.NewRequest(http.MethodGet, path, nil), want)
		r := httptest.NewRequest(http.MethodGet, path, nil)
		do(srv, r.WithContext(context.WithValue(r.Context(), whoKey{}, "alice")))
		if out := log.take(); strings.Contains(out, "changed") {
			t.Errorf("%s again: logged %s", path, out)
		}
	}
}

// matchLine compares a line with a pattern where * stands for any text.
func matchLine(line, pattern string) bool {
	parts := strings.Split(pattern, "*")
	if !strings.HasPrefix(line, parts[0]) {
		return false
	}
	line = line[len(parts[0]):]
	for i, p := range parts[1:] {
		at := strings.Index(line, p)
		if i == len(parts)-2 {
			return strings.HasSuffix(line, p)
		}
		if at < 0 {
			return false
		}
		line = line[at+len(p):]
	}
	return line == ""
}
