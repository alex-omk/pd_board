// Package board serves the incidents web board from an in-memory snapshot
// that is refreshed from PagerDuty in the background.
package board

import (
	"context"
	"log/slog"
	"slices"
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
}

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

	start := time.Now()
	incidents, err := p.lister.ListIncidents(ctx, p.opts)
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
