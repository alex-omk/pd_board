package board

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"pdboard/internal/pagerduty"
)

// The on-call sidebar: who is on call now in one of the team's schedules,
// who is next, and a month calendar of shifts. On-call data changes rarely,
// so PagerDuty answers are cached per board (= per credential) for a few
// minutes.

const (
	onCallTTL      = 3 * time.Minute
	onCallErrorTTL = 30 * time.Second // retry failures sooner, but not on every page load
	onCallTimeout  = 6 * time.Second
	onCallAhead    = 90 * 24 * time.Hour // PagerDuty's limit for future on-calls
	nextWindow     = 14 * 24 * time.Hour // how far to look for "next"
	chipColors     = 6
)

// OnCallFetcher reads schedules, escalation policies, services and on-call
// shifts (the PagerDuty client).
type OnCallFetcher interface {
	ListSchedules(ctx context.Context, teamIDs []string) ([]pagerduty.Schedule, error)
	ListEscalationPolicies(ctx context.Context, teamIDs []string) ([]pagerduty.EscalationPolicy, error)
	ListServices(ctx context.Context, teamIDs []string) ([]pagerduty.Service, error)
	ListOnCalls(ctx context.Context, scheduleIDs, policyIDs []string, since, until time.Time) ([]pagerduty.OnCall, error)
}

// onCallSource is what the sidebar shows on-call for: a schedule, or an
// escalation policy when the team has no schedules (its levels page people
// directly).
type onCallSource struct {
	ID, Name, HTMLURL string
	Policy            bool
}

// OnCallCache caches on-call sources and ranges for one credential; cached
// answers are served at once and refreshed in the background (see swr).
type OnCallCache struct {
	f       OnCallFetcher
	log     *slog.Logger
	sources *swr[[]onCallSource]     // by team set
	oncalls *swr[[]pagerduty.OnCall] // by source and range
}

func NewOnCallCache(f OnCallFetcher, log *slog.Logger) *OnCallCache {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &OnCallCache{f: f, log: log,
		sources: newSWR[[]onCallSource](onCallTTL, onCallErrorTTL),
		oncalls: newSWR[[]pagerduty.OnCall](onCallTTL, onCallErrorTTL)}
}

// Sources lists what the sidebar can show for the teams (nil = all),
// schedules first. cachedOnly: errNotCached instead of asking PagerDuty.
func (c *OnCallCache) Sources(ctx context.Context, teamIDs []string, cachedOnly bool) ([]onCallSource, error) {
	return c.sources.get(ctx, teamKey(teamIDs), cachedOnly, func(ctx context.Context) ([]onCallSource, error) {
		return c.findSources(ctx, teamIDs)
	})
}

// teamKey is a cache key for a set of teams ("" = all).
func teamKey(teamIDs []string) string {
	ids := slices.Clone(teamIDs)
	slices.Sort(ids)
	return strings.Join(ids, ",")
}

// pickSource is the source the user chose in the sidebar, else the first.
func pickSource(sources []onCallSource, want string) onCallSource {
	for _, sc := range sources {
		if sc.ID == want {
			return sc
		}
	}
	return sources[0]
}

