package board

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"pdboard/internal/pagerduty"
)

// Reassign gives incidents to other people or to an escalation policy. The
// picker (in a row, the bulk bar, a group row and the incident modal) offers
// who is on call now (the sidebar's schedule), the people of the selected
// teams with a search over every user, or the teams' escalation policies.

const (
	maxReassignUsers = 20  // people per reassignment
	maxSearchLen     = 100 // runes in a people search
	minSearchLen     = 2
)

// PeopleFetcher lists users and escalation policies (the PagerDuty client).
type PeopleFetcher interface {
	ListUsers(ctx context.Context, teamIDs []string) ([]pagerduty.User, error)
	SearchUsers(ctx context.Context, query string) ([]pagerduty.User, error)
	ListEscalationPolicies(ctx context.Context, teamIDs []string) ([]pagerduty.EscalationPolicy, error)
}

// PeopleCache caches who incidents can be given to, per team set, for one
// credential; cached answers are served at once and refreshed in the
// background. Searches are not cached.
type PeopleCache struct {
	f        PeopleFetcher
	users    *swr[[]pagerduty.User]
	policies *swr[[]pagerduty.EscalationPolicy]
}

func NewPeopleCache(f PeopleFetcher) *PeopleCache {
	return &PeopleCache{f: f,
		users:    newSWR[[]pagerduty.User](teamsTTL, onCallErrorTTL),
		policies: newSWR[[]pagerduty.EscalationPolicy](teamsTTL, onCallErrorTTL)}
}

// Users are the people of the teams (nil = everyone), up to 500.
func (c *PeopleCache) Users(ctx context.Context, teamIDs []string) ([]pagerduty.User, error) {
	return c.users.get(ctx, teamKey(teamIDs), false, func(ctx context.Context) ([]pagerduty.User, error) {
		return c.f.ListUsers(ctx, teamIDs)
	})
}

// Policies are the escalation policies of the teams (nil = all), up to 500.
func (c *PeopleCache) Policies(ctx context.Context, teamIDs []string) ([]pagerduty.EscalationPolicy, error) {
	return c.policies.get(ctx, teamKey(teamIDs), false, func(ctx context.Context) ([]pagerduty.EscalationPolicy, error) {
		return c.f.ListEscalationPolicies(ctx, teamIDs)
	})
}

func (s *Server) reassignEnabled() bool { return s.Actions != nil && s.People != nil }

// reassignOption is one entry of the picker, or an assignee in a result.
type reassignOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Tag  string `json:"tag,omitempty"` // on call: "L1", "L2", "next"
}

type reassignOptions struct {
	OnCall        []reassignOption `json:"oncall"`
	People        []reassignOption `json:"people"`
	PeopleLabel   string           `json:"people_label"`
	PeopleError   string           `json:"people_error,omitempty"`
	Policies      []reassignOption `json:"policies"`
	PoliciesError string           `json:"policies_error,omitempty"`
}

// handleReassignOptions lists who the picker offers for the user's teams.
func (s *Server) handleReassignOptions(w http.ResponseWriter, r *http.Request) {
	if !s.reassignEnabled() {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "Reassigning is not available"})
		return
	}
	st := s.Settings(r)
	sel, _ := s.teamSelection(r.Context(), st)
	// Not tied to the request: a list the user stopped waiting for still
	// lands in the cache for the next open.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), detailsTimeout)
	defer cancel()

	out := reassignOptions{PeopleLabel: map[string]string{"mine": "My teams", "custom": "Selected teams"}[sel.Mode]}
	if out.PeopleLabel == "" {
		out.PeopleLabel = "People"
	}
	var users []pagerduty.User
	var eps []pagerduty.EscalationPolicy
	var usersErr, epsErr error
	var wg sync.WaitGroup
	wg.Go(func() { out.OnCall = s.onCallOptions(ctx, st, sel.IDs) })
	wg.Go(func() { users, usersErr = s.People.Users(ctx, sel.IDs) })
	wg.Go(func() { eps, epsErr = s.People.Policies(ctx, sel.IDs) })
	wg.Wait()

	if usersErr != nil {
		s.Log.Warn("reassign: list users", "err", usersErr)
		out.PeopleError = listError(usersErr, "people", "users.read")
	}
	onCall := map[string]bool{}
	for _, o := range out.OnCall {
		onCall[o.ID] = true
	}
	out.People = []reassignOption{}
	for _, u := range users {
		if !onCall[u.ID] { // listed under "On call now" already
			out.People = append(out.People, reassignOption{ID: u.ID, Name: cmpOr(u.Name, u.ID)})
		}
	}
	sortByName(out.People)
	if epsErr != nil {
		s.Log.Warn("reassign: list escalation policies", "err", epsErr)
		out.PoliciesError = listError(epsErr, "escalation policies", "escalation_policies.read")
	}
	out.Policies = []reassignOption{}
	for _, ep := range eps {
		out.Policies = append(out.Policies, reassignOption{ID: ep.ID, Name: cmpOr(ep.Name, ep.ID)})
	}
	sortByName(out.Policies)
	writeJSON(w, http.StatusOK, out)
}

