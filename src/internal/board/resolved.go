package board

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"pdboard/internal/pagerduty"
)

// The board shows open incidents, or (the Open | Resolved switch) the ones
// resolved in the last 24 hours, 7 or 30 days. Nothing polls those: a list is
// fetched when somebody opens it, and kept while pages show it.

// viewSel is what a page lists: open incidents, or with days set those
// resolved in the last days.
type viewSel struct{ days int }

const viewResolved = "resolved"

// resolvedPeriods are the days to choose from; the first is the default.
var resolvedPeriods = []int{1, 7, 30}

func (v viewSel) resolved() bool { return v.days > 0 }

// parseView reads ?view=resolved&days=7.
func parseView(q url.Values) viewSel {
	if q.Get("view") != viewResolved {
		return viewSel{}
	}
	return viewSel{days: parseDays(q)}
}

func parseDays(q url.Values) int {
	if n, err := strconv.Atoi(q.Get("days")); err == nil && slices.Contains(resolvedPeriods, n) {
		return n
	}
	return resolvedPeriods[0]
}

// addTo puts the view in a board URL's query; the open board needs nothing.
func (v viewSel) addTo(q url.Values) {
	if !v.resolved() {
		return
	}
	q.Set("view", viewResolved)
	if v.days != resolvedPeriods[0] {
		q.Set("days", strconv.Itoa(v.days))
	}
}

func periodLabel(days int) string {
	if days == 1 {
		return "24 hours"
	}
	return strconv.Itoa(days) + " days"
}

// ResolvedLister lists resolved incidents (the PagerDuty client).
type ResolvedLister interface {
	ListResolvedIncidents(ctx context.Context, teamIDs []string, since time.Time, created []pagerduty.TimeRange) (list []pagerduty.Incident, more bool, err error)
}

// PagerDuty finds resolved incidents by when they were created, and going
// through all of a team's history takes it minutes. So a list is made of two
// parts, asked for in ranges small enough to be quick: incidents created in
// the period, and those created up to resolvedBack before it that were still
// open when it began.
const (
	day          = 24 * time.Hour
	resolvedBack = 180 * day
	recentRange  = 7 * day
	earlierRange = 30 * day

	recentTimeout  = time.Minute
	earlierTimeout = 45 * time.Second
)

const (
	// A list is fetched again when it's older than resolvedTTL, or than ten
	// times what fetching it took (up to resolvedMaxTTL). For resolvedGrace
	// after that pages show it as it is, so the auto-refresh doesn't wait for
	// PagerDuty.
	resolvedTTL    = time.Minute
	resolvedMaxTTL = 5 * time.Minute
	resolvedGrace  = 2 * time.Minute
	// A page waits this long for a list, then it opens with what there is and
	// loads itself again when GET /resolved/ready says that the list is here.
	resolvedPageWait    = 2 * time.Second
	resolvedReadyWait   = 8 * time.Second // less than a shutdown waits for requests
	resolvedRefreshWait = 20 * time.Second
	// resolvedKeep: lists nobody has opened for this long are forgotten.
	resolvedKeep = 15 * time.Minute
	// A list fetched up to this long after an incident was resolved on the
	// board may still lack it.
	resolvedLag = 30 * time.Second
)

var errResolvedSlow = errors.New("PagerDuty didn't answer in time")

// ResolvedCache keeps the resolved lists of one credential, by teams and
// period.
type ResolvedCache struct {
	f   ResolvedLister
	log *slog.Logger
	now func() time.Time

	mu    sync.Mutex
	lists map[resolvedKey]*resolvedList
	added []addedIncident // resolved on the board just now
}

type resolvedKey struct {
	teams string // teamKey; "*" = every team
	days  int
}

type resolvedList struct {
	teamIDs []string
	days    int
	snap    Snapshot
	tried   time.Time     // when the last fetch ended, well or not
	ttl     time.Duration // how long its result is good for
	used    time.Time     // when a page last asked for the list
	loading bool
	news    chan struct{} // closed when snap changes
}

type addedIncident struct {
	inc pagerduty.Incident
	at  time.Time
}

func NewResolvedCache(f ResolvedLister, log *slog.Logger) *ResolvedCache {
	return &ResolvedCache{f: f, log: log, now: time.Now, lists: map[resolvedKey]*resolvedList{}}
}

// good: pages can show the list as it is. c.mu is held.
func (c *ResolvedCache) good(l *resolvedList) bool {
	return !l.tried.IsZero() && c.now().Sub(l.tried) < l.ttl+resolvedGrace
}

