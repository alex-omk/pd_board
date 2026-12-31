package board

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"pdboard/internal/groups"
	"pdboard/internal/pagerduty"
)

// resolvedSample: three incidents resolved in the last 24 hours, the last
// resolved first.
func resolvedSample() []pagerduty.Incident {
	inc := func(id, title, urgency, by string, created, resolved time.Duration) pagerduty.Incident {
		i := pagerduty.Incident{ID: id, Title: title, Status: pagerduty.StatusResolved, Urgency: urgency, CreatedAt: now.Add(-created), ResolvedAt: new(now.Add(-resolved))}
		if by != "" {
			i.LastStatusChangeBy = &pagerduty.Reference{Summary: by}
		}
		return i
	}
	return []pagerduty.Incident{
		inc("R1", "API slow", "high", "alice", 2*time.Hour, 45*time.Minute),
		inc("R2", "Disk 91% on logs-2", "low", "Disk monitor", 90*time.Minute, 68*time.Minute),
		inc("R3", "Disk 99% on logs-1", "high", "", 30*time.Hour, 20*time.Hour),
	}
}

func diskGroup(t *testing.T) groups.Group {
	t.Helper()
	g, err := groups.Restore("aaaaaaaa", "Disk", "disk*", now)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func resolvedPage(query string, gl []groups.Group) pageData {
	q, _ := url.ParseQuery("view=resolved&" + query)
	return buildPage(Snapshot{Incidents: resolvedSample(), UpdatedAt: now}, gl, q, assigneeFilter{}, 30*time.Second, time.UTC, now)
}

func TestResolvedPage(t *testing.T) {
	gl := []groups.Group{diskGroup(t)}
	for _, c := range []struct{ query, titles, counts string }{
		{"", "API slow", "all=1 high=2 low=1 g-aaaaaaaa=2"},
		{"tab=high", "API slow|Disk 99% on logs-1", "all=1 high=2 low=1 g-aaaaaaaa=2"},
		{"tab=low", "Disk 91% on logs-2", "all=1 high=2 low=1 g-aaaaaaaa=2"},
		{"tab=g-aaaaaaaa", "Disk 91% on logs-2|Disk 99% on logs-1", "all=1 high=2 low=1 g-aaaaaaaa=2"},
		{"tab=acknowledged", "API slow", "all=1 high=2 low=1 g-aaaaaaaa=2"}, // no such tab here
		{"tab=high&sort=created&dir=asc", "Disk 99% on logs-1|API slow", "all=1 high=2 low=1 g-aaaaaaaa=2"},
		// Nobody named goes last either way.
		{"groups=rows&sort=resolver&dir=desc", "Disk 91% on logs-2|Disk 99% on logs-1|API slow", "all=3 high=2 low=1"},
	} {
		d := resolvedPage(c.query, gl)
		if got := titles(d); got != c.titles {
			t.Errorf("%q: rows %q, want %q", c.query, got, c.titles)
		}
		if got := afTabCounts(d); got != c.counts {
			t.Errorf("%q: tabs %q, want %q", c.query, got, c.counts)
		}
		for _, tv := range d.Tabs {
			if tv.HighN != 0 {
				t.Errorf("%q: tab %s is red, but nothing on it is open", c.query, tv.Label)
			}
		}
	}

	// Both say how many there are when no tab lists them all.
	if d := resolvedPage("tab=low", gl); !d.ShowInAll || d.InAll != 3 {
		t.Errorf("header: %v, %d", d.ShowInAll, d.InAll)
	}
	if resolvedPage("", nil).ShowInAll || resolvedPage("groups=rows", gl).ShowInAll {
		t.Error("the tab All has the number already")
	}

	r := resolvedPage("", nil).Rows
	if len(r) != 3 || r[0].Resolved != "2026-11-19 11:15" || r[0].ResolvedAfter != "after 1h 15m" || r[0].ResolvedBy != "alice" || r[2].ResolvedBy != "" {
		t.Errorf("rows %+v", r)
	}
	if r[0].GroupPattern != "" {
		t.Error("resolved rows must not offer Group")
	}
	if d := resolvedPage("tab=high", gl); d.Rows[1].InGroup != "Disk" || d.Rows[1].InGroupURL != "/?tab=g-aaaaaaaa&view=resolved" {
		t.Errorf("group link %q %q", d.Rows[1].InGroup, d.Rows[1].InGroupURL)
	}

	gv := resolvedPage("groups=rows", gl).Items[1].Group
	if gv == nil || gv.HasHigh || gv.ResolvedBy != "Disk monitor" || gv.Latest != "latest 1h 30m ago" || gv.LatestResolved != "latest 1h 8m ago" {
		t.Errorf("group row %+v", gv)
	}
	all, _ := groups.Restore("bbbbbbbb", "All", "*i*", now)
	if gv := resolvedPage("groups=rows", []groups.Group{all}).Items[0].Group; gv == nil || gv.ResolvedBy != "alice +1" {
		t.Errorf("two resolvers: %+v", gv)
	}
}

func TestResolvedLinks(t *testing.T) {
	d := resolvedPage("days=7&tab=high&sort=urgency&dir=asc", nil)
	if d.Self != "/?days=7&dir=asc&sort=urgency&tab=high&view=resolved" {
		t.Errorf("self %s", d.Self)
	}
	// The other side starts in its own order; the tab stays.
	if d.OpenURL != "/?tab=high" || d.ResolvedURL != "/?tab=high&view=resolved" {
		t.Errorf("switch %s %s", d.OpenURL, d.ResolvedURL)
	}
	var periods []string
	for _, p := range d.Periods {
		s := p.Label + " " + p.URL
		if p.On {
			s = "*" + s
		}
		periods = append(periods, s)
	}
	want := "24 hours /?dir=asc&sort=urgency&tab=high&view=resolved" +
		"|*7 days /?days=7&dir=asc&sort=urgency&tab=high&view=resolved" +
		"|30 days /?days=30&dir=asc&sort=urgency&tab=high&view=resolved"
	if got := strings.Join(periods, "|"); got != want {
		t.Errorf("periods\n%s\nwant\n%s", got, want)
	}
	var heads []string
	for _, h := range d.Headers {
		heads = append(heads, h.Label)
	}
	if got := strings.Join(heads, "|"); got != "Urgency|Title|Created|Resolved|Resolved by" {
		t.Errorf("headers %s", got)
	}
	// Bad values: the open board, the default period, the view's own order.
	for query, self := range map[string]string{
		"view=closed":                  "/",
		"view=resolved&days=3":         "/?view=resolved",
		"view=resolved&sort=assignee":  "/?view=resolved",
		"sort=resolved":                "/",
		"view=resolved&groups=rows":    "/?groups=rows&view=resolved",
		"days=7":                       "/",
		"view=resolved&sort=resolved":  "/?view=resolved",
		"view=resolved&days=30&page=1": "/?days=30&view=resolved",
	} {
		if d := page(Snapshot{UpdatedAt: now}, query); d.Self != self {
			t.Errorf("%s: self %s, want %s", query, d.Self, self)
		}
	}
}

// fakeResolved answers with list for incidents created in the period and with
// earlier for those created before it, or with their errors, after the delays.
type fakeResolved struct {
	mu                  sync.Mutex
	calls               int // fetches; each asks for both parts
	teams               []string
	since               time.Time
	created             []pagerduty.TimeRange // both parts
	list, earlier       []pagerduty.Incident
	err, earlierErr     error
	delay, earlierDelay time.Duration
}

func (f *fakeResolved) ListResolvedIncidents(ctx context.Context, teams []string, since time.Time, created []pagerduty.TimeRange) ([]pagerduty.Incident, bool, error) {
	f.mu.Lock()
	list, err, delay := f.earlier, f.earlierErr, f.earlierDelay
	if created[0].Until.After(since) {
		f.calls++
		f.teams, f.since = teams, since
		list, err, delay = f.list, f.err, f.delay
	}
	f.created = append(f.created, created...)
	f.mu.Unlock()
	select {
	case <-time.After(delay):
		return list, false, err
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
}

func (f *fakeResolved) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeResolved) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func ids(s Snapshot) string {
	var out []string
	for _, inc := range s.Incidents {
		out = append(out, inc.ID)
	}
	return strings.Join(out, " ")
}

func TestResolvedCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sample := resolvedSample()
		f := &fakeResolved{list: sample[:2], earlier: sample[1:]}
		c := NewResolvedCache(f, slog.New(slog.DiscardHandler))
		get := func() Snapshot { return c.Get(t.Context(), []string{"T1"}, 7, time.Second) }
		calls := func(want int, when string) {
			t.Helper()
			synctest.Wait()
			if n := f.count(); n != want {
				t.Fatalf("%s: %d fetches, want %d", when, n, want)
			}
		}

		start := time.Now()
		if s := get(); ids(s) != "R1 R2 R3" || !s.UpdatedAt.Equal(start) || s.Pending || s.Partial {
			t.Fatalf("first load: %+v", s)
		}
		from := start.Add(-7 * day)
		if len(f.teams) != 1 || f.teams[0] != "T1" || !f.since.Equal(from) {
			t.Errorf("asked for %v since %v", f.teams, f.since)
		}
		// Every moment of the half year before the period and of the period is
		// asked for once, in small ranges.
		slices.SortFunc(f.created, func(a, b pagerduty.TimeRange) int { return a.Since.Compare(b.Since) })
		at := from.Add(-resolvedBack)
		for _, r := range f.created {
			if !r.Since.Equal(at) || r.Until.Sub(r.Since) > earlierRange {
				t.Errorf("range %v – %v, want from %v", r.Since, r.Until, at)
			}
			at = r.Until
		}
		if !at.Equal(start) {
			t.Errorf("ranges end at %v", at)
		}
		get()
		calls(1, "fresh")
		c.Get(t.Context(), nil, 7, time.Second)
		c.Get(t.Context(), []string{"T1"}, 1, time.Second)
		calls(3, "other teams, other period")

		// Older than a minute: shown at once, fetched again behind it.
		time.Sleep(resolvedTTL)
		f.set(func() { f.list = sample[1:2] })
		if s := get(); ids(s) != "R1 R2 R3" || s.Pending {
			t.Errorf("a stale list must be shown at once: %s", ids(s))
		}
		calls(4, "stale")
		if s := get(); ids(s) != "R2 R3" {
			t.Errorf("after the background fetch: %s", ids(s))
		}

		// After a break the page waits for the new list.
		time.Sleep(resolvedTTL + resolvedGrace)
		f.set(func() { f.list = sample[:1] })
		if s := get(); ids(s) != "R1 R2 R3" || s.Pending {
			t.Errorf("after a break: %s", ids(s))
		}
		calls(5, "after a break")

		// An error keeps the list and is retried sooner.
		time.Sleep(resolvedTTL + resolvedGrace)
		f.set(func() { f.err = errors.New("boom") })
		if s := get(); ids(s) != "R1 R2 R3" || s.Err == nil || s.ErrAt.IsZero() || s.Pending {
			t.Errorf("after an error: %+v", s)
		}
		calls(6, "error")
		get()
		calls(6, "error just now")
		time.Sleep(cacheErrorTTL)
		f.set(func() { f.err = nil })
		get()
		calls(7, "error retried")
		if s := get(); s.Err != nil {
			t.Errorf("the error must be gone: %v", s.Err)
		}

		// The older part fails: what was known of it stays, and the page says so.
		time.Sleep(resolvedTTL + resolvedGrace)
		f.set(func() { f.list, f.earlier, f.earlierErr = sample[:1], nil, errors.New("boom") })
		c.mu.Lock()
		c.list([]string{"T1"}, 7).snap.Incidents = []pagerduty.Incident{sample[1], sample[2], {ID: "OLD", Status: pagerduty.StatusResolved, CreatedAt: time.Now().Add(-9 * day), ResolvedAt: new(time.Now().Add(-6 * day))}}
		c.mu.Unlock()
		if s := get(); ids(s) != "R1 OLD" || !s.Partial || s.Pending || s.Err != nil || s.loadNote() == "" {
			t.Errorf("without the older part: %s, %+v", ids(s), s)
		}
		f.set(func() { f.earlier, f.earlierErr = sample[1:], nil })

		// The Refresh button.
		n := f.count()
		c.Refresh(t.Context(), []string{"T1"}, 7, refreshMinAge, time.Second)
		calls(n, "refreshed a moment ago")
		time.Sleep(refreshMinAge + time.Second)
		if s := c.Refresh(t.Context(), []string{"T1"}, 7, refreshMinAge, time.Second); !s.UpdatedAt.Equal(time.Now()) || s.Partial {
			t.Errorf("refreshed at %v", s.UpdatedAt)
		}
		calls(n+1, "refresh")

		// Lists nobody opens are forgotten.
		time.Sleep(resolvedKeep + time.Second)
		get()
		if len(c.lists) != 1 {
			t.Errorf("%d lists kept", len(c.lists))
		}
	})
}