// onCallOptions is who is on call now in the sidebar's schedule (lowest
// level first, each person once) and who is next.
func (s *Server) onCallOptions(ctx context.Context, st Settings, teamIDs []string) []reassignOption {
	out := []reassignOption{}
	if s.OnCall == nil {
		return out
	}
	sources, err := s.OnCall.Sources(ctx, teamIDs, false)
	if err != nil || len(sources) == 0 {
		return out // the sidebar says why
	}
	want, _ := st.OnCallSchedule()
	upcoming, err := s.OnCall.OnCalls(ctx, pickSource(sources, want), "now", false, s.nowSpan)
	if err != nil {
		return out
	}
	cur, next := onCallNow(upcoming, s.now())
	seen := map[string]bool{}
	for _, o := range cur {
		if o.User.ID == "" || seen[o.User.ID] {
			continue
		}
		seen[o.User.ID] = true
		var tag string
		if o.EscalationLevel > 0 {
			tag = "L" + strconv.Itoa(o.EscalationLevel)
		}
		out = append(out, reassignOption{ID: o.User.ID, Name: cmpOr(o.User.Summary, o.User.ID), Tag: tag})
	}
	if next != nil && next.User.ID != "" && !seen[next.User.ID] {
		out = append(out, reassignOption{ID: next.User.ID, Name: cmpOr(next.User.Summary, next.User.ID), Tag: "next"})
	}
	return out
}

func listError(err error, what, scope string) string {
	if st := pdStatus(err); st == http.StatusForbidden || st == http.StatusUnauthorized {
		return "This sign-in can't list " + what + " (a PagerDuty app needs the " + scope + " scope)."
	}
	return "Couldn't load " + what + " from PagerDuty."
}

func sortByName(list []reassignOption) {
	slices.SortFunc(list, func(a, b reassignOption) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
}

// handleReassignSearch finds people by name or email (?query=) among every
// PagerDuty user, for people outside the selected teams.
func (s *Server) handleReassignSearch(w http.ResponseWriter, r *http.Request) {
	if !s.reassignEnabled() {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "Reassigning is not available"})
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("query"))
	if n := utf8.RuneCountInString(q); !utf8.ValidString(q) || n < minSearchLen || n > maxSearchLen {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("Type %d to %d characters", minSearchLen, maxSearchLen)})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), detailsTimeout)
	defer cancel()
	users, err := s.People.f.SearchUsers(ctx, q)
	if err != nil {
		s.Log.Warn("reassign: search users", "err", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": listError(err, "people", "users.read")})
		return
	}
	out := []reassignOption{}
	for _, u := range users {
		out = append(out, reassignOption{ID: u.ID, Name: cmpOr(u.Name, u.ID)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"people": out})
}

type reassignResult struct {
	ID        string           `json:"id"`
	Assignees []reassignOption `json:"assignees"`
	// Status is the incident's status now (PagerDuty triggers a reassigned
	// incident again); "resolved" with a note when it was resolved meanwhile.
	Status string `json:"status,omitempty"`
	// Hidden: the user's "Assigned to" filter no longer shows the incident.
	Hidden bool   `json:"hidden,omitempty"`
	Note   string `json:"note,omitempty"`
	Error  string `json:"error,omitempty"`
}

// handleReassign gives incidents (repeated id) to people (repeated user) or
// to an escalation policy (policy). Each incident goes through the same
// checks as the other actions; results are reported per incident.
func (s *Server) handleReassign(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Bad request"})
		return
	}
	ids, users, policy := r.PostForm["id"], r.PostForm["user"], r.PostForm.Get("policy")
	fail := func(status int, msg string) { writeJSON(w, status, map[string]string{"error": msg}) }
	switch {
	case s.Actions == nil:
		fail(http.StatusNotImplemented, "Changing incidents is not available")
		return
	case len(ids) == 0:
		fail(http.StatusBadRequest, "No incidents selected")
		return
	case len(ids) > maxBulk:
		fail(http.StatusBadRequest, fmt.Sprintf("Select at most %d incidents at a time", maxBulk))
		return
	case (len(users) == 0) == (policy == ""):
		fail(http.StatusBadRequest, "Choose people or an escalation policy")
		return
	case len(users) > maxReassignUsers:
		fail(http.StatusBadRequest, fmt.Sprintf("Choose at most %d people", maxReassignUsers))
		return
	}
	if policy != "" && !incidentIDRe.MatchString(policy) {
		fail(http.StatusBadRequest, "Invalid escalation policy ID")
		return
	}
	var to pagerduty.Reassignment
	to.PolicyID = policy
	for _, u := range users {
		if !incidentIDRe.MatchString(u) {
			fail(http.StatusBadRequest, "Invalid user ID")
			return
		}
		if !slices.Contains(to.UserIDs, u) {
			to.UserIDs = append(to.UserIDs, u)
		}
	}
	for _, id := range ids {
		if !incidentIDRe.MatchString(id) {
			fail(http.StatusBadRequest, "Invalid incident ID")
			return
		}
	}

	af := s.loadAssigneeFilter(s.Settings(r))
	af.me = s.meID(r.Context())
	keepUsers, keepNone := af.users(), af.ticked(pickNone)
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	results := make([]reassignResult, len(ids))
	sem := make(chan struct{}, 4) // a few at a time keeps us far from the rate limit
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			res := reassignResult{ID: id, Assignees: []reassignOption{}}
			inc, err := s.Actions.Reassign(ctx, id, to)
			switch {
			case errors.Is(err, ErrAlreadyResolved):
				res.Status, res.Note = pagerduty.StatusResolved, "already resolved"
			case err != nil:
				res.Error = err.Error()
			default:
				res.Status = inc.Status
				for _, a := range inc.Assignments {
					res.Assignees = append(res.Assignees, reassignOption{ID: a.Assignee.ID, Name: cmpOr(a.Assignee.Summary, a.Assignee.ID)})
				}
				res.Hidden = af.active() > 0 && !af.keep(keepUsers, keepNone, inc)
			}
			results[i] = res
		})
	}
	wg.Wait()

	failed := 0
	for _, res := range results {
		if res.Error != "" {
			failed++
		}
	}
	s.Log.Info("reassign", "count", len(ids), "failed", failed, "users", to.UserIDs, "policy", to.PolicyID)
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}
