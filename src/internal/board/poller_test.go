package board

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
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

type teamLister struct {
	mu    sync.Mutex
	asked [][]string
}

func (l *teamLister) ListIncidents(_ context.Context, o pagerduty.ListIncidentsOptions) ([]pagerduty.Incident, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = append(l.asked, slices.Clone(o.TeamIDs))
	return []pagerduty.Incident{{ID: "Q1"}}, nil
}

func (l *teamLister) last() ([]string, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.asked) == 0 {
		return nil, 0
	}
	return l.asked[len(l.asked)-1], len(l.asked)
}

// A team poller fetches nothing until a page asks, then only the teams asked
// for (their union); "all" drops the filter. Covered teams don't refetch.
func TestTeamPoller(t *testing.T) {
	l := &teamLister{}
	p := NewTeamPoller(l, time.Hour, slog.New(slog.DiscardHandler))
	p.Refresh(t.Context())
	if _, n := l.last(); n != 0 {
		t.Fatal("nobody asked: nothing may be fetched")
	}
	p.Want(t.Context(), "u1", []string{"T2", "T1"})
	if ids, n := l.last(); n != 1 || strings.Join(ids, ",") != "T1,T2" {
		t.Fatalf("after want T1,T2: %v (%d fetches)", ids, n)
	}
	p.Want(t.Context(), "u2", []string{"T1"}) // already covered
	if _, n := l.last(); n != 1 {
		t.Errorf("covered teams must not refetch, %d fetches", n)
	}
	p.Want(t.Context(), "u2", []string{"T3"}) // u2 switches from T1 to T3
	if ids, _ := l.last(); strings.Join(ids, ",") != "T1,T2,T3" {
		t.Errorf("union = %v", ids)
	}
	p.Want(t.Context(), "u3", nil)
	if ids, n := l.last(); ids != nil || n != 3 {
		t.Errorf("all teams: filter %v, %d fetches", ids, n)
	}
	p.Want(t.Context(), "u1", []string{"T9"}) // all covers everything
	if _, n := l.last(); n != 3 {
		t.Errorf("all covers any team, %d fetches", n)
	}
	// u3 leaves All: the next poll asks only for what users show now.
	p.Want(t.Context(), "u3", []string{"T2"})
	p.Refresh(t.Context())
	if ids, _ := l.last(); strings.Join(ids, ",") != "T2,T3,T9" {
		t.Errorf("after leaving All the poll narrows to the users' picks: %v", ids)
	}
}