// PagerDuty takes long: pages open at once with what there is, share one fetch
// and learn when the list is complete.
func TestResolvedCacheSlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sample := resolvedSample()
		f := &fakeResolved{list: sample[1:2], earlier: sample[2:], delay: 10 * time.Second, earlierDelay: 25 * time.Second}
		c := NewResolvedCache(f, slog.New(slog.DiscardHandler))
		start := time.Now()
		took := func(want time.Duration, what string) {
			t.Helper()
			if d := time.Since(start); d != want {
				t.Errorf("%s after %v, want %v", what, d, want)
			}
		}
		get := func(limit time.Duration) Snapshot { return c.Get(t.Context(), nil, 1, limit) }

		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				if s := get(resolvedPageWait); !s.UpdatedAt.IsZero() || !s.Pending {
					t.Errorf("nothing is loaded yet: %+v", s)
				}
			})
		}
		wg.Wait()
		took(resolvedPageWait, "the empty page")

		// The page asks when there is something to show.
		if s := c.Any(t.Context(), nil, 1, time.Minute); ids(s) != "R2" || !s.Pending || !s.Partial || s.loadNote() != "Loading the rest…" {
			t.Errorf("the first part: %s, %+v", ids(s), s)
		}
		took(10*time.Second, "the first part")

		// Resolved on the board meanwhile: on the list at once and after the fetch.
		c.Add(sample[0])
		if s := get(0); ids(s) != "R2 R1" {
			t.Errorf("after a resolve: %s", ids(s))
		}
		if s := get(time.Minute); ids(s) != "R2 R3 R1" || s.Pending || s.Partial {
			t.Errorf("the whole list: %s, %+v", ids(s), s)
		}
		took(25*time.Second, "the whole list")
		if f.count() != 1 {
			t.Errorf("%d fetches", f.count())
		}

		// It took long, so it isn't fetched again every minute.
		time.Sleep(2 * resolvedTTL)
		get(0)
		synctest.Wait()
		if f.count() != 1 {
			t.Error("a slow list must be kept longer")
		}
		// After a break: the old list right away, marked as such.
		time.Sleep(resolvedMaxTTL + resolvedGrace)
		start = time.Now()
		if s := get(resolvedPageWait); ids(s) != "R2 R3 R1" || !s.Pending || s.loadNote() != "Updating…" {
			t.Errorf("after a break: %s, %+v", ids(s), s)
		}
		took(resolvedPageWait, "the old list")
		if s := get(time.Minute); s.Pending || ids(s) != "R2 R3" {
			t.Errorf("updated: %s", ids(s))
		}

		// No answer at all: an error the user understands, in a minute.
		f.set(func() { f.delay, f.earlierDelay = time.Hour, time.Hour })
		start = time.Now()
		if s := c.Any(t.Context(), nil, 30, time.Hour); !errors.Is(s.Err, errResolvedSlow) || !s.UpdatedAt.IsZero() || s.Pending {
			t.Errorf("no answer: %+v", s)
		}
		took(recentTimeout, "the error")
	})
}

