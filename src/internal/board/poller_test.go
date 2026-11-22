package board

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"pdboard/internal/pagerduty"
)

type countingLister struct{ calls chan struct{} }

func (l countingLister) ListIncidents(context.Context, pagerduty.ListIncidentsOptions) ([]pagerduty.Incident, error) {
	l.calls <- struct{}{}
	return sample(), nil
}

func TestPollerRefreshSoonAndReplace(t *testing.T) {
	l := countingLister{calls: make(chan struct{}, 10)}
	p := NewPoller(l, pagerduty.ListIncidentsOptions{}, time.Hour, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go p.Run(ctx)

	wait := func(what string) {
		select {
		case <-l.calls:
		case <-time.After(2 * time.Second):
			t.Fatalf("no refresh: %s", what)
		}
	}
	wait("initial")
	p.RefreshSoon()
	wait("after RefreshSoon") // well before the 1h tick

	time.Sleep(10 * time.Millisecond) // let Refresh publish the snapshot
	before := p.Snapshot().Incidents
	p.ReplaceIncident(pagerduty.Incident{ID: "A", Title: "DB down", Status: "acknowledged"})
	after := p.Snapshot().Incidents
	if after[0].Status != "acknowledged" || before[0].Status != "triggered" {
		t.Fatalf("replace must update the snapshot without mutating the old slice: before=%s after=%s", before[0].Status, after[0].Status)
	}
}

func TestRefreshNowSkipsWhenFresh(t *testing.T) {
	l := countingLister{calls: make(chan struct{}, 10)}
	p := NewPoller(l, pagerduty.ListIncidentsOptions{}, time.Hour, slog.New(slog.DiscardHandler))

	p.RefreshNow(t.Context(), time.Minute) // nothing fetched yet: must fetch
	p.RefreshNow(t.Context(), time.Minute) // fresh: must skip
	if got := len(l.calls); got != 1 {
		t.Fatalf("PagerDuty fetched %d times, want 1", got)
	}
	p.RefreshNow(t.Context(), 0) // minAge 0: always fetch
	if got := len(l.calls); got != 2 {
		t.Fatalf("PagerDuty fetched %d times, want 2", got)
	}
}
