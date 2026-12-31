package board

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"pdboard/internal/pagerduty"
)

type fakeStatusClient struct {
	status string // current status in PagerDuty
	puts   []string
}

func (f *fakeStatusClient) ReassignIncident(_ context.Context, id string, to pagerduty.Reassignment) (pagerduty.Incident, error) {
	f.puts = append(f.puts, "reassign:"+strings.Join(to.UserIDs, ",")+to.PolicyID)
	f.status = pagerduty.StatusTriggered
	var as []pagerduty.Assignment
	for _, u := range to.UserIDs {
		as = append(as, pagerduty.Assignment{Assignee: pagerduty.Reference{ID: u, Summary: "name of " + u}})
	}
	return pagerduty.Incident{ID: id, Status: f.status, Assignments: as}, nil
}

func (f *fakeStatusClient) SnoozeIncident(_ context.Context, id string, d time.Duration) (pagerduty.Incident, error) {
	f.puts = append(f.puts, "snooze:"+d.String())
	at := time.Date(2026, 11, 26, 15, 30, 0, 0, time.UTC)
	return pagerduty.Incident{ID: id, Status: f.status, PendingActions: []pagerduty.PendingAction{{Type: pagerduty.PendingUnacknowledge, At: at}}}, nil
}

func (f *fakeStatusClient) GetIncident(_ context.Context, id string) (pagerduty.Incident, error) {
	return pagerduty.Incident{ID: id, Status: f.status}, nil
}

func (f *fakeStatusClient) SetIncidentStatus(_ context.Context, id, status string) (pagerduty.Incident, error) {
	f.puts = append(f.puts, status)
	f.status = status
	return pagerduty.Incident{ID: id, Status: status}, nil
}

func newTestActions(c *fakeStatusClient) (*IncidentActions, *Poller) {
	log := slog.New(slog.DiscardHandler)
	p := NewPoller(countingLister{calls: make(chan struct{}, 10)}, pagerduty.ListIncidentsOptions{}, time.Hour, log)
	p.Refresh(context.Background()) // snapshot = sample()
	<-p.lister.(countingLister).calls
	return NewIncidentActions(c, p, NewDetailsCache(&fakeFetcher{}, time.Minute), nil, log), p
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

func TestReassign(t *testing.T) {
	assignee := func(p *Poller, id string) string {
		for _, inc := range p.Snapshot().Incidents {
			if inc.ID == id && len(inc.Assignments) > 0 {
				return inc.Assignments[0].Assignee.ID
			}
		}
		return ""
	}
	// Acknowledged: reassigned; the board shows the new assignee at once.
	c := &fakeStatusClient{status: pagerduty.StatusAcknowledged}
	a, p := newTestActions(c)
	inc, err := a.Reassign(t.Context(), "A", pagerduty.Reassignment{UserIDs: []string{"U7"}})
	if err != nil || inc.Status != pagerduty.StatusTriggered || len(c.puts) != 1 || c.puts[0] != "reassign:U7" || assignee(p, "A") != "U7" {
		t.Fatalf("reassign: inc=%+v err=%v puts=%v", inc, err, c.puts)
	}

	// Resolved meanwhile: no PUT, the incident leaves the board.
	c = &fakeStatusClient{status: pagerduty.StatusResolved}
	a, p = newTestActions(c)
	if _, err := a.Reassign(t.Context(), "A", pagerduty.Reassignment{PolicyID: "EP1"}); !errors.Is(err, ErrAlreadyResolved) || len(c.puts) != 0 {
		t.Fatalf("resolved: err=%v puts=%v", err, c.puts)
	}
	for _, inc := range p.Snapshot().Incidents {
		if inc.ID == "A" {
			t.Error("a resolved incident must leave the board")
		}
	}
}

func TestSnooze(t *testing.T) {
	// Acknowledged: snoozed; the board knows until when at once.
	c := &fakeStatusClient{status: pagerduty.StatusAcknowledged}
	a, p := newTestActions(c)
	inc, err := a.Snooze(t.Context(), "A", 4*time.Hour)
	if err != nil || len(c.puts) != 1 || c.puts[0] != "snooze:4h0m0s" || inc.TriggersAgainAt().IsZero() {
		t.Fatalf("snooze: inc=%+v err=%v puts=%v", inc, err, c.puts)
	}
	for _, inc := range p.Snapshot().Incidents {
		if inc.ID == "A" && inc.TriggersAgainAt().IsZero() {
			t.Error("the board must show the snooze at once")
		}
	}

	// Triggered: PagerDuty snoozes acknowledged incidents only.
	c = &fakeStatusClient{status: pagerduty.StatusTriggered}
	a, _ = newTestActions(c)
	if inc, err := a.Snooze(t.Context(), "A", time.Hour); !errors.Is(err, ErrNotAcknowledged) || len(c.puts) != 0 || inc.Status != pagerduty.StatusTriggered {
		t.Fatalf("triggered: inc=%+v err=%v puts=%v", inc, err, c.puts)
	}

	// Resolved meanwhile: left alone, it leaves the board.
	c = &fakeStatusClient{status: pagerduty.StatusResolved}
	a, p = newTestActions(c)
	if _, err := a.Snooze(t.Context(), "A", time.Hour); !errors.Is(err, ErrAlreadyResolved) || len(c.puts) != 0 {
		t.Fatalf("resolved: err=%v puts=%v", err, c.puts)
	}
	for _, inc := range p.Snapshot().Incidents {
		if inc.ID == "A" {
			t.Error("a resolved incident must leave the board")
		}
	}
}