// An incident resolved on the board goes on the lists it belongs to, once.
func TestResolvedAdd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeResolved{}
		c := NewResolvedCache(f, slog.New(slog.DiscardHandler))
		get := func(teams []string) string { return ids(c.Get(t.Context(), teams, 1, time.Second)) }
		get(nil)
		get([]string{"T1"})
		get([]string{"T2"})
		inc := pagerduty.Incident{ID: "A", Status: pagerduty.StatusTriggered, CreatedAt: time.Now().Add(-time.Hour), Teams: []pagerduty.Reference{{ID: "T1"}}}
		c.Add(inc)
		c.Add(inc)
		if a, b, d := get(nil), get([]string{"T1"}), get([]string{"T2"}); a != "A" || b != "A" || d != "" {
			t.Errorf("lists %q %q %q", a, b, d)
		}
		if s := c.Get(t.Context(), nil, 1, 0).Incidents[0]; s.Status != pagerduty.StatusResolved || !s.ResolvedTime().Equal(time.Now()) {
			t.Errorf("added as %+v", s)
		}
		// PagerDuty lists it a little later; until then it must not vanish.
		time.Sleep(5 * time.Second)
		c.Refresh(t.Context(), nil, 1, 0, time.Second)
		if got := get(nil); got != "A" {
			t.Errorf("after a refresh: %q", got)
		}
		f.set(func() { f.list = []pagerduty.Incident{inc} })
		time.Sleep(time.Second)
		c.Refresh(t.Context(), nil, 1, 0, time.Second)
		if got := get(nil); got != "A" {
			t.Errorf("listed by PagerDuty too: %q", got)
		}
		// It was reopened: PagerDuty's list wins after a while.
		f.set(func() { f.list = nil })
		time.Sleep(time.Minute)
		c.Refresh(t.Context(), nil, 1, 0, time.Second)
		if got := get(nil); got != "" {
			t.Errorf("a minute later: %q", got)
		}
		// Found to be resolved long ago: not one of the last 24 hours.
		c.Add(pagerduty.Incident{ID: "B", Status: pagerduty.StatusResolved, ResolvedAt: new(time.Now().Add(-2 * day))})
		if got := get(nil); got != "" {
			t.Errorf("resolved two days ago: %q", got)
		}
		(*ResolvedCache)(nil).Add(inc) // no resolved lists on this board
	})
}

