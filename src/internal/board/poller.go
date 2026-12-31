// Package board serves the incidents web board from an in-memory snapshot
// that is refreshed from PagerDuty in the background.
package board

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"pdboard/internal/metrics"
	"pdboard/internal/pagerduty"
)

type IncidentLister interface {
	ListIncidents(context.Context, pagerduty.ListIncidentsOptions) ([]pagerduty.Incident, error)
}

// Snapshot is the latest known state. Incidents are never mutated after
// publishing, so readers may share the slice.
type Snapshot struct {
	Incidents []pagerduty.Incident
	UpdatedAt time.Time // last successful refresh; zero until the first one
	Err       error     // error of the last attempt, nil if it succeeded
	ErrAt     time.Time

	// Lists of resolved incidents only:
	More    bool // PagerDuty has more than it returns
	Partial bool // some created before the period may be missing
	Pending bool // the list is on its way: this is what there was before it
}

// Poller periodically fetches open incidents and keeps the latest Snapshot.
type Poller struct {
	lister   IncidentLister
	opts     pagerduty.ListIncidentsOptions
	interval time.Duration
	log      *slog.Logger

	kick      chan struct{} // asks Run to refresh now
	ready     chan struct{} // closed after the first refresh attempt
	readyOnce sync.Once
	refreshMu sync.Mutex // one PagerDuty fetch at a time

	mu   sync.RWMutex
	snap Snapshot

	// Team-following pollers fetch only the teams users currently show
	// (Want), not every incident the credential can see.
	followTeams bool
	wantMu      sync.Mutex
	wants       map[string]want // by user: the team set they show now
	covered     teamCoverage    // what the snapshot holds
}

type want struct {
	key string // sorted team IDs joined by ",", "*" = all
	at  time.Time
}

type teamCoverage struct {
	all   bool
	teams map[string]bool
}

func (c teamCoverage) has(ids []string) bool {
	if c.all {
		return true
	}
	if ids == nil {
		return false
	}
	for _, id := range ids {
		if !c.teams[id] {
			return false
		}
	}
	return true
}

// wantTTL: a team set nobody has looked at for this long stops being polled.
const wantTTL = 15 * time.Minute

// wantWait bounds how long a page waits for newly wanted teams to load.
const wantWait = 15 * time.Second

// OpenIncidentsOptions returns the query for all open (triggered or
// acknowledged) incidents of the given teams, newest first.
func OpenIncidentsOptions(teamIDs []string) pagerduty.ListIncidentsOptions {
	return pagerduty.ListIncidentsOptions{
		Statuses:     []string{pagerduty.StatusTriggered, pagerduty.StatusAcknowledged},
		TeamIDs:      teamIDs,
		SortBy:       "created_at:desc",
		DateRangeAll: true,
	}
}

func NewPoller(lister IncidentLister, opts pagerduty.ListIncidentsOptions, interval time.Duration, log *slog.Logger) *Poller {
	return &Poller{lister: lister, opts: opts, interval: interval, log: log, kick: make(chan struct{}, 1), ready: make(chan struct{})}
}

// NewTeamPoller polls open incidents of the teams asked for through Want
// (nothing until someone asks).
func NewTeamPoller(lister IncidentLister, interval time.Duration, log *slog.Logger) *Poller {
	p := NewPoller(lister, OpenIncidentsOptions(nil), interval, log)
	p.followTeams = true
	p.wants = map[string]want{}
	return p
}

// Want tells the poller that a user's page shows these teams (nil = all);
// it replaces what that user showed before. If the snapshot doesn't hold
// them yet, it fetches now and waits (bounded).
func (p *Poller) Want(ctx context.Context, user string, teamIDs []string) {
	if !p.followTeams {
		return
	}
	key := "*"
	if teamIDs != nil {
		key = teamKey(teamIDs)
	}
	p.wantMu.Lock()
	p.wants[user] = want{key: key, at: time.Now()}
	ok := p.covered.has(teamIDs)
	p.wantMu.Unlock()
	if ok {
		return
	}
	// Not tied to the page: if the user leaves, the fetch still completes.
	ctx, cancel := detached(ctx, wantWait)
	defer cancel()
	done := make(chan struct{})
	go func() {
		p.refreshMu.Lock()
		defer p.refreshMu.Unlock()
		p.wantMu.Lock()
		ok := p.covered.has(teamIDs) // another page may have fetched them meanwhile
		p.wantMu.Unlock()
		if !ok {
			p.refresh(context.WithoutCancel(ctx))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// wantedTeams is the union of team sets asked for recently: all=true if
// any page shows every team; none=true if nobody asked.
func (p *Poller) wantedTeams() (ids []string, all, none bool) {
	p.wantMu.Lock()
	defer p.wantMu.Unlock()
	set := map[string]bool{}
	for user, w := range p.wants {
		if time.Since(w.at) > wantTTL {
			delete(p.wants, user)
			continue
		}
		if w.key == "*" {
			all = true
			continue
		}
		for id := range strings.SplitSeq(w.key, ",") {
			set[id] = true
		}
	}
	if all {
		return nil, true, false
	}
	ids = slices.Sorted(maps.Keys(set))
	return ids, false, len(ids) == 0
}

func (p *Poller) Interval() time.Duration { return p.interval }

// Ready is closed once the first refresh has finished, successfully or not.
func (p *Poller) Ready() <-chan struct{} { return p.ready }

func (p *Poller) Snapshot() Snapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.snap
}

// Run refreshes immediately and then every interval until ctx is cancelled.
func (p *Poller) Run(ctx context.Context) {
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		p.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-p.kick:
			t.Reset(p.interval)
		}
	}
}

