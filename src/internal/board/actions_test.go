package board

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"pdboard/internal/pagerduty"
)

type fakeStatusClient struct {
	status string // current status in PagerDuty
	puts   []string
}

func (f *fakeStatusClient) GetIncident(_ context.Context, id string) (pagerduty.Incident, error) {
	return pagerduty.Incident{ID: id, Status: f.status}, nil
}

func (f *fakeStatusClient) SetIncidentStatus(_ context.Context, id, status, _ string) (pagerduty.Incident, error) {
	f.puts = append(f.puts, status)
	f.status = status
	return pagerduty.Incident{ID: id, Status: status}, nil
}

func newTestActions(c *fakeStatusClient) (*IncidentActions, *Poller) {
	log := slog.New(slog.DiscardHandler)
	p := NewPoller(countingLister{calls: make(chan struct{}, 10)}, pagerduty.ListIncidentsOptions{}, time.Hour, log)
	p.Refresh(context.Background()) // snapshot = sample()
	<-p.lister.(countingLister).calls
	return NewIncidentActions(c, "", p, NewDetailsCache(&fakeFetcher{}, time.Minute), log), p
}

func TestAcknowledgeChecksStatusFirst(t *testing.T) {
	// Resolved meanwhile: must not PUT (PagerDuty would reopen the incident).
	c := &fakeStatusClient{status: pagerduty.StatusResolved}
	a, _ := newTestActions(c)
	if err := a.Acknowledge(t.Context(), "A"); !errors.Is(err, ErrAlreadyResolved) || len(c.puts) != 0 {
		t.Fatalf("resolved: err=%v puts=%v", err, c.puts)
	}

	// Already acknowledged: nothing to do.
	c = &fakeStatusClient{status: pagerduty.StatusAcknowledged}
	a, _ = newTestActions(c)
	if err := a.Acknowledge(t.Context(), "A"); err != nil || len(c.puts) != 0 {
		t.Fatalf("acknowledged: err=%v puts=%v", err, c.puts)
	}

	// Triggered: acknowledge it.
	c = &fakeStatusClient{status: pagerduty.StatusTriggered}
	a, _ = newTestActions(c)
	if err := a.Acknowledge(t.Context(), "A"); err != nil || len(c.puts) != 1 || c.puts[0] != pagerduty.StatusAcknowledged {
		t.Fatalf("triggered: err=%v puts=%v", err, c.puts)
	}
}

func TestResolve(t *testing.T) {
	has := func(p *Poller, id string) bool {
		for _, inc := range p.Snapshot().Incidents {
			if inc.ID == id {
				return true
			}
		}
		return false
	}

	for _, st := range []string{pagerduty.StatusTriggered, pagerduty.StatusAcknowledged} {
		c := &fakeStatusClient{status: st}
		a, p := newTestActions(c)
		if err := a.Resolve(t.Context(), "A"); err != nil || len(c.puts) != 1 || c.puts[0] != pagerduty.StatusResolved {
			t.Fatalf("%s: err=%v puts=%v", st, err, c.puts)
		}
		if has(p, "A") || !has(p, "B") {
			t.Errorf("%s: resolved incident must leave the board, others stay", st)
		}
	}

	// Already resolved: no PUT, still removed from the board.
	c := &fakeStatusClient{status: pagerduty.StatusResolved}
	a, p := newTestActions(c)
	if err := a.Resolve(t.Context(), "A"); err != nil || len(c.puts) != 0 || has(p, "A") {
		t.Fatalf("already resolved: err=%v puts=%v", err, c.puts)
	}
}