func TestResolvedBoard(t *testing.T) {
	srv, st := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	srv.Actions = &fakeActions{}
	get := func(path string) string {
		t.Helper()
		rec, html := do(srv, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, html)
		}
		return html
	}
	if html := get("/?view=resolved"); strings.Contains(html, "board-view") || !strings.Contains(html, "DB down") {
		t.Error("without a resolved list there is only the open board")
	}

	f := &fakeResolved{list: resolvedSample()}
	srv.Resolved = NewResolvedCache(f, slog.New(slog.DiscardHandler))
	html := get("/")
	if !strings.Contains(html, `href="/?view=resolved" class="seg-opt">Resolved`) || strings.Contains(html, "Resolved in") || strings.Contains(html, "API slow") {
		t.Error("the open board has the switch and nothing resolved")
	}
	if f.count() != 0 {
		t.Error("the open board must not fetch resolved incidents")
	}

	st.assignees = `[{"id":"none"}]` // filters the open ones only
	html = get("/?view=resolved&days=7")
	for _, want := range []string{
		"<title>PD Board · Resolved · All</title>", `data-view="resolved"`,
		`href="/" class="seg-opt">Open`, `class="seg-opt on" aria-current="true">7 days`,
		"API slow", "Disk 91% on logs-2", "Disk 99% on logs-1", "2026-11-19 13:15", "after 1h 15m", "<span>alice</span>", "<span>—</span>",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("resolved board: missing %q", want)
		}
	}
	for _, not := range []string{"DB down", "act-ack", "act-resolve", "act-reassign", "row-select", "group-btn", "af-btn", "tab-acknowledged", "Unassigned", "bulk-bar", "board-total"} {
		if strings.Contains(html, not) {
			t.Errorf("resolved board: must not have %q", not)
		}
	}
	if html := get("/?view=resolved&groups=rows"); strings.Contains(html, "group-row\"") {
		t.Error("no groups yet")
	}
	// Groups are shown, but created, changed and deleted on the open board only.
	disk, _ := st.Add("Disk", "disk*")
	changes := []string{"group-edit", "group-btn", "group-pop-tpl", "/groups/", "Ungroup<", "group-act"}
	for path, wants := range map[string][]string{
		"/?view=resolved&groups=rows":                  {`data-group-row="` + disk.ID + `"`, "latest 1h 8m ago", "Disk monitor"},
		"/?view=resolved&groups=tabs&tab=high":         {`data-tab-key="g-` + disk.ID + `" title="Pattern: disk*"`, "act-ingroup", `title="Incidents resolved in the last 24 hours, in all tabs"><span class="board-n">3</span> <span class="muted">resolved</span>`},
		"/?view=resolved&groups=tabs&tab=g-" + disk.ID: {"Disk 99% on logs-1"},
	} {
		html := get(path)
		for _, want := range wants {
			if !strings.Contains(html, want) {
				t.Errorf("%s: missing %q", path, want)
			}
		}
		for _, not := range changes {
			if strings.Contains(html, not) {
				t.Errorf("%s: must not have %q", path, not)
			}
		}
	}
	st.assignees = ""
	if html := get("/?groups=tabs&tab=g-" + disk.ID); !strings.Contains(html, `<span class="muted">open</span>`) || !strings.Contains(html, "group-edit") || !strings.Contains(html, "group-pop-tpl") || !strings.Contains(html, "/groups/"+disk.ID+"/delete") {
		t.Error("the open board must keep the group's buttons")
	}
	st.items, st.mode = nil, modeTabs

	// Refresh asks PagerDuty for the list the page shows.
	n := f.count()
	time.Sleep(time.Millisecond)
	srv.Resolved.now = func() time.Time { return time.Now().Add(refreshMinAge) }
	if rec, _ := do(srv, postForm("/refresh", url.Values{"back": {"/?view=resolved&days=7"}})); rec.Header().Get("Location") != "/?view=resolved&days=7" || f.count() != n+1 {
		t.Errorf("refresh: %s, %d fetches", rec.Header().Get("Location"), f.count()-n)
	}
	do(srv, postForm("/refresh", url.Values{"back": {"/"}}))
	if f.count() != n+1 {
		t.Error("refreshing the open board must not fetch resolved incidents")
	}

	// PagerDuty is slow: the page comes without the list and asks for it.
	gone := func(path string) string {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		rec, html := do(srv, httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, html)
		}
		return html
	}
	slow := &fakeResolved{list: resolvedSample(), delay: time.Hour}
	srv.Resolved = NewResolvedCache(slow, slog.New(slog.DiscardHandler))
	html = gone("/?view=resolved&days=7")
	for _, want := range []string{"Loading resolved incidents from PagerDuty…", "Resolved in", `data-ready="/resolved/ready?any=1&amp;days=7"`, `<span class="count">…</span>`} {
		if !strings.Contains(html, want) {
			t.Errorf("loading page: missing %q", want)
		}
	}
	if got := gone("/resolved/ready?days=7&any=1"); !strings.Contains(got, `"ready":false`) {
		t.Errorf("not ready yet: %s", got)
	}
	// Only a part of it is here.
	slow = &fakeResolved{list: resolvedSample(), earlierDelay: time.Hour}
	srv.Resolved = NewResolvedCache(slow, slog.New(slog.DiscardHandler))
	if got := get("/resolved/ready?days=7&any=1"); !strings.Contains(got, `"ready":true`) {
		t.Errorf("a part is ready: %s", got)
	}
	html = gone("/?view=resolved&days=7")
	if !strings.Contains(html, "API slow") || !strings.Contains(html, "Loading the rest…") || !strings.Contains(html, `data-ready="/resolved/ready?days=7"`) {
		t.Error("the page must show the part and wait for the rest")
	}
	if got := gone("/resolved/ready?days=7"); !strings.Contains(got, `"ready":false`) {
		t.Errorf("the rest isn't ready: %s", got)
	}

	f.set(func() { f.list = nil })
	srv.Resolved = NewResolvedCache(f, slog.New(slog.DiscardHandler))
	if html := get("/?view=resolved&days=30"); !strings.Contains(html, "Nothing here was resolved in the last 30 days.") || strings.Contains(html, "data-ready") {
		t.Error("empty resolved board")
	}
	if got := get("/resolved/ready?days=30"); !strings.Contains(got, `"ready":true`) {
		t.Errorf("an empty list is ready too: %s", got)
	}
	f.set(func() { f.err = errors.New("boom") })
	if html := get("/?view=resolved"); !strings.Contains(html, "PagerDuty refresh failed") || !strings.Contains(html, "No data yet.") {
		t.Error("PagerDuty's error must be shown")
	}
}