// findSources looks for the team's on-call:
//  1. the team's escalation policies (if none carry the team, the policies
//     of the team's services);
//  2. the schedules those policies page, plus schedules tagged with the team
//     (schedules rarely name their team, so the team filter alone finds none);
//  3. no schedules at all: the escalation policies themselves.
//
// For All teams (no team IDs): every schedule, else every escalation policy.
func (c *OnCallCache) findSources(ctx context.Context, teamIDs []string) ([]onCallSource, error) {
	var schedules, policies []onCallSource
	seen := map[string]bool{}
	addSchedule := func(id, name, url string) {
		if id != "" && !seen[id] {
			seen[id] = true
			schedules = append(schedules, onCallSource{ID: id, Name: name, HTMLURL: url})
		}
	}
	addPolicy := func(id, name, url string) {
		if id != "" && !seen["p:"+id] {
			seen["p:"+id] = true
			policies = append(policies, onCallSource{ID: id, Name: name, HTMLURL: url, Policy: true})
		}
	}

	// Policies and tagged schedules are independent: ask at the same time.
	var eps []pagerduty.EscalationPolicy
	var tagged []pagerduty.Schedule
	var epErr, tagErr error
	var wg sync.WaitGroup
	wg.Go(func() { eps, epErr = c.f.ListEscalationPolicies(ctx, teamIDs) })
	wg.Go(func() { tagged, tagErr = c.f.ListSchedules(ctx, teamIDs) })
	wg.Wait()
	var viaServices int
	if len(eps) == 0 && len(teamIDs) > 0 {
		svcs, err := c.f.ListServices(ctx, teamIDs)
		if err != nil {
			c.log.Warn("on-call: list team services", "err", err)
		}
		for _, s := range svcs {
			if s.EscalationPolicy.ID != "" && !seen["p:"+s.EscalationPolicy.ID] {
				viaServices++
				addPolicy(s.EscalationPolicy.ID, s.EscalationPolicy.Summary, s.EscalationPolicy.HTMLURL)
			}
		}
	}
	for _, ep := range eps {
		addPolicy(ep.ID, ep.Name, "")
		for _, rule := range ep.EscalationRules {
			for _, t := range rule.Targets {
				if t.Type == "schedule_reference" || t.Type == "schedule" {
					addSchedule(t.ID, t.Summary, t.HTMLURL)
				}
			}
		}
	}
	for _, s := range tagged {
		addSchedule(s.ID, cmpOr(s.Name, s.Summary), s.HTMLURL)
	}
	c.log.Info("on-call sources", "teams", teamIDs, "escalation_policies", len(eps), "policies_via_services", viaServices,
		"schedules", len(schedules), "tagged_schedules", len(tagged))

	if len(schedules) > 0 {
		return schedules, nil
	}
	if len(policies) > 0 {
		return policies, nil
	}
	if epErr != nil {
		return nil, epErr
	}
	return nil, tagErr
}

// OnCalls returns the on-calls of a source for a named range ("now" or a
// month); span gives the range at fetch time, so "now" keeps one cache entry
// that moves forward on each refresh.
func (c *OnCallCache) OnCalls(ctx context.Context, src onCallSource, rangeKey string, cachedOnly bool, span func() (time.Time, time.Time)) ([]pagerduty.OnCall, error) {
	key := strconv.FormatBool(src.Policy) + "|" + src.ID + "|" + rangeKey
	return c.oncalls.get(ctx, key, cachedOnly, func(ctx context.Context) ([]pagerduty.OnCall, error) {
		since, until := span()
		if src.Policy {
			return c.f.ListOnCalls(ctx, nil, []string{src.ID}, since, until)
		}
		return c.f.ListOnCalls(ctx, []string{src.ID}, nil, since, until)
	})
}

// --- view ---

type onCallView struct {
	Error       string // shown instead of the content
	Schedules   []scheduleOption
	Schedule    string // selected schedule's name
	ScheduleURL string // the schedule in PagerDuty
	Now         []onCallPerson
	Next        *onCallPerson
	Month       string
	PrevURL     string
	NextURL     string // empty past PagerDuty's 90 days
	Weeks       [][]calDay
	Legend      []legendItem
}

type scheduleOption struct {
	ID, Name, URL string
	Selected      bool
}

type onCallPerson struct {
	Name, Initials string
	Color          int
	Level          int
	Until, In      string // end of the shift, and how long until then
	From           string // "next": when the shift starts
}

type calDay struct {
	Day        int
	Out, Today bool // outside the month; today
	Chips      []calChip
	More       int
	Title      string // shifts of the day, for the tooltip
}

type calChip struct {
	Initials string
	Color    int
}

type legendItem struct {
	Name  string
	Color int
}

func initials(name string) string {
	var out []rune
	for _, w := range strings.Fields(name) {
		r := []rune(w)
		if len(r) > 0 && len(out) < 2 {
			out = append(out, r[0])
		}
	}
	return strings.ToUpper(string(out))
}

// colorOf gives each user a stable colour, the same on every month.
func colorOf(userID string) int {
	h := fnv.New32a()
	h.Write([]byte(userID))
	return int(h.Sum32() % chipColors)
}