// Get returns the incidents of the given teams (nil = all) resolved in the
// last days, waiting up to limit for PagerDuty. If the list isn't ready by
// then, Pending is set and it's what there is so far (UpdatedAt is zero while
// that is nothing).
func (c *ResolvedCache) Get(ctx context.Context, teamIDs []string, days int, limit time.Duration) Snapshot {
	return c.wait(ctx, teamIDs, days, limit, c.good)
}

// Any is Get for a page that has nothing to show yet: it doesn't wait for the
// whole list once there is a part.
func (c *ResolvedCache) Any(ctx context.Context, teamIDs []string, days int, limit time.Duration) Snapshot {
	return c.wait(ctx, teamIDs, days, limit, func(l *resolvedList) bool {
		return c.good(l) || !l.snap.UpdatedAt.IsZero()
	})
}

// Refresh is Get for the Refresh button: only a list fetched after the click,
// or at most minAge before it, is good enough.
func (c *ResolvedCache) Refresh(ctx context.Context, teamIDs []string, days int, minAge, limit time.Duration) Snapshot {
	oldest := c.now().Add(-minAge)
	return c.wait(ctx, teamIDs, days, limit, func(l *resolvedList) bool {
		if l.tried.Before(oldest) {
			c.fetch(l)
			return false
		}
		return true
	})
}

// Add puts an incident that was resolved on the board on the lists, without
// waiting for PagerDuty to list it.
func (c *ResolvedCache) Add(inc pagerduty.Incident) {
	if c == nil || inc.ID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	inc.Status = pagerduty.StatusResolved
	if inc.ResolvedTime().IsZero() {
		inc.ResolvedAt = &now
	}
	c.added = slices.DeleteFunc(c.added, func(a addedIncident) bool {
		return a.inc.ID == inc.ID || now.Sub(a.at) > recentTimeout+earlierTimeout+resolvedLag
	})
	c.added = append(c.added, addedIncident{inc, now})
	for _, l := range c.lists {
		if !l.snap.UpdatedAt.IsZero() {
			l.snap.Incidents = c.withAdded(l, l.snap.Incidents, now)
		}
	}
}

// withAdded is list with the incidents resolved on the board since a time,
// where it lacks them; list itself isn't changed. c.mu is held.
func (c *ResolvedCache) withAdded(l *resolvedList, list []pagerduty.Incident, since time.Time) []pagerduty.Incident {
	has := make(map[string]bool, len(list))
	for _, inc := range list {
		has[inc.ID] = true
	}
	list = slices.Clip(list)
	for _, a := range c.added {
		old := c.now().Sub(a.inc.ResolvedTime()) > time.Duration(l.days)*day // it had been resolved long before
		if !a.at.Before(since) && !has[a.inc.ID] && !old && inTeams(a.inc, l.teamIDs) {
			list = append(list, a.inc)
		}
	}
	return list
}

// wait returns the list once it's enough, or what there is after limit; it
// starts a fetch if the list is due for one. enough runs under c.mu.
func (c *ResolvedCache) wait(ctx context.Context, teamIDs []string, days int, limit time.Duration, enough func(*resolvedList) bool) Snapshot {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		c.mu.Lock()
		l := c.list(teamIDs, days)
		if l.tried.IsZero() || c.now().Sub(l.tried) >= l.ttl {
			c.fetch(l)
		}
		done := enough(l)
		snap, news := l.snap, l.news
		snap.Pending = !c.good(l)
		c.mu.Unlock()
		if done || ctx.Err() != nil {
			return snap
		}
		select {
		case <-news:
		case <-ctx.Done():
		}
	}
}

// list is the entry for the teams and the period, made if needed; c.mu is held.
func (c *ResolvedCache) list(teamIDs []string, days int) *resolvedList {
	now := c.now()
	for k, l := range c.lists {
		if !l.loading && now.Sub(l.used) > resolvedKeep {
			delete(c.lists, k)
		}
	}
	key := resolvedKey{teams: "*", days: days}
	if teamIDs != nil {
		key.teams = teamKey(teamIDs)
	}
	l := c.lists[key]
	if l == nil {
		l = &resolvedList{teamIDs: teamIDs, days: days, news: make(chan struct{})}
		c.lists[key] = l
	}
	l.used = now
	return l
}

// publish shows a new state of the list to whoever waits for it.
func (c *ResolvedCache) publish(l *resolvedList, change func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	change()
	close(l.news)
	l.news = make(chan struct{})
}