// A form's back that isn't a URL means the board, not a crash.
func TestBadBack(t *testing.T) {
	srv, st := newBoard(t, Snapshot{UpdatedAt: now}, &fakeFetcher{})
	rec, _ := do(srv, postForm("/groups", url.Values{"name": {"Disk"}, "pattern": {"disk*"}, "back": {"/?\x01"}}))
	id := st.list()[0].ID
	if got := rec.Header().Get("Location"); got != "/?tab=g-"+id {
		t.Errorf("create: %d %s", rec.Code, got)
	}
	rec, _ = do(srv, postForm("/groups/"+id+"/delete", url.Values{"back": {"/?\x01"}}))
	if got := rec.Header().Get("Location"); got != "/" {
		t.Errorf("delete: %d %s", rec.Code, got)
	}
}

// An incident resolved on the open board is on the Resolved side right away.
func TestResolveAddsToResolved(t *testing.T) {
	a, _ := newTestActions(&fakeStatusClient{status: pagerduty.StatusTriggered})
	a.resolved = NewResolvedCache(&fakeResolved{}, slog.New(slog.DiscardHandler))
	list := func() string { return ids(a.resolved.Get(t.Context(), nil, 1, 10*time.Second)) }
	list()
	if err := a.Acknowledge(t.Context(), "A"); err != nil || list() != "" {
		t.Fatalf("acknowledge: %v, %q", err, list())
	}
	if err := a.Resolve(t.Context(), "A"); err != nil || list() != "A" {
		t.Fatalf("resolve: %v, %q", err, list())
	}
}