func humanIn(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "in <1m"
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("in %dh %dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("in %dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

// shortTime: "15:00" today, "Mon 09:00" within a week, else "Nov 30 09:00".
func shortTime(t, now time.Time, loc *time.Location) string {
	t, now = t.In(loc), now.In(loc)
	switch {
	case t.Year() == now.Year() && t.YearDay() == now.YearDay():
		return t.Format("15:04")
	case t.Sub(now) < 6*24*time.Hour && t.After(now):
		return t.Format("Mon 15:04")
	default:
		return t.Format("Jan 2 15:04")
	}
}

func covers(o pagerduty.OnCall, from, to time.Time) bool {
	return (o.Start == nil || o.Start.Before(to)) && (o.End == nil || o.End.After(from))
}

// lowestLevel keeps the on-calls of the lowest escalation level present (a
// schedule used on several levels would otherwise list everyone twice).
func lowestLevel(ocs []pagerduty.OnCall) []pagerduty.OnCall {
	min := 0
	for _, o := range ocs {
		if min == 0 || (o.EscalationLevel > 0 && o.EscalationLevel < min) {
			min = o.EscalationLevel
		}
	}
	var out []pagerduty.OnCall
	for _, o := range ocs {
		if o.EscalationLevel == min {
			out = append(out, o)
		}
	}
	return out
}

// nowSpan is the range of the "now" on-calls: from now to nextWindow ahead
// (enough to find who is next).
func (s *Server) nowSpan() (time.Time, time.Time) {
	t := s.now()
	return t, t.Add(nextWindow)
}

// onCallNow picks from a source's on-calls who is on call now (once per
// person and level, lowest level first) and who is next on the lowest level.
func onCallNow(upcoming []pagerduty.OnCall, now time.Time) (cur []pagerduty.OnCall, next *pagerduty.OnCall) {
	seen := map[string]bool{}
	for _, o := range upcoming {
		key := o.User.ID + "|" + strconv.Itoa(o.EscalationLevel)
		if !covers(o, now, now.Add(time.Second)) || seen[key] {
			continue
		}
		seen[key] = true
		cur = append(cur, o)
	}
	slices.SortStableFunc(cur, func(a, b pagerduty.OnCall) int { return a.EscalationLevel - b.EscalationLevel })
	low := lowestLevel(upcoming)
	slices.SortFunc(low, func(a, b pagerduty.OnCall) int {
		if a.Start == nil || b.Start == nil {
			return 0
		}
		return a.Start.Compare(*b.Start)
	})
	for i := range low {
		if low[i].Start != nil && low[i].Start.After(now) {
			return cur, &low[i]
		}
	}
	return cur, nil
}

func onCallError(err error) string {
	var apiErr *pagerduty.APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusForbidden || apiErr.StatusCode == http.StatusUnauthorized) {
		return "This sign-in can't read on-call schedules. A PagerDuty app needs the oncalls.read, schedules.read and escalation_policies.read scopes."
	}
	return "Couldn't load on-call from PagerDuty."
}

// buildOnCall assembles the sidebar for the selected schedule and month.
// base is the current page URL; schedule and month links add sched= / cal=.
// With cachedOnly it returns nil, false if any part isn't cached yet (the
// page then loads the sidebar separately); nothing is asked of PagerDuty.
func (s *Server) buildOnCall(ctx context.Context, st Settings, q map[string][]string, base string, loc *time.Location, now time.Time, teamIDs []string, cachedOnly bool) (*onCallView, bool) {
	if s.OnCall == nil {
		return nil, false
	}
	// Not tied to the browser request: if the user reloads or navigates away
	// mid-fetch, the answer still lands in the cache for the next page load.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), onCallTimeout)
	defer cancel()
	v := &onCallView{}
	get := func(k string) string {
		if vs := q[k]; len(vs) > 0 {
			return vs[0]
		}
		return ""
	}

	schedules, err := s.OnCall.Sources(ctx, teamIDs, cachedOnly)
	if errors.Is(err, errNotCached) {
		return nil, false
	}
	if err != nil {
		s.Log.Warn("load on-call schedules", "err", err)
		v.Error = onCallError(err)
		return v, true
	}
	if len(schedules) == 0 {
		v.Error = "No on-call schedules or escalation policies found for the selected teams."
		return v, true
	}
	want, _ := st.OnCallSchedule()
	sel := pickSource(schedules, want)

	// Month shown: ?cal=2026-11, else the current one.
	cur := now.In(loc)
	first := time.Date(cur.Year(), cur.Month(), 1, 0, 0, 0, 0, loc)
	if m, err := time.ParseInLocation("2006-01", get("cal"), loc); err == nil {
		first = m
	}
	next := first.AddDate(0, 1, 0)
	calParam := first.Format("2006-01")
	for _, sc := range schedules {
		v.Schedules = append(v.Schedules, scheduleOption{
			ID: sc.ID, Name: cmpOr(sc.Name, sc.ID), Selected: sc.ID == sel.ID,
			URL: withParam(withParam(base, "sched", sc.ID), "cal", calParam),
		})
	}
	v.Schedule, v.ScheduleURL = cmpOr(sel.Name, sel.ID), sel.HTMLURL
	v.Month = first.Format("January 2006")
	v.PrevURL = withParam(base, "cal", first.AddDate(0, -1, 0).Format("2006-01"))
	if next.Before(now.Add(onCallAhead)) {
		v.NextURL = withParam(base, "cal", next.Format("2006-01"))
	}

	// Now/next (a window from the current cache bucket) and the month are
	// independent: fetch both at once.
	var upcoming, month []pagerduty.OnCall
	var monthErr error
	inRange := !first.After(now.Add(onCallAhead))
	var wg sync.WaitGroup
	if inRange {
		wg.Go(func() {
			month, monthErr = s.OnCall.OnCalls(ctx, sel, first.Format("2006-01")+"@"+loc.String(), cachedOnly,
				func() (time.Time, time.Time) { return first, next })
		})
	}
	upcoming, err = s.OnCall.OnCalls(ctx, sel, "now", cachedOnly, s.nowSpan)
	wg.Wait()
	if errors.Is(err, errNotCached) || errors.Is(monthErr, errNotCached) {
		return nil, false
	}
	if err != nil {
		s.Log.Warn("load on-calls", "source", sel.ID, "err", err)
		v.Error = onCallError(err)
		return v, true
	}
	onNow, onNext := onCallNow(upcoming, now)
	for _, o := range onNow {
		p := onCallPerson{Name: o.User.Summary, Initials: initials(o.User.Summary), Color: colorOf(o.User.ID), Level: o.EscalationLevel}
		if o.End != nil {
			p.Until, p.In = shortTime(*o.End, now, loc), humanIn(o.End.Sub(now))
		}
		v.Now = append(v.Now, p)
	}
	if o := onNext; o != nil {
		v.Next = &onCallPerson{Name: o.User.Summary, Initials: initials(o.User.Summary), Color: colorOf(o.User.ID),
			Level: o.EscalationLevel, From: shortTime(*o.Start, now, loc)}
	}

	// Calendar: the month's shifts, lowest level only.
	if !inRange {
		v.Error = "PagerDuty shows on-call up to 90 days ahead."
		return v, true
	}
	if monthErr != nil {
		s.Log.Warn("load on-call month", "source", sel.ID, "err", monthErr)
		v.Error = onCallError(monthErr)
		return v, true
	}
	month = lowestLevel(month)
	legend := map[string]bool{}
	start := first.AddDate(0, 0, -((int(first.Weekday()) + 6) % 7)) // Monday of the first week
	for wk := start; wk.Before(next); wk = wk.AddDate(0, 0, 7) {
		var week []calDay
		for i := range 7 {
			day := wk.AddDate(0, 0, i)
			end := day.AddDate(0, 0, 1)
			cd := calDay{Day: day.Day(), Out: day.Month() != first.Month(),
				Today: day.Year() == cur.Year() && day.YearDay() == cur.YearDay()}
			var lines []string
			users := map[string]bool{}
			for _, o := range month {
				if !covers(o, day, end) {
					continue
				}
				a, b := day, end
				if o.Start != nil && o.Start.After(a) {
					a = *o.Start
				}
				if o.End != nil && o.End.Before(b) {
					b = *o.End
				}
				until := b.In(loc).Format("15:04")
				if !b.Before(end) {
					until = "24:00"
				}
				lines = append(lines, fmt.Sprintf("%s %s–%s", o.User.Summary, a.In(loc).Format("15:04"), until))
				if users[o.User.ID] {
					continue
				}
				users[o.User.ID] = true
				if len(cd.Chips) < 2 {
					cd.Chips = append(cd.Chips, calChip{Initials: initials(o.User.Summary), Color: colorOf(o.User.ID)})
				} else {
					cd.More++
				}
				if !cd.Out && !legend[o.User.ID] {
					legend[o.User.ID] = true
					v.Legend = append(v.Legend, legendItem{Name: o.User.Summary, Color: colorOf(o.User.ID)})
				}
			}
			cd.Title = strings.Join(lines, "\n")
			week = append(week, cd)
		}
		v.Weeks = append(v.Weeks, week)
	}
	return v, true
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
