package board

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"pdboard/internal/pagerduty"
)

// Snooze keeps acknowledged incidents acknowledged for a while; then
// PagerDuty triggers them again. The menu (a row, the bulk bar, a group row
// and the incident modal) offers 1, 4, 8 or 24 hours or a number of hours or
// days, up to 7 days. PagerDuty snoozes acknowledged incidents only.

type snoozeResult struct {
	ID     string `json:"id"`
	Status string `json:"status,omitempty"` // the incident's status now
	// Until is when PagerDuty triggers the incident again, as the board
	// shows it ("15:30", "Nov 28 15:30"); UntilISO the same in RFC 3339.
	Until    string `json:"until,omitempty"`
	UntilISO string `json:"until_iso,omitempty"`
	Note     string `json:"note,omitempty"` // "already resolved"
	Error    string `json:"error,omitempty"`
}

// handleSnooze snoozes incidents (repeated id) for duration seconds. Each
// incident goes through the same checks as the other actions; results are
// reported per incident.
func (s *Server) handleSnooze(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Bad request"})
		return
	}
	ids := r.PostForm["id"]
	if s.Actions == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "Changing incidents is not available"})
		return
	}
	if msg := checkIDs(ids); msg != "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	secs, err := strconv.Atoi(r.PostForm.Get("duration"))
	d := time.Duration(secs) * time.Second
	if err != nil || d < time.Second || d > pagerduty.MaxSnooze {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Snooze for up to 7 days"})
		return
	}

	loc, _ := s.location(r, s.Settings(r))
	results := eachIncident(r.Context(), ids, func(ctx context.Context, id string) snoozeResult {
		res := snoozeResult{ID: id}
		inc, err := s.Actions.Snooze(ctx, id, d)
		switch {
		case errors.Is(err, ErrAlreadyResolved):
			res.Status, res.Note = pagerduty.StatusResolved, "already resolved"
		case errors.Is(err, ErrNotAcknowledged):
			res.Status, res.Error = inc.Status, err.Error()
		case err != nil:
			res.Error = err.Error()
		default:
			res.Status = inc.Status
			if at := inc.TriggersAgainAt(); !at.IsZero() {
				res.Until, res.UntilISO = untilLabel(at, loc, s.now()), at.Format(time.RFC3339)
			}
		}
		return res
	})

	failed := 0
	for _, res := range results {
		if res.Error != "" {
			failed++
		}
	}
	s.Log.Info("snooze", "count", len(ids), "failed", failed, "for", d)
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// untilLabel is when an incident is triggered again: "15:30" today, else
// "Nov 28 15:30" (a snooze is at most 7 days).
func untilLabel(at time.Time, loc *time.Location, now time.Time) string {
	at, now = at.In(loc), now.In(loc)
	if at.Format(time.DateOnly) == now.Format(time.DateOnly) {
		return at.Format("15:04")
	}
	return at.Format("Jan 2 15:04")
}