// fetch loads the list in the background, unless that is under way already;
// c.mu is held.
func (c *ResolvedCache) fetch(l *resolvedList) {
	if l.loading {
		return
	}
	l.loading = true
	start, old := c.now(), l.snap
	from := start.Add(-time.Duration(l.days) * day)
	load := func(what string, timeout time.Duration, created []pagerduty.TimeRange) ([]pagerduty.Incident, bool, error) {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		list, more, err := c.f.ListResolvedIncidents(ctx, l.teamIDs, from, created)
		log := c.log.With("days", l.days, "created", what, "count", len(list), "took", c.now().Sub(start).Round(time.Millisecond))
		if err != nil {
			log.Error("load resolved incidents", "err", err)
			if errors.Is(err, context.DeadlineExceeded) {
				err = errResolvedSlow
			}
		} else {
			log.Info("loaded resolved incidents")
		}
		return list, more, err
	}
	go func() {
		var earlier []pagerduty.Incident
		var earlierMore bool
		var earlierErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			earlier, earlierMore, earlierErr = load("earlier", earlierTimeout, splitRange(from.Add(-resolvedBack), from, earlierRange))
		})
		recent, more, err := load("in the period", recentTimeout, splitRange(from, start, recentRange))
		if err == nil && old.UpdatedAt.IsZero() { // most of the list; better than nothing
			c.publish(l, func() {
				l.snap = Snapshot{Incidents: c.withAdded(l, recent, start.Add(-resolvedLag)), UpdatedAt: c.now(), More: more, Partial: true}
			})
		}
		wg.Wait()

		c.publish(l, func() {
			now := c.now()
			l.loading, l.tried = false, now
			l.ttl = min(max(resolvedTTL, 10*now.Sub(start)), resolvedMaxTTL)
			if err != nil { // as with the open ones, keep what there was
				l.snap.Err, l.snap.ErrAt, l.ttl = err, now, cacheErrorTTL
				return
			}
			if earlierErr != nil { // the last known ones are better than none
				for _, inc := range old.Incidents {
					if inc.CreatedAt.Before(from) && !inc.ResolvedTime().Before(from) {
						earlier = append(earlier, inc)
					}
				}
			}
			list := uniqueIncidents(recent, earlier)
			l.snap = Snapshot{Incidents: c.withAdded(l, list, start.Add(-resolvedLag)), UpdatedAt: now, More: more || earlierMore, Partial: earlierErr != nil}
		})
	}()
}

// splitRange cuts from–to into ranges of at most step, the latest first.
func splitRange(from, to time.Time, step time.Duration) []pagerduty.TimeRange {
	var out []pagerduty.TimeRange
	for to.After(from) {
		start := to.Add(-step)
		if start.Before(from) {
			start = from
		}
		out = append(out, pagerduty.TimeRange{Since: start, Until: to})
		to = start
	}
	return out
}

// uniqueIncidents joins lists, keeping an incident's first appearance.
func uniqueIncidents(lists ...[]pagerduty.Incident) []pagerduty.Incident {
	seen := map[string]bool{}
	var out []pagerduty.Incident
	for _, list := range lists {
		for _, inc := range list {
			if !seen[inc.ID] {
				seen[inc.ID] = true
				out = append(out, inc)
			}
		}
	}
	return out
}

// loadNote says next to the period what the list still lacks, "" = nothing.
func (s Snapshot) loadNote() string {
	switch {
	case s.UpdatedAt.IsZero(): // the page says so in place of the table
		return ""
	case s.Pending && s.Partial:
		return "Loading the rest…"
	case s.Pending:
		return "Updating…"
	case s.Partial:
		return "Couldn't load those created before this period"
	}
	return ""
}

// readyURL is what a page showing an unfinished list asks to learn when to
// load again; "" = the list is complete.
func (v viewSel) readyURL(s Snapshot) string {
	if !v.resolved() || !s.Pending {
		return ""
	}
	q := url.Values{"days": {strconv.Itoa(v.days)}}
	if s.UpdatedAt.IsZero() {
		q.Set("any", "1")
	}
	return "/resolved/ready?" + q.Encode()
}

// handleResolvedReady answers {"ready":true} once a page that shows resolved
// incidents should load again: the list is complete, or with any=1 (the page
// has nothing yet) there is a part of it or an error.
func (s *Server) handleResolvedReady(w http.ResponseWriter, r *http.Request) {
	if s.Resolved == nil {
		writeError(w, http.StatusNotFound, "Resolved incidents are not available")
		return
	}
	q := r.URL.Query()
	sel, _ := s.teamSelection(r.Context(), s.Settings(r))
	get, enough := s.Resolved.Get, func(s Snapshot) bool { return !s.Pending }
	if q.Get("any") != "" {
		get, enough = s.Resolved.Any, func(s Snapshot) bool { return !s.Pending || !s.UpdatedAt.IsZero() }
	}
	snap := get(r.Context(), sel.IDs, parseDays(q), resolvedReadyWait)
	writeJSON(w, http.StatusOK, map[string]bool{"ready": enough(snap)})
}
