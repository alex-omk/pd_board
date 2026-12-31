package board

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"pdboard/internal/metrics"
	"pdboard/internal/pagerduty"
)

// ErrAlreadyResolved is returned when an incident was resolved in PagerDuty
// before the Acknowledge click reached it.
var ErrAlreadyResolved = errors.New("Incident is already resolved")

// ErrNotAcknowledged: PagerDuty snoozes acknowledged incidents only.
var ErrNotAcknowledged = errors.New("Acknowledge it first: only acknowledged incidents can be snoozed")

type StatusClient interface {
	GetIncident(ctx context.Context, id string) (pagerduty.Incident, error)
	SetIncidentStatus(ctx context.Context, id, status string) (pagerduty.Incident, error)
	ReassignIncident(ctx context.Context, id string, to pagerduty.Reassignment) (pagerduty.Incident, error)
	SnoozeIncident(ctx context.Context, id string, d time.Duration) (pagerduty.Incident, error)
}

// IncidentActions acknowledges, resolves, reassigns and snoozes incidents in
// PagerDuty and makes the board reflect it right away instead of waiting for
// the next poll.
type IncidentActions struct {
	client   StatusClient
	poller   *Poller
	details  *DetailsCache
	resolved *ResolvedCache // nil = no lists of resolved incidents
	log      *slog.Logger
}

func NewIncidentActions(client StatusClient, poller *Poller, details *DetailsCache, resolved *ResolvedCache, log *slog.Logger) *IncidentActions {
	return &IncidentActions{client: client, poller: poller, details: details, resolved: resolved, log: log}
}

// Acknowledge first reads the incident's current status: since 2025-09-18
// PagerDuty reopens a resolved incident when it is set to acknowledged, and
// the board may still show an incident resolved in the last poll interval.
func (a *IncidentActions) Acknowledge(ctx context.Context, id string) (err error) {
	defer func() { countAction("acknowledge", err) }()
	current, err := a.client.GetIncident(ctx, id)
	if err != nil {
		return err
	}
	switch current.Status {
	case pagerduty.StatusResolved:
		a.log.InfoContext(ctx, "acknowledge skipped: incident already resolved", "id", id, "number", current.IncidentNumber)
		a.removeFromBoard(current)
		return ErrAlreadyResolved
	case pagerduty.StatusAcknowledged:
		a.log.InfoContext(ctx, "acknowledge skipped: incident already acknowledged", "id", id, "number", current.IncidentNumber)
		a.updateBoard(current)
		return nil
	}

	inc, err := a.client.SetIncidentStatus(ctx, id, pagerduty.StatusAcknowledged)
	if err != nil {
		return err
	}
	a.log.InfoContext(ctx, "incident acknowledged", "id", id, "number", inc.IncidentNumber)
	a.updateBoard(inc)
	return nil
}

// Resolve resolves an incident. If it is already resolved in PagerDuty there
// is nothing to do; either way it leaves the board, which shows open incidents.
func (a *IncidentActions) Resolve(ctx context.Context, id string) (err error) {
	defer func() { countAction("resolve", err) }()
	current, err := a.client.GetIncident(ctx, id)
	if err != nil {
		return err
	}
	if current.Status == pagerduty.StatusResolved {
		a.log.InfoContext(ctx, "resolve skipped: incident already resolved", "id", id, "number", current.IncidentNumber)
		a.removeFromBoard(current)
		return nil
	}
	inc, err := a.client.SetIncidentStatus(ctx, id, pagerduty.StatusResolved)
	if err != nil {
		return err
	}
	a.log.InfoContext(ctx, "incident resolved", "id", id, "number", inc.IncidentNumber)
	inc.ID = id
	a.removeFromBoard(inc)
	return nil
}

// Reassign gives an incident to other people or to an escalation policy and
// returns it as PagerDuty has it now. Like Acknowledge it reads the status
// first: an incident resolved meanwhile is left alone and leaves the board.
func (a *IncidentActions) Reassign(ctx context.Context, id string, to pagerduty.Reassignment) (inc pagerduty.Incident, err error) {
	defer func() { countAction("reassign", err) }()
	current, err := a.client.GetIncident(ctx, id)
	if err != nil {
		return pagerduty.Incident{}, err
	}
	if current.Status == pagerduty.StatusResolved {
		a.log.InfoContext(ctx, "reassign skipped: incident already resolved", "id", id, "number", current.IncidentNumber)
		a.removeFromBoard(current)
		return current, ErrAlreadyResolved
	}
	inc, err = a.client.ReassignIncident(ctx, id, to)
	if err != nil {
		return pagerduty.Incident{}, err
	}
	a.log.InfoContext(ctx, "incident reassigned", "id", id, "number", inc.IncidentNumber, "users", to.UserIDs, "policy", to.PolicyID)
	a.updateBoard(inc)
	return inc, nil
}

// Snooze keeps an acknowledged incident acknowledged for d; then PagerDuty
// triggers it again. The status is read first: a resolved incident leaves the
// board, a triggered one is refused (PagerDuty snoozes acknowledged only).
func (a *IncidentActions) Snooze(ctx context.Context, id string, d time.Duration) (inc pagerduty.Incident, err error) {
	defer func() { countAction("snooze", err) }()
	current, err := a.client.GetIncident(ctx, id)
	if err != nil {
		return pagerduty.Incident{}, err
	}
	switch current.Status {
	case pagerduty.StatusResolved:
		a.log.InfoContext(ctx, "snooze skipped: incident already resolved", "id", id, "number", current.IncidentNumber)
		a.removeFromBoard(current)
		return current, ErrAlreadyResolved
	case pagerduty.StatusTriggered:
		a.log.InfoContext(ctx, "snooze skipped: incident not acknowledged", "id", id, "number", current.IncidentNumber)
		a.updateBoard(current)
		return current, ErrNotAcknowledged
	}
	inc, err = a.client.SnoozeIncident(ctx, id, d)
	if err != nil {
		return pagerduty.Incident{}, err
	}
	a.log.InfoContext(ctx, "incident snoozed", "id", id, "number", inc.IncidentNumber, "for", d, "until", inc.TriggersAgainAt())
	a.updateBoard(inc)
	return inc, nil
}

func countAction(action string, err error) {
	result := "ok"
	switch {
	case errors.Is(err, ErrAlreadyResolved):
		result = "already_resolved"
	case errors.Is(err, ErrNotAcknowledged):
		result = "not_acknowledged"
	case err != nil:
		result = "error"
	}
	metrics.Actions.WithLabelValues(action, result).Inc()
}

func (a *IncidentActions) updateBoard(inc pagerduty.Incident) {
	if inc.ID != "" {
		a.poller.ReplaceIncident(inc)
		a.details.Invalidate(inc.ID)
	}
	a.poller.RefreshSoon()
}

// removeFromBoard: the incident is resolved, so it leaves the open ones and
// joins the resolved ones.
func (a *IncidentActions) removeFromBoard(inc pagerduty.Incident) {
	a.poller.RemoveIncident(inc.ID)
	a.resolved.Add(inc)
	a.details.Invalidate(inc.ID)
	a.poller.RefreshSoon()
}
