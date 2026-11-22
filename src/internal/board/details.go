package board

import (
	"context"
	"sync"
	"time"

	"pdboard/internal/pagerduty"
)

type DetailsFetcher interface {
	GetIncident(ctx context.Context, id string) (pagerduty.Incident, error)
	ListIncidentAlerts(ctx context.Context, id string) ([]pagerduty.Alert, bool, error)
	ListIncidentNotes(ctx context.Context, id string) ([]pagerduty.Note, error)
	ListIncidentLogEntries(ctx context.Context, id string, overview bool) ([]pagerduty.LogEntry, bool, error)
}

// Details is everything shown in the incident modal. Errors of the secondary
// sections are kept separately so one failing call doesn't hide the rest.
type Details struct {
	Incident   pagerduty.Incident
	Alerts     []pagerduty.Alert
	AlertsMore bool
	AlertsErr  error
	Notes      []pagerduty.Note
	NotesErr   error
	Log        []pagerduty.LogEntry
	LogMore    bool
	LogErr     error
	FetchedAt  time.Time
}

func (d Details) complete() bool { return d.AlertsErr == nil && d.NotesErr == nil && d.LogErr == nil }

// DetailsCache loads incident details on demand and keeps them for a short
// TTL, so repeated clicks don't spend the PagerDuty rate limit.
type DetailsCache struct {
	f   DetailsFetcher
	ttl time.Duration
	now func() time.Time

	mu    sync.Mutex
	items map[string]Details
}

func NewDetailsCache(f DetailsFetcher, ttl time.Duration) *DetailsCache {
	return &DetailsCache{f: f, ttl: ttl, now: time.Now, items: map[string]Details{}}
}

func (c *DetailsCache) Get(ctx context.Context, id string) (Details, error) {
	c.mu.Lock()
	d, ok := c.items[id]
	c.mu.Unlock()
	if ok && c.now().Sub(d.FetchedAt) < c.ttl {
		return d, nil
	}

	var incErr error
	var wg sync.WaitGroup
	wg.Go(func() { d.Incident, incErr = c.f.GetIncident(ctx, id) })
	wg.Go(func() { d.Alerts, d.AlertsMore, d.AlertsErr = c.f.ListIncidentAlerts(ctx, id) })
	wg.Go(func() { d.Notes, d.NotesErr = c.f.ListIncidentNotes(ctx, id) })
	wg.Go(func() { d.Log, d.LogMore, d.LogErr = c.f.ListIncidentLogEntries(ctx, id, true) })
	wg.Wait()
	if incErr != nil {
		return Details{}, incErr
	}
	d.FetchedAt = c.now()

	if d.complete() {
		c.mu.Lock()
		for k, v := range c.items {
			if c.now().Sub(v.FetchedAt) >= c.ttl {
				delete(c.items, k)
			}
		}
		c.items[id] = d
		c.mu.Unlock()
	}
	return d, nil
}

// Invalidate drops the cached details of one incident.
func (c *DetailsCache) Invalidate(id string) {
	c.mu.Lock()
	delete(c.items, id)
	c.mu.Unlock()
}