// Refresh fetches incidents from PagerDuty and publishes a new snapshot.
func (p *Poller) Refresh(ctx context.Context) {
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()
	p.refresh(ctx)
}

// RefreshNow is the manual refresh: it fetches synchronously unless the last
// attempt (successful or not) is younger than minAge, so a burst of clicks
// costs PagerDuty one request. A refresh already in flight is waited for.
func (p *Poller) RefreshNow(ctx context.Context, minAge time.Duration) {
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()
	snap := p.Snapshot()
	last := snap.UpdatedAt
	if snap.ErrAt.After(last) {
		last = snap.ErrAt
	}
	if time.Since(last) < minAge {
		return
	}
	p.refresh(ctx)
}

func (p *Poller) refresh(ctx context.Context) {
	// Retries on 429 may wait up to a minute, so allow more than one interval.
	ctx, cancel := context.WithTimeout(ctx, max(2*time.Minute, p.interval))
	defer cancel()

	opts := p.opts
	var cov teamCoverage
	if p.followTeams {
		ids, all, none := p.wantedTeams()
		if none { // nobody looks at this board yet
			p.readyOnce.Do(func() { close(p.ready) })
			return
		}
		opts.TeamIDs = ids
		cov = teamCoverage{all: all, teams: map[string]bool{}}
		for _, id := range ids {
			cov.teams[id] = true
		}
	}
	start := time.Now()
	incidents, err := p.lister.ListIncidents(ctx, opts)
	now := time.Now()
	if err != nil {
		if ctx.Err() == context.Canceled {
			return // shutting down
		}
		defer p.readyOnce.Do(func() { close(p.ready) })
		metrics.Polls.WithLabelValues("error").Inc()
		p.mu.Lock()
		p.snap.Err, p.snap.ErrAt = err, now
		p.mu.Unlock()
		p.log.Error("refresh incidents", "err", err)
		return
	}
	metrics.Polls.WithLabelValues("ok").Inc()
	metrics.PollDuration.Observe(now.Sub(start).Seconds())
	p.mu.Lock()
	p.snap = Snapshot{Incidents: incidents, UpdatedAt: now}
	p.mu.Unlock()
	if p.followTeams {
		// Only now: a page that finds its teams covered reads the snapshot
		// right away, so it must already hold them.
		p.wantMu.Lock()
		p.covered = cov
		p.wantMu.Unlock()
	}
	p.readyOnce.Do(func() { close(p.ready) })
	p.log.Info("refreshed incidents", "count", len(incidents), "took", now.Sub(start).Round(time.Millisecond))
}

// RefreshSoon asks the Run loop to refresh without waiting for the next tick.
func (p *Poller) RefreshSoon() {
	select {
	case p.kick <- struct{}{}:
	default: // a refresh is already pending
	}
}

// ReplaceIncident swaps one incident in the current snapshot, e.g. with the
// state PagerDuty returned after an acknowledge, so the board shows it at once.
// The published slice is never mutated; a modified copy replaces it.
func (p *Poller) ReplaceIncident(inc pagerduty.Incident) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, old := range p.snap.Incidents {
		if old.ID == inc.ID {
			list := slices.Clone(p.snap.Incidents)
			list[i] = inc
			p.snap.Incidents = list
			return
		}
	}
}

// RemoveIncident drops one incident from the current snapshot (e.g. after it
// was resolved), without mutating the published slice.
func (p *Poller) RemoveIncident(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i := slices.IndexFunc(p.snap.Incidents, func(inc pagerduty.Incident) bool { return inc.ID == id }); i >= 0 {
		p.snap.Incidents = slices.Delete(slices.Clone(p.snap.Incidents), i, i+1)
	}
}
